package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	supervisor "github.com/bartdeboer/go-supervisor"
)

func TestImmediateStartupExit(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config")
	services := []supervisor.Service{{
		Name: "fast", Cwd: dir, Restart: supervisor.RestartOnFailure,
		Argv: []string{"sh", "-c", "echo fast >> starts; exit 1"},
	}}
	// Keep startup busy, without generating a later SIGCHLD that could
	// accidentally rescue the first child.
	for i := 1; i < supervisor.MaxServices; i++ {
		services = append(services, supervisor.Service{Name: strconv.Itoa(i), Argv: []string{filepath.Join(dir, "missing")}})
	}
	writeConfig(t, cfg, services...)
	startDaemon(t, cfg)
	waitForLineCount(t, filepath.Join(dir, "starts"), 2, 4*time.Second)
}

func TestOldRestartCannotReviveReplacement(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config")
	svc := supervisor.Service{
		Name: "api", Cwd: dir, Restart: supervisor.RestartOnFailure,
		Argv: []string{"sh", "-c", "echo $$ > leader; echo old >> starts; exit 1"},
	}
	writeConfig(t, cfg, svc)
	cmd := startDaemon(t, cfg)
	path := filepath.Join(dir, "starts")
	waitForLineCount(t, path, 1, 3*time.Second)
	// Wait for wait4, so the old failure has scheduled its restart.
	waitForPIDGone(t, readTestPID(t, filepath.Join(dir, "leader")), time.Second)
	svc.Argv[2] = "echo new >> starts"
	svc.Restart = supervisor.RestartNever
	writeConfig(t, cfg, svc)
	signalDaemon(t, cmd, syscall.SIGHUP)
	waitForLineCount(t, path, 2, 3*time.Second)
	time.Sleep(restartDelay + 250*time.Millisecond)
	if got, err := os.ReadFile(path); err != nil || string(got) != "old\nnew\n" {
		t.Fatalf("unexpected starts: %q, err=%v", got, err)
	}
}

func TestRestartDeadlinesSurviveChurn(t *testing.T) {
	d := daemon{services: map[string]*serviceState{}}
	live := &serviceState{restartAt: time.Now().Add(-time.Second)}
	d.services["sibling"] = live
	for i := 0; i < supervisor.MaxServices*2; i++ {
		state := &serviceState{spec: supervisor.Service{Name: "api"}}
		d.services["api"] = state
		d.scheduleRestart(state)
	}
	next, due := d.nextRestart()
	if next != live {
		t.Fatal("lost overdue sibling restart")
	}
	if due == nil {
		t.Fatal("no wakeup for overdue restart")
	}
	<-due
	delete(d.services, "sibling")
	d.services["api"] = &serviceState{}
	if next, due := d.nextRestart(); next != nil || due != nil {
		t.Fatal("obsolete restart survived replacement")
	}
}

func readTestPID(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 1 {
		t.Fatalf("invalid fixture pid %q", data)
	}
	return pid
}
