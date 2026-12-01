#!/usr/bin/env python3
"""Lucy test matrix runner.

For each test (a compose project in tests/matrix/<name>/ or a `docker run`
line from tests/matrix/images.json):
  convert with lucy -> copy bundle to the target -> deploy -> run checks ->
  collect diagnostics on failure -> destroy --purge.

Targets:
  --mode pve     deploy on the Proxmox host (one LXC per service, router CT)
  --mode nested  deploy inside an existing LXC container (plain LXC backend)

usage: run_matrix.py [--mode pve|nested] [names...]
Environment: SSHPASS (root password for the Proxmox host).
"""
import argparse
import base64
import json
import os
import random
import re
import shlex
import socket
import ssl
import struct
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

REPO = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
MATRIX = os.path.join(REPO, "tests", "matrix")
LUCY = os.path.join(REPO, "bin", "lucy")

ap = argparse.ArgumentParser()
ap.add_argument("names", nargs="*")
ap.add_argument("--mode", default="pve", choices=["pve", "nested"])
ap.add_argument("--host", required=True, help="ssh target, e.g. root@proxmox.example")
ap.add_argument("--lan-ip", help="pve mode: address for the project, e.g. 192.168.1.50/24")
ap.add_argument("--lan-gw", help="pve mode: gateway for --lan-ip")
ap.add_argument("--nested-ct", help="nested mode: VMID of the LXC to deploy into")
ap.add_argument("--nested-ip", help="nested mode: IP of that LXC")
ap.add_argument("--work", default=os.environ.get("LUCY_MATRIX_WORK", os.path.expanduser("~/.cache/lucy/matrix")))
ap.add_argument("--keep", action="store_true", help="do not destroy after testing")
ap.add_argument("--skip-done", action="store_true", help="skip tests that already have a result for this mode")
ap.add_argument("--pve-mode", default="single", choices=["single", "multi"], help="Proxmox deploy mode")
ap.add_argument("--results", default=os.path.join(MATRIX, "results"))
args = ap.parse_args()
if args.mode == "pve" and not (args.lan_ip and args.lan_gw):
    ap.error("--mode pve needs --lan-ip and --lan-gw")
if args.mode == "nested" and not (args.nested_ct and args.nested_ip):
    ap.error("--mode nested needs --nested-ct and --nested-ip")

TARGET_IP = args.lan_ip.split("/")[0] if args.mode == "pve" else args.nested_ip
SSH = ["sshpass", "-e", "ssh", "-o", "StrictHostKeyChecking=no", "-o", "LogLevel=ERROR", args.host]
ctx = ssl.create_default_context()
ctx.check_hostname = False
ctx.verify_mode = ssl.CERT_NONE


def remote(cmd, timeout=1800, stdin=None, check=False):
    """Run a shell command on the deployment host (or inside the nested CT)."""
    if args.mode == "nested":
        cmd = f"pct exec {args.nested_ct} -- bash -c {shlex.quote(cmd)}"
    r = subprocess.run(SSH + [cmd], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
                       timeout=timeout, stdin=stdin)
    if check and r.returncode != 0:
        raise RuntimeError(f"remote failed ({r.returncode}): {cmd}\n{r.stdout[-3000:]}")
    return r.returncode, r.stdout


def lucy_rt(project, sub, timeout=600):
    verb, _, rest = sub.partition(" ")
    return remote(f"/var/lib/lucy/{shlex.quote(project)}/bin/lucy-rt {verb} {shlex.quote(project)} {rest}", timeout=timeout)


# ---------------------------------------------------------------------------
# checks
# ---------------------------------------------------------------------------

def sub_ip(s):
    return s.replace("{ip}", TARGET_IP) if isinstance(s, str) else s


def http_check(c):
    url = sub_ip(c["http"])
    data = None
    headers = dict(c.get("headers") or {})
    if "json" in c:
        data = json.dumps(c["json"]).encode()
        headers["Content-Type"] = "application/json"
    elif "form" in c:
        data = urllib.parse.urlencode(c["form"]).encode()
        headers["Content-Type"] = "application/x-www-form-urlencoded"
    if c.get("auth"):
        headers["Authorization"] = "Basic " + base64.b64encode(c["auth"].encode()).decode()
    req = urllib.request.Request(url, data=data, headers=headers, method=c.get("method") or ("POST" if data else "GET"))
    try:
        with urllib.request.urlopen(req, timeout=20, context=ctx) as r:
            code, body = r.status, r.read(400000).decode("utf-8", "replace")
    except urllib.error.HTTPError as e:
        code, body = e.code, e.read(400000).decode("utf-8", "replace")
    statuses = c.get("status") or ([200, 201, 202, 204, 301, 302, 303, 307, 308] if c.get("expect") else [200])
    if code not in statuses:
        return False, f"HTTP {code}: {body[:200]!r}"
    if c.get("expect") and not re.search(c["expect"], body, re.S):
        return False, f"HTTP {code}, body does not match {c['expect']!r}: {body[:300]!r}"
    return True, f"HTTP {code}"


