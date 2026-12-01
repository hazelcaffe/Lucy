# Testing

Everything here was run on a real Proxmox VE 9.2 host (kernel 7.0) and inside a blank Debian 13 LXC on that host. Nothing ran in Docker on the target side.

## mailcow

mailcow is the big one: 18 containers, fixed IPs, a service on host networking, a service that drives the Docker API, cron jobs through ofelia, DNS lookups everywhere. `tests/mailcow_e2e.py` checks it end to end:

- web UI and admin login
- creating a domain and mailboxes through the API
- container status through mailcow's dockerapi (so the fake Docker API works)
- sending mail with SMTP auth on 587
- receiving mail on port 25 from outside
- reading both mails over IMAP
- rspamd scanning and DKIM signing
- SOGo

| Mode | Result |
|---|---|
| Native, script run in a blank Debian 13 LXC | 14/14 |
| Proxmox single (one LXC for everything) | 14/14, also after a reboot of the LXC and after `--replace` with a new bundle |
| Proxmox multi (one LXC per service) | 14/14, also after starting all 19 LXCs at once in reverse order |
| Plain LXC (`--backend lxc`) in a blank LXC | 14/14, also after a reboot |

## Compose apps and images

`tests/run_matrix.py` converts each project, ships it to the target, installs it, runs checks against it, then removes it. Each folder in `tests/matrix/` has the compose file and a `test.json` with the checks.

**Native mode, all 61 tests: 61/61 passed.**

Compose projects (33): wordpress, nextcloud, gitea, ghost, traefik, portainer, uptime-kuma, vaultwarden, jellyfin, home assistant, pi-hole, prometheus + grafana + node-exporter, nginx proxy manager, paperless-ngx, n8n, seaweedfs, keycloak, mattermost, elasticsearch + kibana, mongo + mongo-express, rabbitmq, phpmyadmin + adminer + mariadb, drupal, heimdall, code-server, redmine, plus 7 feature tests (build contexts, secrets/configs, init jobs, shared network namespaces, network isolation, IPv6, replicas, restart policies, healthchecks, non-root users, dropped capabilities, ulimits, UDP).

Single images (28): nginx, httpd, caddy, traefik/whoami (scratch), static-web-server (scratch), hello-world, redis, postgres, mysql, mariadb, mongo, memcached, registry, mosquitto, nats, consul, vault, influxdb, tomcat, jenkins, node, python, php-apache, grafana, etcd, busybox, a long `docker run` with lots of flags, and a one-shot alpine command.

The checks are real: logging in, writing data and reading it back, DNS queries, running commands inside the services, and Traefik and Portainer controlling the services through the fake Docker API.

**Proxmox modes:** a subset of 11 (traefik, portainer, home assistant, code-server, wordpress, nextcloud, the build/netns/network feature tests, hello-world, the `docker run` flags test):

| Mode | Result |
|---|---|
| Native (inside a blank LXC) | 61/61 |
| Proxmox single | 11/11 |
| Proxmox multi | 11/11 |

## Bugs the tests found

Most of what's listed in the "gotchas" section of [AGENTS.md](AGENTS.md) was found by these tests. A few examples:

- linuxserver.io images (s6-overlay) refuse to start unless they're PID 1
- the mongo image looks at `/proc/1` and needs its own `/proc`
- nginx images log to `/dev/stderr`, which a non-root user can only reopen if it owns the pipe
- Traefik needs exposed ports listed in the Docker API, and Docker events to notice containers that start after it
- rspamd needs `/dev/shm` to be world-writable
- a wildcard DNS record in the host's search domain was hijacking service names

## Running the tests yourself

```sh
python3 tests/mailcow_e2e.py <ip-of-mailcow>
# native mode, inside an existing (privileged, nesting=1) LXC on a Proxmox host
SSHPASS=<root password> python3 tests/run_matrix.py --host root@<proxmox> --mode nested --nested-ct <vmid> --nested-ip <ip>
# Proxmox single / multi mode
SSHPASS=<root password> python3 tests/run_matrix.py --host root@<proxmox> --mode pve --pve-mode single --lan-ip <ip>/24 --lan-gw <gateway>
python3 tests/run_matrix.py --help
```

Results land in `tests/matrix/results/`.
