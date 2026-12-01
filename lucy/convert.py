"""Convert a docker compose project (or a single image) into a lucy bundle.

A bundle contains:
  manifest.json         normalized description of every service / network / volume
  images/<id>.tar.zst   flattened root filesystems (docker export) + /.lucy/init
  project/...           copies of bind-mounted host files from the project directory
  bin/lucy-rt           static runtime (deployer, init, Docker-API shim)
  deploy.sh             entry point on the target host
"""

import hashlib
import ipaddress
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import uuid

from . import util
from .util import log, warn, die, sh, sh_ok

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.dirname(HERE)
CACHE = os.path.join(os.path.expanduser("~"), ".cache", "lucy", "images")

SOCKET_PATHS = {"/var/run/docker.sock", "/run/docker.sock"}
HOST_PREFIXES = ("/lib/modules", "/etc/localtime", "/etc/timezone", "/usr/share/zoneinfo", "/proc", "/sys",
                 "/dev", "/run/udev", "/etc/machine-id", "/var/run/dbus", "/run/dbus", "/run/systemd",
                 "/var/lib/lxcfs", "/etc/os-release", "/etc/hostname", "/etc/hosts", "/etc/resolv.conf")


def sha(s, n=64):
    return hashlib.sha256(s.encode()).hexdigest()[:n]


def unescape(v):
    """docker compose config re-escapes '$' as '$$' in every string value."""
    if isinstance(v, str):
        return v.replace("$$", "$")
    if isinstance(v, list):
        return [unescape(x) for x in v]
    if isinstance(v, dict):
        return {k: unescape(x) for k, x in v.items()}
    return v


_dur_re = re.compile(r"(\d+(?:\.\d+)?)(ns|us|µs|ms|s|m|h)")


def parse_duration(v):
    """Go/compose duration ('1m30s', '45s', 30) -> seconds (float)."""
    if v is None or v == "":
        return 0.0
    if isinstance(v, (int, float)):
        return float(v)
    total = 0.0
    mult = {"ns": 1e-9, "us": 1e-6, "µs": 1e-6, "ms": 1e-3, "s": 1, "m": 60, "h": 3600}
    for num, unit in _dur_re.findall(str(v)):
        total += float(num) * mult[unit]
    return total


def parse_size(v):
    if v is None or v == "":
        return 0
    if isinstance(v, (int, float)):
        return int(v)
    s = str(v).strip().lower()
    m = re.match(r"^(\d+(?:\.\d+)?)\s*([kmgtp]?)i?b?$", s)
    if not m:
        return 0
    n = float(m.group(1))
    return int(n * {"": 1, "k": 1 << 10, "m": 1 << 20, "g": 1 << 30, "t": 1 << 40, "p": 1 << 50}[m.group(2)])


def as_list(v):
    if v is None:
        return []
    if isinstance(v, list):
        return v
    return [v]


# ---------------------------------------------------------------------------
# images
# ---------------------------------------------------------------------------

def inspect_image(ref):
    out = sh(["docker", "image", "inspect", ref], capture=True, check=False)
    if out is None:
        return None
    try:
        return json.loads(out)[0]
    except (ValueError, IndexError):
        return None


