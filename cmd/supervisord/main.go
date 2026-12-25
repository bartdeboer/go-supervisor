package main

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	supervisor "github.com/bartdeboer/go-supervisor"
)

const (
	defaultStopTimeout = 5 * time.Second
	restartDelay       = time.Second
	maxRestartDelay    = 30 * time.Second
	stableRuntime      = 10 * time.Second
)

func main() {
	tuneRuntime()

	configPath, park, fallback, err := parseArgs(os.Args[1:])
	if err != nil {
		fatal(err)
	}
	cfg := loadConfig(configPath, park)
	warn("loaded " + strconv.Itoa(len(cfg.Services)) + " services")
	if park {
		warn("park mode requested")
	}
	if len(fallback) > 0 {
		warn("fallback command configured: " + strings.Join(fallback, " "))
	}
	if park {
		runDaemon(configPath, cfg)
	}
}

func tuneRuntime() {
	// supervisord is an event loop, not a CPU-bound worker. Keeping a single P
	// trims the parked PID-1 footprint while still allowing operators to opt out.
	if os.Getenv("GOMAXPROCS") == "" {
		runtime.GOMAXPROCS(1)
	}
}

func loadConfig(path string, failOpen bool) supervisor.Config {
	cfg, err := supervisor.ReadConfigFile(path)
	if err == nil {
		return cfg
	}
	if errors.Is(err, os.ErrNotExist) {
		return supervisor.Config{}
	}
	if failOpen {
		warn("could not read config; parking with no services: " + err.Error())
		return supervisor.Config{}
	}
	fatal(err)
	return supervisor.Config{}
}

func reloadConfig(path string) (supervisor.Config, bool) {
	cfg, err := supervisor.ReadConfigFile(path)
	if err == nil {
		return cfg, true
	}
	if errors.Is(err, os.ErrNotExist) {
		return supervisor.Config{}, true
	}
	warn("could not reload config; keeping current services: " + err.Error())
	return supervisor.Config{}, false
}

type daemon struct {
	configPath string
	services   map[string]*serviceState
	byPID      map[int]*serviceState
	stopping   bool
}

type serviceState struct {
	spec            supervisor.Service
	pid             int // unreaped leader
	pgid            int
	groupFD         int
	desiredStop     bool
	startedAt       time.Time
	restartFailures int
	restartAt       time.Time
}

func runDaemon(configPath string, cfg supervisor.Config) {
	d := &daemon{
		configPath: configPath,
		services:   map[string]*serviceState{},
		byPID:      map[int]*serviceState{},
	}
	signals := make(chan os.Signal, 16)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGHUP, syscall.SIGCHLD)
	d.applyConfig(cfg)
	d.reapExitedChildren()
	for {
		next, due := d.nextRestart()
		select {
		case sig := <-signals:
			switch sig {
			case syscall.SIGCHLD:
				d.reapExitedChildren()
			case syscall.SIGHUP:
				warn("received hangup; reloading config")
				cfg, ok := reloadConfig(configPath)
				if ok {
					d.applyConfig(cfg)
				}
			default:
				warn("received " + sig.String() + "; stopping services")
				d.shutdown()
				return
			}
		case <-due:
			next.restartAt = time.Time{}
			d.startState(next)
		}
	}
}

func (d *daemon) applyConfig(cfg supervisor.Config) {
	desired := map[string]supervisor.Service{}
	for _, svc := range cfg.Services {
		desired[svc.Name] = svc
	}

	allStopped := true
	for name, state := range d.services {
		svc, keep := desired[name]
		if keep && !state.desiredStop && sameService(state.spec, svc) {
			continue
		}
		warn("stopping changed or removed service: " + name)
		if !d.stopServices([]*serviceState{state}, stopTimeout(state.spec)) {
			allStopped = false
			continue
		}
		delete(d.services, name)
	}
	if !allStopped {
		warn("reload incomplete; retry after remaining groups stop")
		return
	}

	for _, svc := range cfg.Services {
		if _, ok := d.services[svc.Name]; ok {
			continue
		}
		state := &serviceState{spec: svc}
		d.services[svc.Name] = state
		d.startState(state)
	}
}

