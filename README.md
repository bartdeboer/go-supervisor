# go-supervisor

Small standalone supervisor tools for durable sandbox services.

## Binaries

- `supervisord` is the tiny data-plane daemon intended to run as PID 1 in a
  sandbox container.
- `supervisorctl` is the human/agent-facing companion CLI for editing the
  durable service config.
- `supervisor` runs one foreground CLI process and restarts it according to a
  selected exit policy.

`supervisord` intentionally avoids the companion CLI dependencies. The daemon
loads the compiled config, starts configured services, reaps children through a
single `wait4` path, restarts services according to policy, reloads on `SIGHUP`,
and stops service process groups on `SIGTERM`/`SIGINT`/`SIGQUIT`.

Reload semantics are deliberately fail-safe:

- a valid config is reconciled with the running services,
- a missing config is treated as an empty config and stops configured services,
- a malformed config is ignored and the current services keep running.

Reload stops changed and removed services before starting new ones. Unchanged
services keep their restart deadlines. Each stop allows the configured grace
period for TERM (default 5 seconds), then up to one second after KILL. These
waits are sequential and can delay signal handling. If a stop cannot be
confirmed, the daemon logs the incomplete reload and skips the launch phase.
It does not undo completed stops. Resolve the remaining group and reload again.

Use foreground services that keep their workers in the original process group.
Detached descendants are outside this contract. After reaping the leader,
the daemon will only signal remaining workers through a group-capable pidfd
(Linux 6.9+ on supported architectures, subject to syscall policy). Without
that support it can still observe group exit, but will not risk signalling
a recycled group number. A policy restart also waits for the old group to stop.

## Config path

Both binaries resolve the config path as:

1. explicit `--config` where supported by the command,
2. `SUPERVISORD_CONFIG`,
3. `/home/agent/state/supervisord.config.bin`.

The config format is owned by the root `supervisor` package and encoded with `go-tape`.

Service environment entries override inherited environment variables with the
same key.

## Basic use

```bash
supervisorctl service enable --name web --cwd /home/agent/services/web -- ./web-server
supervisorctl service list
supervisorctl service remove web
```

`supervisorctl reload` sends `SIGHUP` to `supervisord` when it is PID 1.

Use `supervisor` when a command should remain attached to the current terminal:

```bash
supervisor [--restart=complete|error|never|code] [--restart-code=<n>] <command> [args...]
```

On macOS and Linux, `SIGUSR1` asks `supervisor` to restart its child. Interrupt
and termination signals stop the child and supervisor together.