def tcp_check(c):
    with socket.create_connection((TARGET_IP, int(c["tcp"])), timeout=10) as s:
        if c.get("expect"):
            s.settimeout(10)
            banner = s.recv(512).decode("utf-8", "replace")
            if not re.search(c["expect"], banner):
                return False, f"banner {banner!r}"
            return True, banner.strip()[:60]
    return True, "connected"


def dns_query(name, port, proto):
    qid = random.randint(0, 65535)
    q = struct.pack(">HHHHHH", qid, 0x0100, 1, 0, 0, 0)
    for part in name.strip(".").split("."):
        q += bytes([len(part)]) + part.encode()
    q += b"\x00" + struct.pack(">HH", 1, 1)
    if proto == "tcp":
        with socket.create_connection((TARGET_IP, port), timeout=10) as s:
            s.sendall(struct.pack(">H", len(q)) + q)
            ln = struct.unpack(">H", s.recv(2))[0]
            resp = b""
            while len(resp) < ln:
                resp += s.recv(ln - len(resp))
    else:
        s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        s.settimeout(5)
        s.sendto(q, (TARGET_IP, port))
        resp, _ = s.recvfrom(4096)
        s.close()
    rid, flags, qd, an = struct.unpack(">HHHH", resp[:8])
    rcode = flags & 0xF
    # skip question
    i = 12
    while resp[i] != 0:
        i += resp[i] + 1
    i += 5
    ips = []
    for _ in range(an):
        if resp[i] & 0xC0 == 0xC0:
            i += 2
        else:
            while resp[i] != 0:
                i += resp[i] + 1
            i += 1
        typ, cls, ttl, rdlen = struct.unpack(">HHIH", resp[i:i + 10])
        i += 10
        if typ == 1 and rdlen == 4:
            ips.append(socket.inet_ntoa(resp[i:i + 4]))
        i += rdlen
    return rcode, ips


def dns_check(c):
    rcode, ips = dns_query(c["dns"], int(c.get("port", 53)), c.get("proto", "udp"))
    if rcode != 0 or not ips:
        return False, f"rcode={rcode} answers={ips}"
    if c.get("expect") and c["expect"] not in ips:
        return False, f"answers={ips}"
    return True, ",".join(ips)


def exec_check(c, project):
    svc, *cmd = c["exec"]
    cmd = [sub_ip(x) for x in cmd]
    rc, out = lucy_rt(project, f"exec {shlex.quote(svc)} -- " + " ".join(shlex.quote(x) for x in cmd), timeout=180)
    if c.get("expect"):
        ok = re.search(c["expect"], out, re.S) is not None
    else:
        ok = rc == 0
    return ok, f"rc={rc} out={out.strip()[:300]!r}"


def status_rows(project):
    rc, out = lucy_rt(project, "status")
    rows = {}
    for line in out.splitlines():
        f = line.split()
        if len(f) >= 3 and not line.startswith(("SERVICE", "project", "Published")):
            rows[f[0]] = f
    return rows, out


def state_check(c, project):
    svc, want = c["state"]
    rows, out = status_rows(project)
    row = rows.get(svc)
    if not row:
        return False, f"service {svc} not in status"
    ok = row[2] == want
    if ok and c.get("health"):
        ok = c["health"] in row
    return ok, " ".join(row[:5])


def health_check(c, project):
    rows, out = status_rows(project)
    row = rows.get(c["service"])
    if not row:
        return False, "missing"
    return c["health"] in row, " ".join(row[:5])


def logs_check(c, project):
    svc, pat = c["logs"]
    rc, out = lucy_rt(project, f"logs {shlex.quote(svc)}")
    return re.search(pat, out) is not None, out.strip()[-200:]


