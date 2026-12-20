package updater

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// selfSetup: an installed binary at from, a downloaded one at to, restarts recorded not done.
func selfSetup(t *testing.T, from, to string) (Plan, string, *int) {
	t.Helper()
	dir := t.TempDir()
	target := filepath.Join(dir, "bin", "sbmaster")
	os.MkdirAll(filepath.Dir(target), 0o755)
	fakeBin(t, target, from)
	src := filepath.Join(dir, "download.bin")
	fakeBin(t, src, to)
	restarts := 0
	old := requestRestart
	requestRestart = func() { restarts++ }
	t.Cleanup(func() { requestRestart = old })
	p := Plan{Service: "sbmaster", Init: InitSelf, Target: target, Dir: filepath.Join(dir, "upgrade"), From: from, To: to, Timeout: 30}
	return p, src, &restarts
}

func verAt(t *testing.T, p string) string {
	t.Helper()
	v, err := binVersion(p)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func lastResult(t *testing.T, dir string) Result {
	t.Helper()
	var r Result
	if err := readJSON(filepath.Join(dir, fResult), &r); err != nil {
		t.Fatalf("no result: %v", err)
	}
	return r
}

func TestSelfUpgradeHealthy(t *testing.T) {
	p, src, restarts := selfSetup(t, "v0.4.11", "v0.4.12")
	if err := Start(p, src); err != nil {
		t.Fatal(err)
	}
	if *restarts != 1 || verAt(t, p.Target) != "v0.4.12" || verAt(t, p.Target+".prev") != "v0.4.11" {
		t.Fatalf("swap: restarts %d, now %s", *restarts, verAt(t, p.Target))
	}
	if st := ReadStatus(p.Dir, p.Target); !st.Running || !st.CanRollback {
		t.Fatalf("status while restarting: %+v", st)
	}
	if err := Start(p, src); !errors.Is(err, ErrBusy) {
		t.Fatalf("second start: %v", err)
	}
	// the new process starts and reports healthy
	if err := Boot(p.Dir, "v0.4.12"); err != nil {
		t.Fatal(err)
	}
	if err := MarkHealthy(p.Dir, "v0.4.12"); err != nil {
		t.Fatal(err)
	}
	r := lastResult(t, p.Dir)
	if r.State != StateUpgraded || r.From != "v0.4.11" || r.To != "v0.4.12" {
		t.Fatalf("result %+v", r)
	}
	if st := ReadStatus(p.Dir, p.Target); st.Running {
		t.Fatal("still running after confirmation")
	}
	// later starts leave the result alone
	if err := Boot(p.Dir, "v0.4.12"); err != nil || lastResult(t, p.Dir).State != StateUpgraded {
		t.Fatal("boot after success changed the result")
	}
}

func TestSelfUpgradeCrashLoopRollsBack(t *testing.T) {
	p, src, _ := selfSetup(t, "v0.4.11", "v0.4.12")
	if err := Start(p, src); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= selfMaxBoots; i++ {
		if err := Boot(p.Dir, "v0.4.12"); err != nil {
			t.Fatalf("boot %d: %v", i, err)
		}
	}
	if err := Boot(p.Dir, "v0.4.12"); !errors.Is(err, ErrRestartNow) {
		t.Fatalf("boot past the limit: %v", err)
	}
	if verAt(t, p.Target) != "v0.4.11" {
		t.Fatalf("not rolled back: %s", verAt(t, p.Target))
	}
	if r := lastResult(t, p.Dir); r.State != StateRolledBack || r.Error == "" {
		t.Fatalf("result %+v", r)
	}
	// the old binary starts normally
	if err := Boot(p.Dir, "v0.4.11"); err != nil {
		t.Fatal(err)
	}
}

func TestSelfUpgradeWatchdog(t *testing.T) {
	p, src, restarts := selfSetup(t, "v0.4.11", "v0.4.12")
	if err := Start(p, src); err != nil {
		t.Fatal(err)
	}
	// pretend the swap happened long ago: the new process never became healthy
	var plan Plan
	readJSON(filepath.Join(p.Dir, fPlan), &plan)
	plan.Started = time.Now().Add(-time.Hour).Unix()
	writeJSON(filepath.Join(p.Dir, fPlan), plan)
	watchSelf(p.Dir, plan)
	if verAt(t, p.Target) != "v0.4.11" || *restarts != 2 {
		t.Fatalf("watchdog: now %s, restarts %d", verAt(t, p.Target), *restarts)
	}
	if r := lastResult(t, p.Dir); r.State != StateRolledBack {
		t.Fatalf("result %+v", r)
	}
}

func TestSelfRollbackSwaps(t *testing.T) {
	p, src, _ := selfSetup(t, "v0.4.11", "v0.4.12")
	if err := Start(p, src); err != nil {
		t.Fatal(err)
	}
	Boot(p.Dir, "v0.4.12")
	MarkHealthy(p.Dir, "v0.4.12")
	// manual rollback from the panel: the previous binary is the source
	rb := p
	rb.From, rb.To, rb.Rollback = "v0.4.12", "v0.4.11", true
	if err := Start(rb, p.Target+".prev"); err != nil {
		t.Fatal(err)
	}
	if verAt(t, p.Target) != "v0.4.11" || verAt(t, p.Target+".prev") != "v0.4.12" {
		t.Fatalf("rollback swap: %s / %s", verAt(t, p.Target), verAt(t, p.Target+".prev"))
	}
	Boot(p.Dir, "v0.4.11")
	MarkHealthy(p.Dir, "v0.4.11")
	if r := lastResult(t, p.Dir); r.State != StateUpgraded || !r.Rollback {
		t.Fatalf("result %+v", r)
	}
}

func TestSelfRefusesOldTargetsAndBadBinaries(t *testing.T) {
	p, src, restarts := selfSetup(t, "v0.4.11", "v0.4.10")
	if err := Start(p, src); err == nil {
		t.Fatal("downgrade below SelfSince accepted")
	}
	p, src, restarts = selfSetup(t, "v0.4.11", "v0.4.13")
	p.To = "v0.4.12"
	if err := Start(p, src); err == nil {
		t.Fatal("version mismatch accepted")
	}
	if *restarts != 0 || verAt(t, p.Target) != "v0.4.11" {
		t.Fatal("a refused upgrade touched the binary")
	}
}

func TestContainerHold(t *testing.T) {
	t.Setenv("SBP_CONTAINER", "1")
	p, src, _ := selfSetup(t, "v0.4.11", "v0.4.12")
	os.WriteFile(p.Target+".hold", []byte("v0.4.11\n"), 0o644)
	if err := Start(p, src); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p.Target + ".version"); string(b) != "v0.4.12\n" {
		t.Fatalf("version file %q", b)
	}
	if _, err := os.Stat(p.Target + ".hold"); err == nil {
		t.Fatal("upgrade kept the hold")
	}
	// crash loop: the rollback holds the old version so the entrypoint doesn't fetch the new one again
	for i := 0; i <= selfMaxBoots; i++ {
		Boot(p.Dir, "v0.4.12")
	}
	if b, _ := os.ReadFile(p.Target + ".hold"); string(b) != "v0.4.11\n" {
		t.Fatalf("hold after rollback %q", b)
	}
}

func TestDetectContainer(t *testing.T) {
	t.Setenv("SBP_CONTAINER", "1")
	t.Setenv("SBP_SUPERVISED", "")
	if _, _, err := Detect("sbmaster"); !errors.Is(err, ErrContainer) {
		t.Fatalf("old image: %v", err)
	}
	t.Setenv("SBP_SUPERVISED", "1")
	t.Setenv("SBP_VERSION", "v0.4.11")
	if _, _, err := Detect("sbmaster"); !errors.Is(err, ErrPinned) {
		t.Fatalf("pinned: %v", err)
	}
	t.Setenv("SBP_VERSION", "latest")
	if _, init, err := Detect("sbmaster"); err != nil || init != InitSelf {
		t.Fatalf("supervised: %s %v", init, err)
	}
}
