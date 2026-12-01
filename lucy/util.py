import hashlib
import os
import shutil
import subprocess
import sys

_quiet = False


def log(msg):
    if not _quiet:
        print(f"==> {msg}", file=sys.stderr, flush=True)


def warn(msg):
    print(f"    warning: {msg}", file=sys.stderr, flush=True)


def die(msg, code=1):
    print(f"lucy: error: {msg}", file=sys.stderr, flush=True)
    sys.exit(code)


def sh(cmd, capture=False, check=True, cwd=None, env=None):
    try:
        if capture:
            r = subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, cwd=cwd, env=env)
        else:
            r = subprocess.run(cmd, cwd=cwd, env=env)
    except FileNotFoundError:
        die(f"command not found: {cmd[0]}")
    if r.returncode != 0:
        if check:
            err = (r.stderr or "").strip() if capture else ""
            die(f"command failed ({r.returncode}): {' '.join(cmd)}\n{err}")
        return None
    return r.stdout if capture else ""


def sh_ok(cmd, cwd=None):
    return subprocess.run(cmd, cwd=cwd, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode == 0


def file_sha(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def link_or_copy(src, dst):
    if os.path.lexists(dst):
        os.unlink(dst)
    try:
        os.link(src, dst)
    except OSError:
        shutil.copy2(src, dst)


def du(path):
    total = 0
    if os.path.isfile(path):
        return os.path.getsize(path)
    for root, _, files in os.walk(path):
        for f in files:
            try:
                total += os.lstat(os.path.join(root, f)).st_size
            except OSError:
                pass
    return total


DEPLOY_SH = """#!/bin/sh
# lucy bundle for compose project "{project}"
# Run on the target as root: a Proxmox VE host (one LXC per service) or any
# Linux machine / LXC container with LXC available (installed automatically).
#   ./deploy.sh [--lan-ip 192.168.1.50/24 --lan-gw 192.168.1.1] [--backend pct|lxc] ...
#   ./deploy.sh --help   for all options
cd "$(dirname "$0")" || exit 1
exec ./bin/lucy-rt deploy --bundle "$(pwd)" "$@"
"""

RUN_HEADER = """#!/bin/sh
# ---------------------------------------------------------------------------
# lucy installer for docker compose project "{project}" - no Docker needed.
#
# Run as root:   sh {name} [options]
#
#  * On any Linux host with systemd (or inside any LXC/VM):
#      every service becomes a native systemd service (its own root
#      filesystem, network namespace and IP); the host does NAT/ports.
#  * On a Proxmox VE host:
#      --mode single (default)  one LXC container for the whole project
#      --mode multi             one LXC container per service + router CT
#      --lan-ip 192.168.1.50/24 --lan-gw 192.168.1.1   (default: dhcp)
#  * --backend lxc             use plain LXC containers instead of systemd
#  * --extract-only [DIR]      only unpack the bundle
#  * --help                    all options
# ---------------------------------------------------------------------------
set -e
[ "$(id -u)" = 0 ] || {{ echo "lucy: run this as root" >&2; exit 1; }}
DEST="${{LUCY_EXTRACT_DIR:-/var/lib/lucy/.bundles/{project}-{tag}}}"
if [ "$1" = "--extract-only" ]; then DEST="${{2:-$DEST}}"; fi
SKIP=$(awk '/^__LUCY_PAYLOAD_BELOW__$/ {{ print NR + 1; exit 0; }}' "$0")
mkdir -p "$DEST"
echo "==> extracting bundle to $DEST"
tail -n +"$SKIP" "$0" | tar -x -C "$DEST"
if [ "$1" = "--extract-only" ]; then echo "==> run: $DEST/deploy.sh"; exit 0; fi
exec "$DEST/bin/lucy-rt" deploy --bundle "$DEST" "$@"
exit 0
__LUCY_PAYLOAD_BELOW__
"""


def write_entrypoints(out, project):
    p = os.path.join(out, "deploy.sh")
    with open(p, "w") as f:
        f.write(DEPLOY_SH.format(project=project))
    os.chmod(p, 0o755)


def make_run_file(bundle_dir, run_path, project):
    tag = file_sha(os.path.join(bundle_dir, "manifest.json"))[:10]
    with open(run_path, "wb") as f:
        f.write(RUN_HEADER.format(project=project, tag=tag, name=os.path.basename(run_path)).encode())
        f.flush()
        r = subprocess.run(["tar", "-C", bundle_dir, "-cf", "-", "."], stdout=f)
        if r.returncode != 0:
            die("tar failed while creating the .run file")
    os.chmod(run_path, 0o755)