func (d *daemon) startState(state *serviceState) {
	if d.stopping || len(state.spec.Argv) == 0 {
		return
	}
	// A failed leader can leave workers behind even on a policy restart.
	if !state.releaseIfStopped() && !d.stopServices([]*serviceState{state}, stopTimeout(state.spec)) {
		return
	}
	state.desiredStop = false
	cmd := exec.Command(state.spec.Argv[0], state.spec.Argv[1:]...)
	cmd.Dir = state.spec.Cwd
	cmd.Env = mergeEnv(os.Environ(), state.spec.Env)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		warn("start failed for " + state.spec.Name + ": " + err.Error())
		if state.spec.Restart != supervisor.RestartNever {
			d.scheduleRestart(state)
		}
		return
	}
	state.pid = cmd.Process.Pid
	state.pgid = state.pid
	state.groupFD = openGroup(state.pid)
	state.startedAt = time.Now()
	d.byPID[state.pid] = state
	warn("started service " + state.spec.Name + " pid=" + strconv.Itoa(state.pid))
	if err := cmd.Process.Release(); err != nil {
		warn("release failed for " + state.spec.Name + ": " + err.Error())
	}
}

func (d *daemon) reapExitedChildren() {
	for {
		var status syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &status, syscall.WNOHANG, nil)
		if pid > 0 {
			d.reapPID(pid, status)
			continue
		}
		if pid == 0 || errors.Is(err, syscall.ECHILD) {
			return
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		warn("reap error: " + err.Error())
		return
	}
}

func (d *daemon) reapPID(pid int, status syscall.WaitStatus) {
	state := d.byPID[pid]
	delete(d.byPID, pid)
	if state == nil {
		warn("reaped child pid=" + strconv.Itoa(pid) + " status=" + exitStatusText(status))
		return
	}
	state.pid = 0
	state.releaseIfStopped() // Release the group handle if the leader was the last member.
	warn("service " + state.spec.Name + " exited status=" + exitStatusText(status))
	if state.desiredStop || d.stopping || d.services[state.spec.Name] != state {
		return
	}
	if shouldRestart(state.spec.Restart, status) {
		if time.Since(state.startedAt) >= stableRuntime {
			state.restartFailures = 0
		} else {
			state.restartFailures++
		}
		d.scheduleRestart(state)
	}
}

func shouldRestart(policy supervisor.RestartPolicy, status syscall.WaitStatus) bool {
	switch policy {
	case supervisor.RestartAlways:
		return true
	case supervisor.RestartOnFailure:
		return !status.Exited() || status.ExitStatus() != 0
	default:
		return false
	}
}

func (d *daemon) scheduleRestart(state *serviceState) {
	if d.stopping || state == nil || d.services[state.spec.Name] != state {
		return
	}
	delay := restartBackoff(state.restartFailures)
	warn("scheduling restart for " + state.spec.Name + " in " + delay.String())
	state.restartAt = time.Now().Add(delay)
}

// The event loop owns the deadlines. Removing a state cancels its restart;
// a slow reload can delay a deadline but never discard it.
func (d *daemon) nextRestart() (*serviceState, <-chan time.Time) {
	var next *serviceState
	for _, state := range d.services {
		if !state.restartAt.IsZero() && (next == nil || state.restartAt.Before(next.restartAt)) {
			next = state
		}
	}
	if next == nil {
		return nil, nil
	}
	return next, time.After(time.Until(next.restartAt))
}

func restartBackoff(failures int) time.Duration {
	if failures <= 1 {
		return restartDelay
	}
	delay := restartDelay
	for i := 1; i < failures; i++ {
		delay *= 2
		if delay >= maxRestartDelay {
			return maxRestartDelay
		}
	}
	return delay
}

func sameService(a, b supervisor.Service) bool {
	if a.Name != b.Name || a.Cwd != b.Cwd || a.Restart != b.Restart || a.StopTimeoutMs != b.StopTimeoutMs {
		return false
	}
	if len(a.Argv) != len(b.Argv) || len(a.Env) != len(b.Env) {
		return false
	}
	for i := range a.Argv {
		if a.Argv[i] != b.Argv[i] {
			return false
		}
	}
	for i := range a.Env {
		if a.Env[i] != b.Env[i] {
			return false
		}
	}
	return true
}

func mergeEnv(base []string, overrides []string) []string {
	out := append([]string(nil), base...)
	positions := make(map[string]int, len(out)+len(overrides))
	for i, entry := range out {
		if key, ok := envKey(entry); ok {
			positions[key] = i
		}
	}
	for _, entry := range overrides {
		key, ok := envKey(entry)
		if !ok {
			continue
		}
		if pos, exists := positions[key]; exists {
			out[pos] = entry
			continue
		}
		positions[key] = len(out)
		out = append(out, entry)
	}
	return out
}

