package updater

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// Self-upgrade ("self" init): for a service that may not be root, so it can't start a helper
// outside its sandbox or restart itself through the service manager. It owns the directory
// its binary is in, so it swaps the binary in place, records the plan and exits with
// ExitRestart; its supervisor starts it again: systemd (Restart=always) for a service running
// as its own user, or the sbpanel Docker image's entrypoint. The new process confirms itself
// (MarkHealthy). Until then Boot counts its starts and a watchdog runs; too many crashed
// starts, or no health in time, put the previous binary back and restart into it.
//
// Used when the service isn't root under systemd, and in the sbpanel image when its
// entrypoint supervises the process (SBP_SUPERVISED=1). A root service keeps the helper.

// InitSelf is Plan.Init for a self-upgrade.
const InitSelf = "self"

// ExitRestart is the exit status asking the supervisor to start the service again (EX_TEMPFAIL).
const ExitRestart = 75

// SelfSince is the first release that can finish a self-upgrade (Boot, the watchdog). Older
// binaries would neither confirm nor roll back, and couldn't upgrade themselves again.
const SelfSince = "v0.4.11"

// selfMaxBoots: starts of the new binary without becoming healthy before it is rolled back.
const selfMaxBoots = 3

const fBoots = "boots"

// ErrPinned: the sbpanel image runs a version pinned by SBP_VERSION; its entrypoint would put
// that version back on the next start.
var ErrPinned = errors.New("the container pins its version with SBP_VERSION; remove it (or set it to latest) and recreate the container to upgrade from the panel")

var restartWanted atomic.Bool

// RestartRequested reports that a self-upgrade asked for the process to exit with ExitRestart.
func RestartRequested() bool { return restartWanted.Load() }

// ExitIfRestart ends the process with ExitRestart when a self-upgrade asked for it; services
// call it once their Run has returned.
func ExitIfRestart() {
	if RestartRequested() {
		logf("restarting for the upgrade")
		os.Exit(ExitRestart)
	}
}

// requestRestart stops the service gracefully (SIGTERM to itself, as the service manager would)
// after a moment, so a pending HTTP response or status report can still go out.
var requestRestart = func() {
	restartWanted.Store(true)
	go func() {
		time.Sleep(time.Second)
		syscall.Kill(os.Getpid(), syscall.SIGTERM)
	}()
}

// supervised: the sbpanel image's entrypoint restarts the process when it exits with ExitRestart.
func supervised() bool { return os.Getenv("SBP_SUPERVISED") == "1" }

// detectContainer is Detect inside the sbpanel image.
func detectContainer(def string) (string, string, error) {
	if !supervised() {
		return "", "", ErrContainer
	}
	if v := os.Getenv("SBP_VERSION"); v != "" && v != "latest" {
		return "", "", ErrPinned
	}
	if err := selfWritable(); err != nil {
		return "", "", err
	}
	return def, InitSelf, nil
}

// selfWritable: a self-upgrade replaces the binary by renaming over it, so the service needs
// write access to the directory holding it.
func selfWritable() error {
	exe, err := Executable()
	if err != nil {
		return err
	}
	if syscall.Access(filepath.Dir(exe), 2 /* W_OK */) != nil {
		return fmt.Errorf("%w (%s runs as uid %d and can't replace %s; reinstall with install.sh, which puts the binary in a directory the service owns)",
			ErrUnsupported, filepath.Base(exe), os.Geteuid(), exe)
	}
	return nil
}

// startSelf swaps src in as the binary, records the plan and asks for a restart.
func startSelf(p Plan, src string) error {
	if err := privateDir(p.Dir, true); err != nil {
		return err
	}
	if locked(p.Dir, time.Now()) {
		return ErrBusy
	}
	if c, ok := Compare(p.To, SelfSince); ok && c < 0 {
		return fmt.Errorf("%s can't upgrade itself as a non-root service or in the Docker image; use %s or newer here", p.To, SelfSince)
	}
	got, err := binVersion(src)
	if err != nil {
		return fmt.Errorf("new binary doesn't run: %w", err)
	}
	if p.To != "" && got != p.To {
		return fmt.Errorf("new binary reports %s, expected %s", got, p.To)
	}
	p.To = got
	p.Started = time.Now().Unix()
	var last Result // Started identifies the plan: keep it unique even within one second
	if readJSON(filepath.Join(p.Dir, fResult), &last) == nil && last.Started >= p.Started {
		p.Started = last.Started + 1
	}
	lock := filepath.Join(p.Dir, fLock)
	if err := os.WriteFile(lock, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		return err
	}
	os.Remove(filepath.Join(p.Dir, fBoot))
	os.Remove(filepath.Join(p.Dir, fBoots))
	if err := writeJSON(filepath.Join(p.Dir, fPlan), p); err != nil {
		os.Remove(lock)
		return err
	}
	if err := swapIn(src, p.Target); err != nil {
		os.Remove(lock)
		res := Result{State: StateFailed, From: p.From, To: p.To, Rollback: p.Rollback, Error: err.Error(), Started: p.Started, Finished: time.Now().Unix()}
		writeJSON(filepath.Join(p.Dir, fResult), res)
		return err
	}
	if InContainer() {
		noteContainerVersion(p.Target, got, p.Rollback)
	}
	logf("%s: %s %s -> %s, restarting", p.Service, map[bool]string{true: "rollback", false: "upgrade"}[p.Rollback], p.From, got)
	requestRestart()
	return nil
}

