# AGENTS.md

Notes for AI agents (and people) working on Lucy. Read the README first for what it does.

## Layout

- `bin/lucy`, `lucy/` - the converter (Python 3, stdlib only). Runs where Docker is.
  - `convert.py` - normalizes compose (`docker compose config --format json`), exports images, writes `manifest.json`.
  - `cli.py` - `convert`, `image`, `run`, `deploy` commands. `dockerrun.py` turns `docker run` flags into a compose service.
  - `util.py` - shell helpers and the self-extracting installer header (`RUN_HEADER`).
- `runtime/` - `lucy-rt`, one static Go binary with many subcommands. It is copied into every image as `/.lucy/init`.
  - `types.go` - the manifest schema (shared with the Python side) and the per-service `RunConfig`.
  - `init.go`, `exec.go`, `health.go`, `dns.go`, `netcfg.go` - what runs inside each service.
  - `deploy.go`, `ops.go` - deployer and lifecycle commands (`status`, `logs`, `exec`, `up`, `down`, `destroy`).
  - `backend_native.go` (systemd), `single.go` (Proxmox, one LXC), `backend_pct.go` (Proxmox, LXC per service), `backend_lxc.go` (plain LXC).
  - `shim.go` - fake Docker Engine API served on the `docker.sock` that services mount.
- `router/` - Alpine image used as the NAT router in Proxmox multi mode.
- `tests/` - `mailcow_e2e.py`, `run_matrix.py`, and `matrix/` (one folder per compose app, plus `images.json`).

## Build and run

```sh
./build.sh                       # builds build/lucy-rt in a golang container (runs go vet)
./bin/lucy convert tests/compose/smoke -o /tmp/smoke.lucy --script
```

The converter caches exported images in `~/.cache/lucy/images`, keyed by image id plus the runtime's hash, so every runtime rebuild re-exports images.

You can upgrade a live deployment's runtime by replacing `/var/lib/lucy/<project>/bin/lucy-rt` with an atomic `mv` (it's bind-mounted over `/.lucy/init`, so a plain `cp` hits "text file busy"), then restarting the services.

## Testing

- Quick: deploy the smoke project and curl port 8080.
- Real: `tests/mailcow_e2e.py <ip>` (14 checks: web, API, SMTP in and out, IMAP, rspamd, SOGo). Inbound mail can take ~10 minutes to pass because rspamd only re-reads its settings map every few minutes; the test retries.
- Matrix: `SSHPASS=... python3 tests/run_matrix.py --host root@<proxmox> --mode nested|pve ... [names...]` (see `--help`). Results go to `tests/matrix/results/`. Each test has a `test.json` with checks (`http`, `tcp`, `dns`, `exec`, `state`, `health`, `logs`).
- Run tests on a real target (Proxmox or an LXC). WSL can't run the native backend.

## How it works (short)

1. Convert: each image is `docker export`ed to a tar, `/.lucy/init` is appended, then it's zstd-compressed. Everything else goes into `manifest.json`: argv, env, mounts, networks with IPs assigned at convert time, ports, healthchecks, deps.
2. Deploy: the backend creates a rootfs per service, bridges per network, and NAT/port rules (on the host, or in a router CT for multi mode), then writes `ct/<svc>/config.json` for init.
3. Run: `lucy-init` sets up interfaces, `/etc/hosts`, `resolv.conf` and the DNS server on 127.0.0.11, waits for `depends_on`, then starts the app as PID 1 of a new PID namespace and supervises it (restart policy, healthchecks, logs to `ct/<svc>/container.log`). State goes to `state/<svc>/state.json`, which other services read for dependency checks.

## Gotchas we already hit (don't relearn these)

- `docker compose config` re-escapes `$` as `$$` in every string. `unescape()` undoes it.
- LXC gives every container its own `boot_id`. Use `bootID()` (derived from `CLOCK_BOOTTIME`) to compare boots across services.
- Never trust a dependency's old `state.json` after a restart. Health is cleared on stop, and `service_started` ignores old `exited` states.
- Proxmox rejects `lxc.namespace.share.net`. For `network_mode: host`/`service:` in multi mode, a pre-start hook bind-mounts the target's netns. The hook runs under the `lxc-start` AppArmor profile, which blocks mounts, so it hands the bind off via `systemd-run`.
- `lxc-info -H` still prints `State:`/`PID:` labels. Parse by key.
- systemd enters `NetworkNamespacePath=` before *every* `Exec*` line, including `ExecStartPre=+`, so the netns must exist beforehand. `lucy-<project>-net.service` creates them.
- systemd's private `/dev` is read-only and links `/dev/log` to the host journal. Init remounts `/dev` rw and removes that link (syslog-ng in mailcow images needs to own `/dev/log`).
- TTY services need `/dev/console` (runc maps the pty there; dovecot `chmod`s it).
- systemd `TemporaryFileSystem=` defaults to mode 0755. Docker's tmpfs and `/dev/shm` are 1777 (rspamd breaks otherwise).
- systemd mounts an empty tmpfs on `/run`. The image's original `/run` is saved to `/.lucy/run-seed` and copied back at start.
- s6-overlay (all linuxserver.io images) refuses to start unless it is PID 1. That's why the app runs in its own PID namespace.
- Never call `sethostname` unless the service really has its own UTS namespace (`RunConfig.UTS`). With `PrivatePIDs`, init is PID 1 but shares the host's hostname. Getting this wrong renames the host.
- The embedded DNS must answer `<service>.<search-domain>` itself. Otherwise a wildcard record in an inherited search domain hijacks AAAA lookups of IPv4-only services.
- `/proc/sys/net` is writable in LXC (`proc:mixed`), the rest of `/proc/sys` isn't. Only net sysctls belong to a service.
- `ulimits` apply to the app *and* to exec and healthcheck processes.
- The app's PID namespace needs its own `/proc` (mongo's entrypoint reads `/proc/1/fd/1`). The exec helper mounts one and makes `/proc/sys` etc. read-only. In Proxmox multi mode this needs `nesting=1` (AppArmor).
- Like runc, stdio pipes are chowned to the app user. Otherwise non-root apps can't reopen `/dev/stderr` (nginx images log there).
- Docker API: list every exposed port in `NetworkSettings.Ports` (null if unpublished), and stream real `/events`. Traefik only lists containers once and then waits for events.
- Docker defaults to keep: capability set `a80425fb`, `ip_unprivileged_port_start=0`, `ping_group_range`, `ndots:0`, a hostname equal to the short container id, and the host's search domains.

## Conventions

- Keep the converter stdlib-only Python and the runtime a single static Go binary with no cgo.
- Anything about images, compose semantics or Docker behavior goes in the manifest at convert time. Anything about the target host (VMIDs, upstream DNS, IPs of the LAN) is decided at deploy time.
- New Docker behaviors should match what dockerd/runc actually do, not what seems nicer.
- Add a matrix test (`tests/matrix/<name>/compose.yml` + `test.json`) for every bug fixed in compose handling.
- Commit messages: short summary line, then details if needed.
