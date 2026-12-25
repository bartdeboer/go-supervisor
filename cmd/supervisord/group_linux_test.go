package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	supervisor "github.com/bartdeboer/go-supervisor"
)

// Give the helper PID 1's orphan-reaping role, not the test runner.
func init() {
	if os.Getenv("SUPERVISORD_TEST_MAIN") == "1" {
		const prSetChildSubreaper = 36
		if _, _, err := syscall.Syscall6(syscall.SYS_PRCTL, prSetChildSubreaper, 1, 0, 0, 0, 0); err != 0 {
			panic(err)
		}
	}
}

func TestReloadStopsStubbornGroup(t *testing.T) {
	fd := openGroup(os.Getpid())
	if fd < 0 {
		t.Skip("pidfd_open unavailable")
	}
	defer syscall.Close(fd)
	if err := signalGroupFD(fd, 0); err != nil && err != syscall.ESRCH {
		t.Skipf("group pidfd signals unavailable: %v", err)
	}
	for _, action := range []string{"change", "remove"} {
		t.Run(action, func(t *testing.T) {
			dir := t.TempDir()
			cfg := filepath.Join(dir, "config")
			// The leader exits on TERM. Its child ignores TERM and retains the group.
			svc := supervisor.Service{Name: "api", Cwd: dir, StopTimeoutMs: 150, Argv: []string{"sh", "-c",
				`sh -c 'trap "" TERM; echo $$ > child; exec sleep 6' & wait`}}
			writeConfig(t, cfg, svc)
			cmd := startDaemon(t, cfg)
			path := filepath.Join(dir, "child")
			waitForLineCount(t, path, 1, 3*time.Second)
			child := readTestPID(t, path)
			if action == "remove" {
				writeConfig(t, cfg)
			} else {
				svc.Argv[2] = `if test -e /proc/$(cat child); then echo overlap; else echo ok; fi > result`
				writeConfig(t, cfg, svc)
			}
			signalDaemon(t, cmd, syscall.SIGHUP)
			if action == "change" {
				result := filepath.Join(dir, "result")
				waitForLineCount(t, result, 1, 3*time.Second)
				if got, err := os.ReadFile(result); err != nil || string(got) != "ok\n" {
					t.Fatalf("replacement: %q, err=%v", got, err)
				}
			}
			waitForPIDGone(t, child, 2*time.Second)
		})
	}
}

// Simulate a recycled group number: the leader is reaped, the number
// exists, but we have no handle proving ownership of the current group.
func TestUnconfirmedStopBlocksLaunchAndCanRetry(t *testing.T) {
	other := exec.Command("sleep", "30")
	other.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = other.Process.Kill()
		_, _ = other.Process.Wait()
	}()
	old := &serviceState{
		spec: supervisor.Service{Name: "api", StopTimeoutMs: 1},
		pgid: other.Process.Pid, groupFD: -1, restartAt: time.Now(),
	}
	d := daemon{services: map[string]*serviceState{"api": old}, byPID: map[int]*serviceState{}}
	cfg := supervisor.Config{Services: []supervisor.Service{{Name: "api", Argv: []string{"true"}}}}
	d.applyConfig(cfg)
	if d.services["api"] != old || !old.desiredStop || !old.restartAt.IsZero() {
		t.Fatal("unconfirmed stop did not block replacement")
	}
	if err := other.Process.Kill(); err != nil {
		t.Fatal("unowned group was signalled:", err)
	}
	if _, err := other.Process.Wait(); err != nil {
		t.Fatal(err)
	}
	d.applyConfig(cfg)
	if d.services["api"] == old || d.services["api"].pid == 0 {
		t.Fatal("did not recover on reload")
	}
	d.shutdown()
}
