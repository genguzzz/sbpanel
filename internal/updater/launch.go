package updater

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// envBinary is a system binary (bin_t under SELinux) that execs the helper for us.
//
// The helper is staged in the service's data directory (the sandbox only lets the service write
// there), which SELinux labels var_lib_t. systemd (init_t) may not execute var_lib_t files, so a
// transient unit started straight on helper.bin dies with status=203/EXEC on AlmaLinux/RHEL with
// SELinux enforcing. Started on /usr/bin/env, the unit runs as unconfined_service_t, the same
// domain as the service itself, which may execute it. No policy change or relabel is needed,
// and without SELinux it's just one more exec.
func envBinary() string {
	for _, p := range []string{"/usr/bin/env", "/bin/env"} {
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0 {
			return p
		}
	}
	if p, err := exec.LookPath("env"); err == nil {
		return p
	}
	return ""
}

// systemdRunArgs is the systemd-run command line that starts the helper as a transient unit.
func systemdRunArgs(unit, service, helper, dir string) []string {
	args := []string{"--unit=" + unit, "--description=sbpanel upgrade of " + service}
	if env := envBinary(); env != "" {
		args = append(args, env)
	}
	return append(args, helper, "upgrade-helper", "--dir", dir)
}

// Waiting for the helper to start. It takes the lock right after reading the plan, well
// within launchWait; a helper that's slower than that is left alone (ReadStatus notices one
// that never reports).
var (
	launchWait = 15 * time.Second
	launchPoll = 200 * time.Millisecond
)

// errHelperStart wraps a helper that ended before it began the upgrade.
var errHelperStart = errors.New("upgrade helper failed to start")

// waitLaunched returns once the helper has taken the lock (or already finished). exited reports
// whether the helper is gone, with whatever the service manager says about why; a helper that's
// gone without taking the lock or leaving a result failed to start, and the plan is recorded as
// failed so the status (and the panel) show it instead of a silent no-op.
func waitLaunched(p Plan, exited func() (bool, string)) error {
	deadline := time.Now().Add(launchWait)
	for {
		gone, why := exited() // before looking for the lock: a helper may finish in between
		if locked(p.Dir, time.Now()) || hasResult(p.Dir, p.Started) {
			return nil
		}
		if gone {
			err := fmt.Errorf("%w: %s", errHelperStart, why)
			res := Result{State: StateFailed, From: p.From, To: p.To, Rollback: p.Rollback, Error: err.Error(),
				Started: p.Started, Finished: time.Now().Unix()}
			if werr := writeJSON(filepath.Join(p.Dir, fResult), res); werr != nil {
				logf("record failed start: %v", werr)
			}
			os.Remove(filepath.Join(p.Dir, fNew))
			os.Remove(filepath.Join(p.Dir, fHelper))
			return err
		}
		if !time.Now().Before(deadline) {
			return nil
		}
		time.Sleep(launchPoll)
	}
}

func hasResult(dir string, started int64) bool {
	var r Result
	return readJSON(filepath.Join(dir, fResult), &r) == nil && r.Started == started
}

// unitExited asks systemd whether a transient unit is still running.
var unitExited = func(unit string) (bool, string) {
	out, err := exec.Command("systemctl", "show", "-p", "ActiveState", "-p", "Result",
		"-p", "ExecMainCode", "-p", "ExecMainStatus", unit+".service").Output()
	if err != nil {
		return false, "" // can't tell: keep waiting until launchWait
	}
	return parseUnitState(unit, string(out), func() string {
		b, _ := exec.Command("journalctl", "-u", unit+".service", "-n", "5", "--no-pager", "-o", "cat").Output()
		return strings.TrimSpace(string(b))
	})
}

// parseUnitState reads "systemctl show" output: the unit is gone once it's failed or inactive.
func parseUnitState(unit, show string, journal func() string) (bool, string) {
	kv := map[string]string{}
	for _, ln := range strings.Split(show, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(ln), "="); ok {
			kv[k] = v
		}
	}
	switch kv["ActiveState"] {
	case "failed", "inactive":
	default:
		return false, ""
	}
	why := unit + ": " + kv["ActiveState"]
	if r := kv["Result"]; r != "" && r != "success" {
		why += ", result " + r
	}
	if s := kv["ExecMainStatus"]; s != "" && s != "0" {
		why += ", status " + s
		if s == "203" {
			why += "/EXEC (systemd could not execute the helper; on SELinux hosts see `ausearch -m avc -ts recent`)"
		}
	}
	if j := journal(); j != "" {
		why += "\n--- journal ---\n" + j
	}
	return true, why
}
