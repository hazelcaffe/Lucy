import argparse
import json
import os
import shlex
import subprocess
import sys
import tempfile

from . import convert, util
from .dockerrun import parse_docker_run
from .util import log, die, sh

REPO = convert.REPO
RUNTIME = os.path.join(REPO, "build", "lucy-rt")

COMPOSE_NAMES = ("compose.yaml", "compose.yml", "docker-compose.yaml", "docker-compose.yml")


def ensure_runtime(rebuild=False):
    if rebuild or not os.path.exists(RUNTIME):
        log("building lucy-rt runtime")
        sh([os.path.join(REPO, "build.sh")])
    return RUNTIME


def find_compose(path):
    if os.path.isfile(path):
        return [os.path.abspath(path)], os.path.dirname(os.path.abspath(path))
    for n in COMPOSE_NAMES:
        p = os.path.join(path, n)
        if os.path.isfile(p):
            files = [os.path.abspath(p)]
            base, ext = os.path.splitext(n)
            ov = os.path.join(path, base + ".override" + ext)
            if os.path.isfile(ov):
                files.append(os.path.abspath(ov))
            return files, os.path.abspath(path)
    die(f"no compose file found in {path}")


def finish(out, manifest, make_run):
    print()
    log(f"bundle written to {out}")
    n = len(manifest["services"])
    print(f"    project: {manifest['project']}  services: {n}  networks: {len(manifest['networks'])}  volumes: {len(manifest['volumes'])}")
    if manifest["warnings"]:
        print(f"    {len(manifest['warnings'])} warning(s) recorded in manifest.json")
    if make_run:
        run_path = os.path.join(os.path.dirname(os.path.abspath(out.rstrip("/"))), f"{manifest['project']}-install.sh")
        log(f"creating self-extracting installer {run_path}")
        util.make_run_file(out, run_path, manifest["project"])
        size = os.path.getsize(run_path) >> 20
        print(f"\n    copy it to a Proxmox host (or any Linux/LXC box) and run as root:\n"
              f"      sh {os.path.basename(run_path)}            # any systemd Linux host / LXC: native services\n"
              f"      sh {os.path.basename(run_path)} --lan-ip 192.168.1.50/24 --lan-gw 192.168.1.1   # Proxmox: one LXC\n    ({size} MiB)")
    else:
        print(f"\n    copy the directory to the target and run as root:  {out}/deploy.sh")


def cmd_convert(a):
    files = []
    project_dir = None
    if a.file:
        files = [os.path.abspath(f) for f in a.file]
        project_dir = a.project_directory or os.path.dirname(files[0])
    else:
        files, project_dir = find_compose(a.path or ".")
        if a.project_directory:
            project_dir = a.project_directory
    cfg, base = convert.compose_config(files, project_dir, a.project_name, a.env_file or [], a.profile or [])
    project = cfg.get("name") or os.path.basename(project_dir)
    out = os.path.abspath(a.output or f"{project}.lucy")
    prepare_out(out, a.force)
    rt = ensure_runtime(a.rebuild_runtime)
    c = convert.Converter(cfg, project_dir, files, out, rt, pull=a.pull, host_paths=a.host_path or [])
    manifest = c.run(build_cmd_base=base)
    finish(out, manifest, a.run)


def prepare_out(out, force):
    if os.path.exists(out) and os.listdir(out):
        if not force and not os.path.exists(os.path.join(out, "manifest.json")):
            die(f"output directory {out} exists and is not a lucy bundle (use --force)")
        # rebuild in place: only images/ bin/ project/ external/ manifest are regenerated
        for sub in ("project", "external"):
            p = os.path.join(out, sub)
            if os.path.exists(p):
                subprocess.run(["chmod", "-R", "u+w", p])
                subprocess.run(["rm", "-rf", "--one-file-system", "--", p])
        img = os.path.join(out, "images")
        if os.path.isdir(img):
            for f in os.listdir(img):
                os.unlink(os.path.join(img, f))
    os.makedirs(out, exist_ok=True)


def compose_from_run(name, svc, nets, project):
    vols = {}
    for v in svc.get("volumes", []):
        src = v.split(":")[0] if isinstance(v, str) else v.get("source", "")
        if isinstance(v, str) and ":" not in v:
            continue
        if src and not src.startswith(("/", ".", "~")):
            vols[src] = {}
    doc = {"name": project, "services": {name: svc}}
    if vols:
        doc["volumes"] = vols
    if nets:
        doc["networks"] = {n: {} for n in nets if n != "default"}
    return doc


def cmd_run(a, argv=None):
    args = argv if argv is not None else a.docker_args
    if args and args[0] == "--":
        args = args[1:]
    try:
        name, svc, nets = parse_docker_run(args)
    except ValueError as e:
        die(str(e))
    image = svc["image"]
    base = image.split("/")[-1].split(":")[0].split("@")[0]
    name = name or base
    project = a.project_name or "".join(c for c in name.lower() if c.isalnum() or c in "-_") or "app"
    svc_name = "".join(c for c in name.lower() if c.isalnum() or c in "-_.") or "app"
    if name and a.keep_name:
        svc["container_name"] = name
    doc = compose_from_run(svc_name, svc, nets, project)
    workdir = os.path.abspath(a.context or ".")
    with tempfile.NamedTemporaryFile("w", suffix=".compose.json", dir=workdir, delete=False) as f:
        json.dump(doc, f, indent=2)
        cpath = f.name
    try:
        cfg, basecmd = convert.compose_config([cpath], workdir, project, [], [])
        out = os.path.abspath(a.output or f"{project}.lucy")
        prepare_out(out, a.force)
        rt = ensure_runtime(a.rebuild_runtime)
        c = convert.Converter(cfg, workdir, [cpath], out, rt, pull=a.pull, host_paths=a.host_path or [])
        manifest = c.run(build_cmd_base=basecmd)
    finally:
        os.unlink(cpath)
    finish(out, manifest, a.run)