// swapIn keeps the current binary as <target>.prev and puts src in its place. For a rollback
// src is <target>.prev itself: the two trade places.
func swapIn(src, target string) error {
	prev := target + ".prev"
	if err := copyFile(target, prev+".tmp", 0o755); err != nil {
		return fmt.Errorf("back up %s: %w", target, err)
	}
	if err := install(src, target); err != nil {
		os.Remove(prev + ".tmp")
		return fmt.Errorf("install: %w", err)
	}
	if err := os.Rename(prev+".tmp", prev); err != nil {
		logf("keep %s: %v", prev, err)
	}
	return nil
}

// noteContainerVersion keeps the image entrypoint's cache in step: <bin>.version is what it
// believes is installed, and <bin>.hold a version it keeps instead of fetching the latest
// (a rollback); an upgrade clears the hold, so later restarts follow the latest release again.
func noteContainerVersion(target, version string, hold bool) {
	os.WriteFile(target+".version", []byte(version+"\n"), 0o644)
	if hold {
		os.WriteFile(target+".hold", []byte(version+"\n"), 0o644)
	} else {
		os.Remove(target + ".hold")
	}
}

// pendingSelf is the self-upgrade plan in dir still waiting for its outcome.
func pendingSelf(dir string) (*Plan, bool) {
	var p Plan
	if readJSON(filepath.Join(dir, fPlan), &p) != nil || p.Init != InitSelf {
		return nil, false
	}
	var r Result
	if readJSON(filepath.Join(dir, fResult), &r) == nil && r.Started == p.Started {
		return nil, false
	}
	return &p, true
}

// Boot runs first thing when a service starts. During a self-upgrade it counts the new
// binary's starts and arms the watchdog; it returns ErrRestartNow after putting the previous
// binary back (too many crashed starts): the caller exits with ExitRestart at once.
func Boot(dir, version string) error {
	p, ok := pendingSelf(dir)
	if !ok {
		return nil
	}
	if p.To != "" && version != p.To {
		// not the binary the plan installed (replaced by hand, or the swap was undone)
		finishSelf(dir, p, StateFailed, fmt.Errorf("%s came back as %s, expected %s", p.Service, version, p.To))
		return nil
	}
	n := 1
	if b, err := os.ReadFile(filepath.Join(dir, fBoots)); err == nil {
		n, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		n++
	}
	os.WriteFile(filepath.Join(dir, fBoots), []byte(strconv.Itoa(n)), 0o600)
	if n > selfMaxBoots {
		rollbackSelf(dir, p, fmt.Sprintf("%s %s stopped %d times before reporting healthy", p.Service, p.To, n-1))
		return ErrRestartNow
	}
	go watchSelf(dir, *p)
	return nil
}

// ErrRestartNow: Boot rolled back; exit with ExitRestart without starting the service.
var ErrRestartNow = errors.New("rolled back; restarting into the previous binary")

// watchSelf rolls back when the new process doesn't become healthy within the plan's timeout,
// counted from the swap (restarts after a crash don't extend it).
func watchSelf(dir string, p Plan) {
	timeout := time.Duration(max(p.Timeout, 30)) * time.Second
	for time.Since(time.Unix(p.Started, 0)) < timeout {
		time.Sleep(time.Second)
		if cur, ok := pendingSelf(dir); !ok || cur.Started != p.Started {
			return // confirmed (or replaced)
		}
	}
	if cur, ok := pendingSelf(dir); ok && cur.Started == p.Started {
		rollbackSelf(dir, &p, fmt.Sprintf("%s %s did not report healthy within %s", p.Service, p.To, timeout))
		requestRestart()
	}
}

// selfHealthy is MarkHealthy's part in a self-upgrade: the new binary is up, record success.
func selfHealthy(dir, version string) {
	if p, ok := pendingSelf(dir); ok && (p.To == "" || p.To == version) {
		finishSelf(dir, p, StateUpgraded, nil)
	}
}

// rollbackSelf puts the binary the plan replaced back and records why.
func rollbackSelf(dir string, p *Plan, reason string) {
	prev := p.Target + ".prev"
	if err := install(prev, p.Target); err != nil {
		finishSelf(dir, p, StateFailed, fmt.Errorf("%s; rollback failed: %v", reason, err))
		return
	}
	if InContainer() {
		noteContainerVersion(p.Target, p.From, true) // don't fetch the failing release again
	}
	finishSelf(dir, p, StateRolledBack, errors.New(reason))
}

func finishSelf(dir string, p *Plan, state string, err error) {
	res := Result{State: state, From: p.From, To: p.To, Rollback: p.Rollback, Started: p.Started, Finished: time.Now().Unix()}
	if err != nil {
		res.Error = err.Error()
	}
	if werr := writeJSON(filepath.Join(dir, fResult), res); werr != nil {
		logf("record upgrade result: %v", werr)
	}
	os.Remove(filepath.Join(dir, fBoots))
	os.Remove(filepath.Join(dir, fLock))
	logf("%s: %s %s -> %s %s", p.Service, state, p.From, p.To, res.Error)
}