func envKey(entry string) (string, bool) {
	idx := strings.IndexByte(entry, '=')
	if idx <= 0 {
		return "", false
	}
	return entry[:idx], true
}

func (d *daemon) shutdown() {
	d.stopping = true
	var states []*serviceState
	timeout := defaultStopTimeout
	for _, state := range d.services {
		if !state.releaseIfStopped() {
			states = append(states, state)
			timeout = max(timeout, stopTimeout(state.spec))
		}
	}
	d.stopServices(states, timeout)
}

func (d *daemon) stopServices(states []*serviceState, timeout time.Duration) bool {
	for _, state := range states {
		state.desiredStop = true
		state.restartAt = time.Time{}
		state.signalGroup(syscall.SIGTERM)
	}
	if d.waitStopped(states, timeout) {
		return true
	}
	for _, state := range states {
		state.signalGroup(syscall.SIGKILL)
	}
	if d.waitStopped(states, time.Second) {
		return true
	}
	for _, state := range states {
		if !state.releaseIfStopped() {
			warn("could not confirm group stopped: " + state.spec.Name)
		}
	}
	return false
}

func (d *daemon) waitStopped(states []*serviceState, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		d.reapExitedChildren()
		done := true
		for _, state := range states {
			if !state.releaseIfStopped() {
				done = false
			}
		}
		if done || !time.Now().Before(deadline) {
			return done
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Numeric group signals are safe only while we still own the unreaped
// leader. After wait4 the number can be recycled; never signal it again.
func (s *serviceState) signalGroup(sig syscall.Signal) {
	if s.releaseIfStopped() {
		return
	}
	var err error
	if s.pid != 0 {
		err = syscall.Kill(-s.pid, sig)
	} else if s.groupFD >= 0 {
		err = signalGroupFD(s.groupFD, sig)
	} else {
		err = syscall.ENOSYS
	}
	if err != nil && err != syscall.ESRCH {
		warn(sig.String() + " failed for " + s.spec.Name + ": " + err.Error())
	}
}

func (s *serviceState) releaseIfStopped() bool {
	if s.pid != 0 {
		return false
	}
	if s.pgid == 0 {
		return true
	}
	// A zero signal only probes for absence. A reused ID can delay
	// launch, but cannot cause us to send TERM or KILL to a new group.
	if syscall.Kill(-s.pgid, 0) != syscall.ESRCH {
		return false
	}
	if s.groupFD >= 0 {
		syscall.Close(s.groupFD)
	}
	s.pgid = 0
	s.groupFD = -1
	return true
}

func stopTimeout(svc supervisor.Service) time.Duration {
	if svc.StopTimeoutMs == 0 {
		return defaultStopTimeout
	}
	return time.Duration(svc.StopTimeoutMs) * time.Millisecond
}

func exitStatusText(status syscall.WaitStatus) string {
	if status.Exited() {
		return "exit=" + strconv.Itoa(status.ExitStatus())
	}
	if status.Signaled() {
		return "signal=" + status.Signal().String()
	}
	return strconv.Itoa(int(status))
}

func parseArgs(args []string) (configPath string, park bool, fallback []string, err error) {
	park = true
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--config":
			i++
			if i >= len(args) || args[i] == "" {
				return "", false, nil, errors.New("missing --config value")
			}
			configPath = args[i]
		case "--park":
			park = true
		case "--no-park":
			park = false
		case "--":
			fallback = append([]string(nil), args[i+1:]...)
			i = len(args)
		case "--help", "-h":
			return "", false, nil, errHelp{}
		default:
			return "", false, nil, errors.New("unknown argument: " + args[i])
		}
	}
	configPath = supervisor.ConfigPath(configPath, os.Getenv)
	return configPath, park, fallback, nil
}

type errHelp struct{}

func (errHelp) Error() string { return usage() }

func fatal(err error) {
	warn(err.Error())
	_, _ = os.Stderr.WriteString(usage() + "\n")
	os.Exit(2)
}

func warn(s string) {
	_, _ = os.Stderr.WriteString("supervisord: " + s + "\n")
}

func usage() string {
	return "usage: supervisord [--config <path>] [--no-park] [-- <fallback> [args...]]"
}