def portainer_docker_check(c, project):
    """Portainer talks to the lucy Docker-API emulation: create the local
    endpoint and list containers / info through it."""
    base = f"http://{TARGET_IP}:9000"
    def call(path, data=None, token=None, form=None):
        headers = {}
        body = None
        if data is not None:
            body = json.dumps(data).encode()
            headers["Content-Type"] = "application/json"
        if form is not None:
            body = urllib.parse.urlencode(form).encode()
            headers["Content-Type"] = "application/x-www-form-urlencoded"
        if token:
            headers["Authorization"] = "Bearer " + token
        req = urllib.request.Request(base + path, data=body, headers=headers)
        try:
            with urllib.request.urlopen(req, timeout=30) as r:
                return r.status, r.read().decode()
        except urllib.error.HTTPError as e:
            return e.code, e.read().decode()
    # newer Portainer requires the setup token it prints at startup
    rc, logs = lucy_rt(project, "logs portainer")
    m = re.search(r"setup_token=([0-9a-f]+)", logs)
    req = urllib.request.Request(base + "/api/users/admin/init",
                                 data=json.dumps({"Username": "admin", "Password": "Lucy-Portainer-Pass-1"}).encode(),
                                 headers={"Content-Type": "application/json", **({"X-Setup-Token": m.group(1)} if m else {})})
    try:
        urllib.request.urlopen(req, timeout=30).read()
    except urllib.error.HTTPError as e:
        if e.code not in (409,):
            body = e.read().decode()
            if "already" not in body:
                return False, f"admin init {e.code} {body[:200]}"
    st, b = call("/api/auth", {"Username": "admin", "Password": "Lucy-Portainer-Pass-1"})
    if st != 200:
        return False, f"auth {st} {b[:200]}"
    tok = json.loads(b)["jwt"]
    st, b = call("/api/endpoints", token=tok)
    eps = json.loads(b) if st == 200 else []
    if not eps:
        st, b = call("/api/endpoints", token=tok, form={"Name": "local", "EndpointCreationType": "1"})
        if st not in (200, 201):
            return False, f"create endpoint {st} {b[:200]}"
        eps = [json.loads(b)]
    eid = eps[0]["Id"]
    st, b = call(f"/api/endpoints/{eid}/docker/containers/json?all=1", token=tok)
    if st != 200 or "portainer" not in b:
        return False, f"containers {st} {b[:200]}"
    st2, info = call(f"/api/endpoints/{eid}/docker/info", token=tok)
    return st2 == 200, f"containers via portainer: {len(json.loads(b))}, info {st2}"


def run_check(c, project):
    if "http" in c:
        return http_check(c)
    if "tcp" in c:
        return tcp_check(c)
    if "dns" in c:
        return dns_check(c)
    if "exec" in c:
        return exec_check(c, project)
    if "state" in c:
        return state_check(c, project)
    if "health" in c:
        return health_check(c, project)
    if "logs" in c:
        return logs_check(c, project)
    if "portainer_docker" in c:
        return portainer_docker_check(c, project)
    return False, f"unknown check {c}"


def poll(c, project):
    deadline = time.time() + float(c.get("timeout", 90))
    last = ""
    while True:
        try:
            ok, detail = run_check(c, project)
        except Exception as e:  # noqa
            ok, detail = False, repr(e)[:300]
        if ok:
            return True, detail
        last = detail
        if time.time() > deadline:
            return False, last
        time.sleep(4)


# ---------------------------------------------------------------------------
# main loop
# ---------------------------------------------------------------------------

def load_tests():
    tests = []
    for name in sorted(os.listdir(MATRIX)):
        d = os.path.join(MATRIX, name)
        if os.path.isfile(os.path.join(d, "compose.yml")):
            spec = json.load(open(os.path.join(d, "test.json")))
            tests.append(dict(name=name, kind="compose", path=d, project=name, **spec))
    imgs = os.path.join(MATRIX, "images.json")
    if os.path.exists(imgs):
        for t in json.load(open(imgs)):
            tests.append(dict(kind="image", project=t["name"], **t))
    return tests


def convert(t, out):
    if t["kind"] == "compose":
        cmd = [LUCY, "convert", t["path"], "-o", out, "--force"]
    else:
        cmd = [LUCY, "run", "-p", t["project"], "-o", out, "--force", "--"] + shlex.split(t["run"])
    r = subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    return r.returncode == 0, r.stdout


