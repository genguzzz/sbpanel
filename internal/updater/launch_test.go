package updater

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The transient unit must start on a system binary that execs the helper: systemd may not execute
// helper.bin itself where SELinux labels the data directory var_lib_t.
func TestSystemdRunExecsHelperThroughEnv(t *testing.T) {
	args := systemdRunArgs("sbnode-upgrade-1", "sbnode", "/var/lib/sbnode/upgrade/helper.bin", "/var/lib/sbnode/upgrade")
	h := slices.Index(args, "/var/lib/sbnode/upgrade/helper.bin")
	if h < 1 || filepath.Base(args[h-1]) != "env" {
		t.Fatalf("helper not run through env: %q", args)
	}
	if !strings.HasPrefix(args[h-1], "/") {
		t.Fatalf("env must be an absolute path: %q", args)
	}
	if got := strings.Join(args[h:], " "); got != "/var/lib/sbnode/upgrade/helper.bin upgrade-helper --dir /var/lib/sbnode/upgrade" {
		t.Fatalf("helper command %q", got)
	}
	if args[0] != "--unit=sbnode-upgrade-1" {
		t.Fatalf("unit flag %q", args[0])
	}
}

func launchPlan(t *testing.T) Plan {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, fNew), []byte("x"), 0o755)
	os.WriteFile(filepath.Join(dir, fHelper), []byte("x"), 0o755)
	return Plan{Service: "sbnode", Init: "systemd", Dir: dir, From: "v0.4.8", To: "v0.4.10", Started: time.Now().Unix()}
}

func fastLaunch(t *testing.T) {
	w, p := launchWait, launchPoll
	launchWait, launchPoll = 300*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { launchWait, launchPoll = w, p })
}

func TestHelperThatNeverRanFailsTheUpgrade(t *testing.T) {
	fastLaunch(t)
	p := launchPlan(t)
	writeJSON(filepath.Join(p.Dir, fPlan), p)
	err := waitLaunched(p, func() (bool, string) { return true, "sbnode-upgrade-1: failed, status 203/EXEC" })
	if !errors.Is(err, errHelperStart) || !strings.Contains(err.Error(), "203/EXEC") {
		t.Fatalf("err = %v", err)
	}
	st := ReadStatus(p.Dir, "")
	if st.Running || st.Last == nil || st.Last.State != StateFailed || st.Last.Started != p.Started || !strings.Contains(st.Last.Error, "203") {
		t.Fatalf("status = %+v last %+v", st, st.Last)
	}
	for _, f := range []string{fNew, fHelper} {
		if _, err := os.Stat(filepath.Join(p.Dir, f)); err == nil {
			t.Fatalf("%s left behind", f)
		}
	}
}

func TestHelperThatTookTheLockIsRunning(t *testing.T) {
	fastLaunch(t)
	p := launchPlan(t)
	calls := 0
	err := waitLaunched(p, func() (bool, string) {
		if calls++; calls == 3 {
			os.WriteFile(filepath.Join(p.Dir, fLock), []byte("1"), 0o600)
		}
		return false, ""
	})
	if err != nil {
		t.Fatal(err)
	}
	if hasResult(p.Dir, p.Started) {
		t.Fatal("a running helper must not get a result written for it")
	}
}

// A helper may finish (lock gone, result written) before the first look.
func TestHelperThatAlreadyFinished(t *testing.T) {
	fastLaunch(t)
	p := launchPlan(t)
	writeJSON(filepath.Join(p.Dir, fResult), Result{State: StateUpgraded, Started: p.Started})
	if err := waitLaunched(p, func() (bool, string) { return true, "exited" }); err != nil {
		t.Fatal(err)
	}
	var r Result
	readJSON(filepath.Join(p.Dir, fResult), &r)
	if r.State != StateUpgraded {
		t.Fatalf("result overwritten: %+v", r)
	}
}

// A slow helper that is still running is left alone after launchWait.
func TestSlowHelperIsLeftAlone(t *testing.T) {
	fastLaunch(t)
	p := launchPlan(t)
	if err := waitLaunched(p, func() (bool, string) { return false, "" }); err != nil {
		t.Fatal(err)
	}
}

func TestParseUnitState(t *testing.T) {
	journal := func() string { return "Failed to execute helper.bin: Permission denied" }
	gone, why := parseUnitState("sbnode-upgrade-1", "ActiveState=failed\nResult=exit-code\nExecMainCode=1\nExecMainStatus=203\n", journal)
	if !gone || !strings.Contains(why, "status 203/EXEC") || !strings.Contains(why, "SELinux") || !strings.Contains(why, "Permission denied") {
		t.Fatalf("gone=%v why=%q", gone, why)
	}
	if gone, _ := parseUnitState("u", "ActiveState=active\nResult=success\nExecMainStatus=0\n", journal); gone {
		t.Fatal("an active unit is not gone")
	}
	if gone, _ := parseUnitState("u", "ActiveState=activating\n", journal); gone {
		t.Fatal("an activating unit is not gone")
	}
	// a transient unit that already ran and was collected shows up as inactive
	if gone, _ := parseUnitState("u", "ActiveState=inactive\nResult=success\nExecMainStatus=0\n", func() string { return "" }); !gone {
		t.Fatal("an inactive unit is gone")
	}
}

// A plan whose helper never took the lock or wrote a result is reported as failed once the grace
// period is over, so the panel doesn't show the old version as a quiet success.
func TestReadStatusHelperNeverReported(t *testing.T) {
	dir := t.TempDir()
	started := time.Now().Add(-helperGrace - time.Minute).Unix()
	writeJSON(filepath.Join(dir, fPlan), Plan{From: "v0.4.8", To: "v0.4.10", Started: started})
	st := ReadStatus(dir, "")
	if st.Running || st.Last == nil || st.Last.State != StateFailed || st.Last.Started != started || st.Last.Finished == 0 || st.Last.To != "v0.4.10" {
		t.Fatalf("status %+v last %+v", st, st.Last)
	}
	// still within the grace period: in flight
	writeJSON(filepath.Join(dir, fPlan), Plan{From: "v0.4.8", To: "v0.4.10", Started: time.Now().Unix()})
	if st := ReadStatus(dir, ""); !st.Running {
		t.Fatalf("fresh plan not running: %+v", st)
	}
}