def cmd_image(a):
    argv = []
    for p in a.publish or []:
        argv += ["-p", p]
    for e in a.env or []:
        argv += ["-e", e]
    for v in a.volume or []:
        argv += ["-v", v]
    if a.name:
        argv += ["--name", a.name]
    if a.restart:
        argv += ["--restart", a.restart]
    argv.append(a.image)
    argv += a.cmd or []
    cmd_run(a, argv)


def cmd_deploy(a):
    target = os.path.abspath(a.bundle)
    ssh_base = ["ssh", "-o", "StrictHostKeyChecking=accept-new"]
    scp_base = ["scp", "-o", "StrictHostKeyChecking=accept-new"]
    if os.environ.get("SSHPASS"):
        ssh_base = ["sshpass", "-e"] + ssh_base
        scp_base = ["sshpass", "-e"] + scp_base
    host = a.host
    extra = a.deploy_args
    if extra and extra[0] == "--":
        extra = extra[1:]
    if target.endswith(".run"):
        remote = f"/root/{os.path.basename(target)}"
        log(f"copying {target} to {host}:{remote}")
        sh(scp_base + [target, f"{host}:{remote}"])
        cmd = f"sh {shlex.quote(remote)} " + " ".join(shlex.quote(x) for x in extra) + f"; rc=$?; rm -f {shlex.quote(remote)}; exit $rc"
    else:
        remote = f"/root/lucy-bundle-{os.path.basename(target)}"
        log(f"copying {target}/ to {host}:{remote}")
        sh(ssh_base + [host, f"mkdir -p {shlex.quote(remote)}"])
        p1 = subprocess.Popen(["tar", "-C", target, "-cf", "-", "."], stdout=subprocess.PIPE)
        p2 = subprocess.run(ssh_base + [host, f"tar -x -C {shlex.quote(remote)}"], stdin=p1.stdout)
        p1.wait()
        if p2.returncode != 0:
            die("copy failed")
        cmd = f"{shlex.quote(remote)}/deploy.sh " + " ".join(shlex.quote(x) for x in extra)
    r = subprocess.run(ssh_base + ["-t", host, cmd])
    sys.exit(r.returncode)


def main(argv=None):
    p = argparse.ArgumentParser(prog="lucy", description="Lucy: convert Docker images and compose projects into LXC containers (Proxmox VE or plain LXC).")
    sub = p.add_subparsers(dest="cmd", required=True)

    def common(sp):
        sp.add_argument("-o", "--output", help="bundle directory (default: <project>.lucy)")
        sp.add_argument("--script", "--run", dest="run", action="store_true",
                        help="also create ONE self-contained bash installer: <project>-install.sh")
        sp.add_argument("--pull", action="store_true", help="always pull images")
        sp.add_argument("--force", action="store_true", help="overwrite output directory")
        sp.add_argument("--host-path", action="append", help="treat binds under this path as host paths (not copied)")
        sp.add_argument("--rebuild-runtime", action="store_true", help="rebuild lucy-rt before converting")

    c = sub.add_parser("convert", help="convert a docker compose project")
    c.add_argument("path", nargs="?", help="compose file or directory containing one (default: .)")
    c.add_argument("-f", "--file", action="append", help="compose file(s), like docker compose -f")
    c.add_argument("-p", "--project-name")
    c.add_argument("--project-directory")
    c.add_argument("--env-file", action="append")
    c.add_argument("--profile", action="append")
    common(c)
    c.set_defaults(fn=cmd_convert)

    r = sub.add_parser("run", help="convert a 'docker run ...' command line")
    r.add_argument("-p", "--project-name")
    r.add_argument("--keep-name", action="store_true", help="use --name as the container name")
    r.add_argument("--context", help="directory relative bind paths are resolved against (default: .)")
    common(r)
    r.add_argument("docker_args", nargs=argparse.REMAINDER, help="-- docker run [flags] IMAGE [CMD...]")
    r.set_defaults(fn=cmd_run)

    i = sub.add_parser("image", help="convert a single image (e.g. from Docker Hub)")
    i.add_argument("image")
    i.add_argument("cmd", nargs="*")
    i.add_argument("-P", "--publish", action="append", help="HOST:CONTAINER port")
    i.add_argument("-e", "--env", action="append")
    i.add_argument("-v", "--volume", action="append")
    i.add_argument("--name")
    i.add_argument("--restart", default="unless-stopped")
    i.add_argument("--project-name")
    i.add_argument("--keep-name", action="store_true")
    i.add_argument("--context")
    common(i)
    i.set_defaults(fn=cmd_image)

    d = sub.add_parser("deploy", help="copy a bundle (dir or .run) to a host over ssh and deploy it")
    d.add_argument("bundle")
    d.add_argument("--host", required=True, help="user@host (SSHPASS env var enables password auth via sshpass)")
    d.add_argument("deploy_args", nargs=argparse.REMAINDER, help="-- options for lucy-rt deploy")
    d.set_defaults(fn=cmd_deploy)

    b = sub.add_parser("build-runtime", help="(re)build the static lucy-rt binary")
    b.set_defaults(fn=lambda a: ensure_runtime(True))

    a = p.parse_args(argv)
    a.fn(a)