def ship(out, t):
    dest = f"/root/lucy-matrix/{t['project']}"
    remote(f"rm -rf {dest} && mkdir -p {dest}", check=True)
    tar = subprocess.Popen(["tar", "-C", out, "-cf", "-", "."], stdout=subprocess.PIPE)
    rc, o = remote(f"tar -x -C {dest}", stdin=tar.stdout)
    tar.wait()
    if rc != 0:
        raise RuntimeError("ship failed: " + o[-500:])
    return dest


def main():
    os.makedirs(args.work, exist_ok=True)
    os.makedirs(args.results, exist_ok=True)
    tests = load_tests()
    if args.names:
        tests = [t for t in tests if t["name"] in args.names]
    summary = []
    mode_label = f"pve-{args.pve_mode}" if args.mode == "pve" else "native"
    if args.skip_done:
        tests = [t for t in tests if not os.path.exists(os.path.join(args.results, f"{t['name']}.{mode_label}.json"))]
    for t in tests:
        name, project = t["name"], t["project"]
        print(f"\n######## {name} ({t['kind']}) [{args.mode}]", flush=True)
        mode_label = f"pve-{args.pve_mode}" if args.mode == "pve" else "native"
        res = dict(name=name, kind=t["kind"], mode=mode_label, checks=[], ok=False)
        t0 = time.time()
        log = []
        try:
            out = os.path.join(args.work, name + ".lucy")
            ok, o = convert(t, out)
            log.append("== convert\n" + o)
            if not ok:
                raise RuntimeError("convert failed:\n" + o[-2000:])
            res["convert_s"] = round(time.time() - t0, 1)
            m = json.load(open(os.path.join(out, "manifest.json")))
            res["services"] = len(m["services"])
            res["warnings"] = m["warnings"]
            project = m["project"]
            remote(f"[ -f /var/lib/lucy/{project}/deploy.json ] && /var/lib/lucy/{project}/bin/lucy-rt destroy {project} --purge >/dev/null 2>&1; true")
            dest = ship(out, t)
            t1 = time.time()
            extra = f" --mode {args.pve_mode} --lan-ip {args.lan_ip} --lan-gw {args.lan_gw}" if args.mode == "pve" else ""
            rc, o = remote(f"{dest}/deploy.sh{extra}", timeout=2400)
            log.append("== deploy\n" + o)
            res["deploy_s"] = round(time.time() - t1, 1)
            if rc != 0:
                raise RuntimeError("deploy failed:\n" + o[-3000:])
            all_ok = True
            for c in t["checks"]:
                ok, detail = poll(c, project)
                label = {k: v for k, v in c.items() if k not in ("timeout",)}
                print(f"  [{'PASS' if ok else 'FAIL'}] {json.dumps(label)[:110]} -> {detail[:160]}", flush=True)
                res["checks"].append(dict(check=label, ok=ok, detail=detail[:500]))
                all_ok = all_ok and ok
            res["ok"] = all_ok
            rc, st = lucy_rt(project, "status")
            res["status"] = st
            subprocess.run(["rm", "-rf", "--one-file-system", "--", out])
            if not all_ok:
                rc, lg = lucy_rt(project, "logs -n 40")
                log.append("== status\n" + st + "\n== logs\n" + lg)
        except Exception as e:  # noqa
            res["error"] = str(e)[-3000:]
            print("  ERROR:", str(e)[-1500:], flush=True)
            try:
                rc, st = lucy_rt(project, "status")
                rc, lg = lucy_rt(project, "logs -n 40")
                log.append("== status\n" + st + "\n== logs\n" + lg)
            except Exception:
                pass
        finally:
            if not args.keep:
                remote(f"[ -f /var/lib/lucy/{project}/deploy.json ] && /var/lib/lucy/{project}/bin/lucy-rt destroy {project} --purge >/dev/null 2>&1; rm -rf /root/lucy-matrix/{project}; true")
        res["total_s"] = round(time.time() - t0, 1)
        with open(os.path.join(args.results, f"{name}.{mode_label}.json"), "w") as f:
            json.dump(res, f, indent=2)
        with open(os.path.join(args.results, f"{name}.{mode_label}.log"), "w") as f:
            f.write("\n".join(log))
        print(f"  => {'PASS' if res['ok'] else 'FAIL'} ({res['total_s']}s)", flush=True)
        summary.append(res)
    print("\n======== SUMMARY")
    for r in summary:
        print(f"  {'PASS' if r['ok'] else 'FAIL'}  {r['name']}")
    print(f"{sum(r['ok'] for r in summary)}/{len(summary)} passed")


if __name__ == "__main__":
    main()