def ensure_image(ref, pull=False):
    info = None if pull else inspect_image(ref)
    if info is None:
        log(f"pulling {ref}")
        r = subprocess.run(["docker", "pull", "-q", ref], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
        if r.returncode != 0:
            mirror = docker_hub_mirror(ref)
            if mirror and ("toomanyrequests" in r.stdout or "rate limit" in r.stdout.lower()):
                warn(f"Docker Hub rate limit hit; pulling {ref} from {mirror}")
                if sh_ok(["docker", "pull", "-q", mirror]) and sh_ok(["docker", "tag", mirror, ref]):
                    r = None
            if r is not None:
                die(f"cannot pull image {ref}: {r.stdout.strip()}")
        info = inspect_image(ref)
        if info is None:
            die(f"image {ref} not found after pull")
    return info


def docker_hub_mirror(ref):
    """Google's public Docker Hub mirror, for images hosted on Docker Hub."""
    first = ref.split("/")[0]
    if "/" in ref and ("." in first or ":" in first or first == "localhost"):
        if first not in ("docker.io", "index.docker.io"):
            return None
        ref = ref.split("/", 1)[1]
    if "/" not in ref:
        ref = "library/" + ref
    return "mirror.gcr.io/" + ref


def export_image(ref, image_id, runtime_bin, dest):
    """docker export of the image's filesystem + /.lucy/init -> dest (tar.zst). Cached by image id."""
    os.makedirs(CACHE, exist_ok=True)
    rt_sum = util.file_sha(runtime_bin)[:12]
    cached = os.path.join(CACHE, f"{image_id.replace('sha256:', '')}-{rt_sum}.tar.zst")
    if not os.path.exists(cached):
        log(f"exporting root filesystem of {ref}")
        name = "lucy-export-" + uuid.uuid4().hex[:10]
        with tempfile.TemporaryDirectory(prefix="lucy-export-", dir=os.path.dirname(CACHE)) as tmp:
            tar = os.path.join(tmp, "rootfs.tar")
            sh(["docker", "create", "--name", name, "--entrypoint", "/.lucy-noop", ref], capture=True)
            try:
                sh(["docker", "export", "-o", tar, name])
            finally:
                sh(["docker", "container", "rm", "-f", name], capture=True, check=False)
            stage = os.path.join(tmp, "stage")
            os.makedirs(os.path.join(stage, ".lucy"))
            shutil.copy2(runtime_bin, os.path.join(stage, ".lucy", "init"))
            os.chmod(os.path.join(stage, ".lucy", "init"), 0o755)
            sh(["tar", "-rf", tar, "--numeric-owner", "--owner=0", "--group=0", "-C", stage, ".lucy"])
            sh(["zstd", "-q", "-T0", "-6", "-f", tar, "-o", cached + ".part"])
            os.replace(cached + ".part", cached)
    util.link_or_copy(cached, dest)


def build_router_image(pull=False):
    ref = "lucy-router:1"
    if pull or inspect_image(ref) is None:
        log("building router image (alpine + iptables)")
        sh(["docker", "build", "-q", "-t", ref, os.path.join(REPO, "router")], capture=True)
    return ref, inspect_image(ref)


# ---------------------------------------------------------------------------
# compose normalization
# ---------------------------------------------------------------------------

def compose_config(files, project_dir, project_name, env_files, profiles):
    cmd = ["docker", "compose"]
    for f in files:
        cmd += ["-f", f]
    if project_dir:
        cmd += ["--project-directory", project_dir]
    if project_name:
        cmd += ["-p", project_name]
    for e in env_files:
        cmd += ["--env-file", e]
    for p in profiles:
        cmd += ["--profile", p]
    base = list(cmd)
    out = sh(cmd + ["config", "--format", "json"], capture=True)
    return json.loads(out), base


def topo_order(services):
    deps = {}
    for name, s in services.items():
        d = set()
        dep = s.get("depends_on") or {}
        if isinstance(dep, list):
            d |= set(dep)
        else:
            d |= set(dep.keys())
        nm = s.get("network_mode") or ""
        if nm.startswith("service:"):
            d.add(nm.split(":", 1)[1])
        for vf in as_list(s.get("volumes_from")):
            src = vf.split(":")[0] if isinstance(vf, str) else vf.get("source", "")
            if src.startswith("service:"):
                src = src.split(":", 1)[1]
            d.add(src)
        for l in as_list(s.get("links")):
            d.add(l.split(":")[0])
        deps[name] = {x for x in d if x in services and x != name}
    order, done = [], set()
    remaining = sorted(services)
    while remaining:
        progressed = False
        for n in list(remaining):
            if deps[n] <= done:
                order.append(n)
                done.add(n)
                remaining.remove(n)
                progressed = True
        if not progressed:
            warn("dependency cycle between " + ", ".join(remaining) + "; using alphabetical order")
            order += remaining
            break
    return order


class Converter:
    def __init__(self, cfg, project_dir, config_files, out, runtime_bin, pull=False, host_paths=(), warnings=None):
        self.cfg = unescape(cfg)
        self.project = self.cfg.get("name") or os.path.basename(project_dir)
        self.project_dir = os.path.abspath(project_dir)
        self.config_files = config_files
        self.out = out
        self.runtime_bin = runtime_bin
        self.pull = pull
        self.host_paths = tuple(host_paths)
        self.warnings = warnings if warnings is not None else []
        self.images = {}
        self.copy_sources = set()
        self.external_sources = {}

    def warn(self, msg):
        warn(msg)
        self.warnings.append(msg)

    # -- networks ----------------------------------------------------------
    def networks(self, used):
        nets = []
        taken = set()
        for name in sorted(self.cfg.get("networks") or {}):
            if name not in used:
                continue
            n = self.cfg["networks"][name] or {}
            full = n.get("name") or f"{self.project}_{name}"
            drv = n.get("driver") or "bridge"
            if n.get("external"):
                self.warn(f"network {name} is external in compose; lucy creates it as a private bridge network")
            if drv not in ("bridge", "default", ""):
                self.warn(f"network {name} uses driver {drv}; converted to a bridge network")
            opts = n.get("driver_opts") or {}
            v4 = v6 = gw4 = gw6 = ""
            for c in ((n.get("ipam") or {}).get("config") or []):
                sub = c.get("subnet")
                if not sub:
                    continue
                net = ipaddress.ip_network(sub, strict=False)
                if net.version == 4 and not v4:
                    v4, gw4 = str(net), c.get("gateway") or ""
                elif net.version == 6 and not v6:
                    v6, gw6 = str(net), c.get("gateway") or ""
            if not v4:
                h = int(sha(self.project + "/" + name, 8), 16)
                for i in range(250):
                    cand = f"172.{24 + (h + i) % 8}.{(h // 8 + i) % 250}.0/24"
                    if cand not in taken:
                        v4 = cand
                        break
            taken.add(v4)
            if not gw4:
                gw4 = str(next(ipaddress.ip_network(v4).hosts()))
            ipv6 = bool(n.get("enable_ipv6"))
            if ipv6 and not v6:
                v6 = f"fd{sha(self.project + name, 2)}:{sha(self.project + name + 'a', 4)}:{sha(self.project + name + 'b', 4)}:{sha(name, 4)}::/64"
            if ipv6 and v6 and not gw6:
                gw6 = str(next(ipaddress.ip_network(v6, strict=False).hosts()))
            bridge = opts.get("com.docker.network.bridge.name") or ("lc-" + sha(self.project + "/" + name, 8))
            if len(bridge) > 15:
                bridge = "lc-" + sha(self.project + "/" + name, 8)
            mtu = int(opts.get("com.docker.network.driver.mtu") or 0)
            nets.append(dict(name=name, full_name=full, subnet=v4, gateway=gw4, subnet6=v6 if ipv6 else "",
                             gateway6=gw6 if ipv6 else "", ipv6=ipv6, internal=bool(n.get("internal")), bridge=bridge,
                             mtu=mtu, labels=n.get("labels") or {}, id=sha(full)))
        return nets

    # -- mounts ------------------------------------------------------------
    def classify_bind(self, src, target):
        real = os.path.realpath(src) if os.path.exists(src) else src
        if src in SOCKET_PATHS or real in SOCKET_PATHS:
            return dict(type="docker-socket", source="", target=target)
        if any(src == p or src.startswith(p + "/") for p in self.host_paths):
            return dict(type="host", source=src, target=target)
        under = src == self.project_dir or src.startswith(self.project_dir + "/")
        if under:
            rel = os.path.relpath(src, self.project_dir)
            self.copy_sources.add(src)
            return dict(type="bind", source=os.path.normpath(os.path.join("project", rel)), target=target)
        if src == "/" or any(src == p or src.startswith(p + "/") for p in HOST_PREFIXES):
            return dict(type="host", source=src, target=target)
        size = util.du(src) if os.path.exists(src) else 0
        if size > (2 << 30):
            self.warn(f"bind source {src} is {size >> 20} MiB; not copied into the bundle - it must exist at the same path on the target host")
            return dict(type="host", source=src, target=target)
        rel = src.lstrip("/")
        self.external_sources[src] = rel
        self.warn(f"bind source {src} is outside the project directory; a copy is shipped in the bundle")
        return dict(type="bind", source=os.path.join("external", rel), target=target)

    def mounts(self, name, s, all_services, vol_names):
        out = []
        for v in as_list(s.get("volumes")):
            if isinstance(v, str):
                parts = v.split(":")
                v = {"type": "volume" if not parts[0].startswith(("/", ".")) else "bind",
                     "source": parts[0] if len(parts) > 1 else "", "target": parts[1] if len(parts) > 1 else parts[0],
                     "read_only": len(parts) > 2 and "ro" in parts[2].split(",")}
            t = v.get("type", "volume")
            target = v.get("target", "")
            ro = bool(v.get("read_only"))
            if t == "bind":
                src = v.get("source", "")
                m = self.classify_bind(src, target)
                m["read_only"] = ro
                m["is_file"] = os.path.isfile(src)
                if not os.path.exists(src) and m["type"] == "bind":
                    if (v.get("bind") or {}).get("create_host_path", True) is False:
                        self.warn(f"{name}: bind source {src} does not exist")
                out.append(m)
            elif t == "volume":
                src = v.get("source") or ""
                if not src:
                    src = f"anon-{name}-{sha(target, 10)}"
                    vol_names.setdefault(src, {"name": src, "full_name": src, "external": False, "labels": {}})
                nocopy = bool((v.get("volume") or {}).get("nocopy"))
                out.append(dict(type="volume", source=src, target=target, read_only=ro, no_copy=nocopy))
            elif t == "tmpfs":
                tf = v.get("tmpfs") or {}
                mode = tf.get("mode")
                out.append(dict(type="tmpfs", target=target, size=parse_size(tf.get("size")),
                                mode=(oct(mode)[2:] if isinstance(mode, int) else (mode or ""))))
            elif t == "npipe":
                self.warn(f"{name}: npipe mount {target} ignored")
            elif t == "image":
                self.warn(f"{name}: image mount {target} is not supported, ignored")
        for tf in as_list(s.get("tmpfs")):
            path, _, opts = tf.partition(":")
            size, mode = 0, ""
            for o in opts.split(","):
                if o.startswith("size="):
                    size = parse_size(o[5:])
                elif o.startswith("mode="):
                    mode = o[5:]
            out.append(dict(type="tmpfs", target=path, size=size, mode=mode))
        for vf in as_list(s.get("volumes_from")):
            src = vf.split(":")[0] if isinstance(vf, str) else vf.get("source", "")
            ro = isinstance(vf, str) and vf.endswith(":ro")
            if src.startswith("service:"):
                src = src.split(":", 1)[1]
            if src.startswith("container:"):
                self.warn(f"{name}: volumes_from {src} (a container outside the project) is not supported")
                continue
            other = all_services.get(src)
            if other is None:
                continue
            for m in self.mounts(src, other, all_services, vol_names):
                if m["type"] in ("volume", "bind", "host"):
                    m = dict(m)
                    m["read_only"] = m.get("read_only") or ro
                    out.append(m)
        # compose secrets / configs -> read-only file binds
        for kind in ("secrets", "configs"):
            for ref in as_list(s.get(kind)):
                if isinstance(ref, str):
                    ref = {"source": ref}
                src = ref.get("source")
                top = (self.cfg.get(kind) or {}).get(src) or {}
                target = ref.get("target") or src
                if not target.startswith("/"):
                    target = (f"/run/secrets/{target}" if kind == "secrets" else f"/{target}")
                m = self.materialize(kind, src, top, ref.get("mode"))
                if m is None:
                    self.warn(f"{name}: {kind[:-1]} {src} has no file/content/environment source; skipped")
                    continue
                m.update(target=target, read_only=True, is_file=True)
                out.append(m)
        # de-duplicate targets (later wins, like docker)
        seen = {}
        for m in out:
            seen[os.path.normpath(m["target"])] = m
        return list(seen.values())

    def materialize(self, kind, name, top, mode):
        if top.get("file"):
            path = top["file"]
            if not os.path.isabs(path):
                path = os.path.join(self.project_dir, path)
            return self.classify_bind(path, "")
        data = None
        if "content" in top:
            data = top["content"]
        elif top.get("environment"):
            data = os.environ.get(top["environment"], "")
        if data is None:
            return None
        rel = os.path.join("project", f".lucy-{kind}", name)
        dst = os.path.join(self.out, rel)
        os.makedirs(os.path.dirname(dst), exist_ok=True)
        with open(dst, "w") as f:
            f.write(data)
        os.chmod(dst, mode if isinstance(mode, int) else 0o444)
        return dict(type="bind", source=rel)

    # -- services ----------------------------------------------------------
    def service(self, name, s, img_key, info, nets_by_name, assign, all_services, vol_names, replica=1, replicas=1):
        cfg = info.get("Config") or {}
        svc_ep = s.get("entrypoint")
        svc_cmd = s.get("command")
        if isinstance(svc_ep, str):
            svc_ep = ["/bin/sh", "-c", svc_ep]
        if isinstance(svc_cmd, str):
            svc_cmd = ["/bin/sh", "-c", svc_cmd]
        entrypoint = svc_ep if svc_ep is not None else (cfg.get("Entrypoint") or [])
        if svc_cmd is not None:
            cmd = svc_cmd
        elif svc_ep is not None:
            cmd = []
        else:
            cmd = cfg.get("Cmd") or []
        argv = list(entrypoint or []) + list(cmd or [])

        env = list(cfg.get("Env") or [])
        senv = s.get("environment") or {}
        if isinstance(senv, list):
            senv = dict(e.split("=", 1) if "=" in e else (e, None) for e in senv)
        idx = {e.split("=", 1)[0]: i for i, e in enumerate(env)}
        for k, v in senv.items():
            if v is None:
                continue
            kv = f"{k}={v}"
            if k in idx:
                env[idx[k]] = kv
            else:
                idx[k] = len(env)
                env.append(kv)

        cname = s.get("container_name") or f"{self.project}-{name}-{replica}"
        sname = name if replica == 1 else f"{name}-{replica}"
        cid = sha(f"{self.project}/{cname}")

        # networks
        netattach = []
        nm = s.get("network_mode") or ""
        if nm in ("bridge", "default"):
            nm = ""
        if not nm:
            snets = s.get("networks") or {}
            if isinstance(snets, list):
                snets = {n: None for n in snets}
            items = sorted(snets.items(), key=lambda kv: (-int((kv[1] or {}).get("priority") or 0), kv[0]))
            for i, (nname, nc) in enumerate(items):
                nc = nc or {}
                aliases = list(nc.get("aliases") or [])
                if replicas > 1 and name not in aliases:
                    aliases.append(name)
                ip4, ip6 = assign(sname, nname, nc.get("ipv4_address"), nc.get("ipv6_address"))
                mac = nc.get("mac_address") or s.get("mac_address") if i == 0 else nc.get("mac_address")
                if not mac:
                    h = sha(f"{self.project}/{sname}/{nname}", 10)
                    mac = "02:" + ":".join(h[j:j + 2] for j in range(0, 10, 2))
                netattach.append(dict(network=nname, ipv4=ip4, ipv6=ip6, mac=mac.lower(), aliases=aliases, iface=f"eth{i}"))

        ports = []
        if replica == 1:
            for p in as_list(s.get("ports")):
                if isinstance(p, str):
                    die(f"{name}: unexpected short port syntax in normalized config: {p}")
                target = int(p.get("target"))
                pub = str(p.get("published") or "")
                proto = p.get("protocol") or "tcp"
                hip = p.get("host_ip") or ""
                if not pub:
                    self.warn(f"{name}: port {target} has no published host port (docker would pick a random one); not published")
                    continue
                if "-" in pub:
                    a, b = (int(x) for x in pub.split("-", 1))
                    for k, hp in enumerate(range(a, b + 1)):
                        ports.append(dict(host_ip=hip, published=hp, target=target + k, protocol=proto))
                else:
                    ports.append(dict(host_ip=hip, published=int(pub), target=target, protocol=proto))

        # healthcheck
        hc = None
        ihc = cfg.get("Healthcheck") or {}
        shc = s.get("healthcheck") or {}
        if not shc.get("disable"):
            test = shc.get("test") or ihc.get("Test")
            if isinstance(test, str):
                test = ["CMD-SHELL", test]
            if test and test[0].upper() != "NONE":
                hc = dict(test=test,
                          interval=parse_duration(shc.get("interval")) or (ihc.get("Interval") or 0) / 1e9,
                          timeout=parse_duration(shc.get("timeout")) or (ihc.get("Timeout") or 0) / 1e9,
                          start_period=parse_duration(shc.get("start_period")) or (ihc.get("StartPeriod") or 0) / 1e9,
                          start_interval=parse_duration(shc.get("start_interval")) or (ihc.get("StartInterval") or 0) / 1e9,
                          retries=int(shc.get("retries") or ihc.get("Retries") or 0))

        deps = {}
        dep = s.get("depends_on") or {}
        if isinstance(dep, list):
            dep = {d: {"condition": "service_started"} for d in dep}
        for d, c in dep.items():
            deps[d] = dict(condition=(c or {}).get("condition", "service_started"), required=(c or {}).get("required", True))

        ul = {}
        for k, v in (s.get("ulimits") or {}).items():
            if isinstance(v, dict):
                ul[k] = [int(v.get("soft", -1)), int(v.get("hard", -1))]
            else:
                ul[k] = [int(v), int(v)]

        sysctls = s.get("sysctls") or {}
        if isinstance(sysctls, list):
            sysctls = dict(x.split("=", 1) for x in sysctls)
        sysctls = {k: str(v) for k, v in sysctls.items()}

        devices = []
        for dv in as_list(s.get("devices")):
            if isinstance(dv, str):
                parts = dv.split(":")
                devices.append(dict(host=parts[0], container=parts[1] if len(parts) > 1 else parts[0],
                                    perms=parts[2] if len(parts) > 2 else "rwm"))
            else:
                devices.append(dict(host=dv.get("source"), container=dv.get("target") or dv.get("source"),
                                    perms=dv.get("permissions") or "rwm"))

        limits = ((s.get("deploy") or {}).get("resources") or {}).get("limits") or {}
        mem = parse_size(s.get("mem_limit")) or parse_size(limits.get("memory"))
        cpus = float(s.get("cpus") or limits.get("cpus") or 0)
        pids = int(s.get("pids_limit") or limits.get("pids") or 0)

        labels = dict(cfg.get("Labels") or {})
        labels.update(s.get("labels") or {})
        labels.update({
            "com.docker.compose.project": self.project,
            "com.docker.compose.service": name,
            "com.docker.compose.container-number": str(replica),
            "com.docker.compose.oneoff": "False",
            "com.docker.compose.project.working_dir": self.project_dir,
            "com.docker.compose.project.config_files": ",".join(self.config_files),
            "com.docker.compose.image": info.get("Id", ""),
            "com.docker.compose.version": "2.29.0",
            "com.docker.compose.config-hash": sha(json.dumps(s, sort_keys=True)),
            "com.docker.compose.depends_on": ",".join(f"{d}:{c['condition']}:false" for d, c in sorted(deps.items())),
        })

        restart = s.get("restart") or (s.get("deploy") or {}).get("restart_policy", {}).get("condition") or "no"
        if restart == "any":
            restart = "always"
        if restart == "on-failure" and (s.get("deploy") or {}).get("restart_policy", {}).get("max_attempts"):
            restart = f"on-failure:{s['deploy']['restart_policy']['max_attempts']}"

        if s.get("read_only"):
            self.warn(f"{name}: read_only root filesystem is not enforced in LXC")
        if s.get("pid") == "host" or s.get("ipc") == "host":
            self.warn(f"{name}: pid/ipc 'host' is not supported (container keeps its own namespaces)")
        if s.get("userns_mode"):
            self.warn(f"{name}: userns_mode ignored")
        exposed = list((cfg.get("ExposedPorts") or {}).keys()) + [str(x) for x in as_list(s.get("expose"))]

        return dict(
            name=sname, container_name=cname, id=cid, image=img_key, image_ref=s.get("image") or "",
            hostname=s.get("hostname") or "", domainname=s.get("domainname") or "",
            entrypoint=entrypoint or None, cmd=cmd or None, argv=argv, env=env,
            user=s.get("user") or cfg.get("User") or "", working_dir=s.get("working_dir") or cfg.get("WorkingDir") or "/",
            group_add=[str(g) for g in as_list(s.get("group_add"))],
            mounts=self.mounts(name, s, all_services, vol_names),
            network_mode=nm, networks=netattach, ports=ports,
            dns=as_list(s.get("dns")), dns_search=as_list(s.get("dns_search")), dns_opt=as_list(s.get("dns_opt")),
            extra_hosts=[f"{k}:{v}" for k, v in (s.get("extra_hosts") or {}).items()] if isinstance(s.get("extra_hosts"), dict) else as_list(s.get("extra_hosts")),
            cap_add=as_list(s.get("cap_add")), cap_drop=as_list(s.get("cap_drop")), privileged=bool(s.get("privileged")),
            security_opt=as_list(s.get("security_opt")), sysctls=sysctls, ulimits=ul,
            shm_size=parse_size(s.get("shm_size")), mem_limit=mem, cpus=cpus, pids_limit=pids,
            restart=restart, stop_signal=s.get("stop_signal") or cfg.get("StopSignal") or "SIGTERM",
            stop_grace_period=parse_duration(s.get("stop_grace_period")) or 10.0,
            healthcheck=hc, depends_on=deps, labels=labels, tty=bool(s.get("tty")), stdin_open=bool(s.get("stdin_open")),
            read_only=bool(s.get("read_only")), devices=devices, expose=exposed,
        )

    # -- main ----------------------------------------------------------------
    def run(self, build_cmd_base=None):
        services = self.cfg.get("services") or {}
        if not services:
            die("compose project has no services")
        os.makedirs(os.path.join(self.out, "images"), exist_ok=True)
        os.makedirs(os.path.join(self.out, "bin"), exist_ok=True)

        if any(s.get("build") for s in services.values()) and build_cmd_base:
            log("building images (docker compose build)")
            sh(build_cmd_base + ["build"])

        # images
        img_for = {}
        for name in sorted(services):
            s = services[name]
            ref = s.get("image") or f"{self.project}-{name}"
            s["image"] = ref
            info = ensure_image(ref, self.pull and not s.get("build"))
            arch = info.get("Architecture", "amd64")
            if arch not in ("amd64", "x86_64"):
                self.warn(f"{name}: image {ref} is {arch}; LXC runs it natively only on a matching host")
            key = info["Id"].replace("sha256:", "")[:12]
            img_for[name] = (key, info)
            if key not in self.images:
                dest = os.path.join(self.out, "images", key + ".tar.zst")
                export_image(ref, info["Id"], self.runtime_bin, dest)
                cfg = info.get("Config") or {}
                self.images[key] = dict(file=f"images/{key}.tar.zst", ref=ref, id=info["Id"], size=int(info.get("Size") or 0),
                                        created=info.get("Created", ""), labels=cfg.get("Labels") or {}, arch=arch)
        rref, rinfo = build_router_image()
        rkey = "_router"
        export_image(rref, rinfo["Id"], self.runtime_bin, os.path.join(self.out, "images", "_router.tar.zst"))
        self.images[rkey] = dict(file="images/_router.tar.zst", ref=rref, id=rinfo["Id"], size=int(rinfo.get("Size") or 0),
                                 created="", labels={}, arch="amd64")

        # networks + addresses
        used = set()
        for s in services.values():
            if not s.get("network_mode") or s.get("network_mode") in ("bridge", "default"):
                sn = s.get("networks") or {}
                used |= set(sn if isinstance(sn, (list, dict)) else [])
        nets = self.networks(used)
        nets_by_name = {n["name"]: n for n in nets}
        reserved = {n["name"]: set() for n in nets}
        reserved6 = {n["name"]: set() for n in nets}
        for s in services.values():
            for nname, nc in ((s.get("networks") or {}).items() if isinstance(s.get("networks"), dict) else []):
                if nc and nc.get("ipv4_address") and nname in reserved:
                    reserved[nname].add(nc["ipv4_address"])
                if nc and nc.get("ipv6_address") and nname in reserved6:
                    reserved6[nname].add(nc["ipv6_address"])
        cursor, cursor6 = {}, {}

        def assign(sname, nname, want4, want6):
            n = nets_by_name.get(nname)
            if n is None:
                die(f"service {sname} uses unknown network {nname}")
            ip4 = want4
            if not ip4:
                net = ipaddress.ip_network(n["subnet"])
                it = cursor.setdefault(nname, net.hosts())
                for h in it:
                    hs = str(h)
                    if hs != n["gateway"] and hs not in reserved[nname]:
                        ip4 = hs
                        reserved[nname].add(hs)
                        break
                if not ip4:
                    die(f"network {nname} ({n['subnet']}) has no free addresses")
            ip6 = ""
            if n["ipv6"] and n["subnet6"]:
                ip6 = want6 or ""
                if not ip6:
                    net6 = ipaddress.ip_network(n["subnet6"], strict=False)
                    it = cursor6.setdefault(nname, net6.hosts())
                    for h in it:
                        hs = str(h)
                        if hs != n["gateway6"] and hs not in reserved6[nname]:
                            ip6 = hs
                            reserved6[nname].add(hs)
                            break
            return ip4, ip6

        vol_names = {}
        for vname, v in sorted((self.cfg.get("volumes") or {}).items()):
            v = v or {}
            if v.get("external"):
                self.warn(f"volume {vname} is external; lucy creates an empty local volume for it")
            if v.get("driver") not in (None, "", "local"):
                self.warn(f"volume {vname} uses driver {v.get('driver')}; converted to a local directory")
            vol_names[vname] = dict(name=vname, full_name=v.get("name") or f"{self.project}_{vname}",
                                    external=bool(v.get("external")), labels=v.get("labels") or {})

        order = topo_order(services)
        out_services = []
        final_order = []
        for name in order:
            s = services[name]
            key, info = img_for[name]
            replicas = int((s.get("deploy") or {}).get("replicas") or s.get("scale") or 1)
            if replicas < 1:
                self.warn(f"{name}: replicas=0, service skipped")
                continue
            for r in range(1, replicas + 1):
                svc = self.service(name, s, key, info, nets_by_name, assign, services, vol_names, r, replicas)
                out_services.append(svc)
                final_order.append(svc["name"])
            if replicas > 1:
                self.warn(f"{name}: {replicas} replicas -> {replicas} containers (ports published by the first only)")

        # bind data
        self.copy_project_data()

        manifest = dict(version=1, project=self.project, project_dir=self.project_dir, config_files=self.config_files,
                        networks=nets, volumes=list(vol_names.values()), images=self.images, services=out_services,
                        order=final_order, router_image=rkey, warnings=self.warnings)
        with open(os.path.join(self.out, "manifest.json"), "w") as f:
            json.dump(manifest, f, indent=2)
        shutil.copy2(self.runtime_bin, os.path.join(self.out, "bin", "lucy-rt"))
        os.chmod(os.path.join(self.out, "bin", "lucy-rt"), 0o755)
        util.write_entrypoints(self.out, self.project)
        return manifest

    def copy_project_data(self):
        srcs = sorted(self.copy_sources)
        keep = []
        for s in srcs:
            if not any(s == k or s.startswith(k.rstrip("/") + "/") for k in keep):
                keep.append(s)
        for s in keep:
            rel = os.path.relpath(s, self.project_dir)
            dst = os.path.normpath(os.path.join(self.out, "project", rel))
            if not os.path.exists(s):
                continue
            os.makedirs(os.path.dirname(dst), exist_ok=True)
            if os.path.lexists(dst):
                continue
            if not sh_ok(["cp", "-a", s, dst]):
                die(f"cannot copy {s} (permission denied? try running lucy with sudo)")
        for src, rel in sorted(self.external_sources.items()):
            dst = os.path.join(self.out, "external", rel)
            if os.path.exists(src) and not os.path.lexists(dst):
                os.makedirs(os.path.dirname(dst), exist_ok=True)
                if not sh_ok(["cp", "-a", src, dst]):
                    die(f"cannot copy {src}")
