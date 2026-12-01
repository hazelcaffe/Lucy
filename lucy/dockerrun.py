"""Translate a `docker run ...` command line into a compose service definition."""

import shlex

# flags that take a value
VALUE_FLAGS = {
    "-e": "env", "--env": "env", "--env-file": "env_file", "-p": "ports", "--publish": "ports",
    "-v": "volumes", "--volume": "volumes", "--mount": "mount", "--name": "name", "-h": "hostname",
    "--hostname": "hostname", "--domainname": "domainname", "-u": "user", "--user": "user", "-w": "workdir",
    "--workdir": "workdir", "--entrypoint": "entrypoint", "--restart": "restart", "--network": "network",
    "--net": "network", "--network-alias": "alias", "--ip": "ip", "--ip6": "ip6", "--mac-address": "mac",
    "--dns": "dns", "--dns-search": "dns_search", "--dns-option": "dns_opt", "--add-host": "extra_hosts",
    "--cap-add": "cap_add", "--cap-drop": "cap_drop", "--security-opt": "security_opt", "--sysctl": "sysctls",
    "--ulimit": "ulimits", "--shm-size": "shm_size", "-m": "mem_limit", "--memory": "mem_limit",
    "--cpus": "cpus", "--pids-limit": "pids_limit", "--tmpfs": "tmpfs", "--device": "devices",
    "--label": "labels", "-l": "labels", "--group-add": "group_add", "--stop-signal": "stop_signal",
    "--stop-timeout": "stop_timeout", "--health-cmd": "health_cmd", "--health-interval": "health_interval",
    "--health-timeout": "health_timeout", "--health-retries": "health_retries",
    "--health-start-period": "health_start_period", "--platform": "platform", "--pull": "pull",
    "--log-driver": None, "--log-opt": None, "--cgroupns": None, "--pid": "pid", "--ipc": "ipc",
    "--expose": "expose", "--volumes-from": "volumes_from", "--link": "links", "--userns": None,
    "--memory-swap": None, "--cpu-shares": None, "-c": None, "--cpuset-cpus": None, "--gpus": None,
}
BOOL_FLAGS = {
    "-d": None, "--detach": None, "--rm": None, "-i": "stdin_open", "--interactive": "stdin_open",
    "-t": "tty", "--tty": "tty", "--privileged": "privileged", "--init": None, "--read-only": "read_only",
    "-P": None, "--publish-all": None, "--no-healthcheck": "no_healthcheck", "-it": "it", "-ti": "it",
}


def parse_docker_run(args):
    if isinstance(args, str):
        args = shlex.split(args)
    args = list(args)
    if args[:2] == ["docker", "run"]:
        args = args[2:]
    elif args[:3] == ["docker", "container", "run"]:
        args = args[3:]
    elif args and args[0] == "run":
        args = args[1:]
    svc = {}
    lists = {}
    i = 0
    while i < len(args):
        a = args[i]
        if a == "--":
            i += 1
            break
        if not a.startswith("-") or a == "-":
            break
        val = None
        if a.startswith("--") and "=" in a:
            a, val = a.split("=", 1)
        if a in BOOL_FLAGS:
            key = BOOL_FLAGS[a]
            if key == "it":
                svc["tty"] = True
                svc["stdin_open"] = True
            elif key:
                svc[key] = True
            i += 1
            continue
        # combined short bool flags like -dit
        if len(a) > 2 and a[1] != "-" and all(f"-{c}" in BOOL_FLAGS for c in a[1:]):
            for c in a[1:]:
                key = BOOL_FLAGS[f"-{c}"]
                if key:
                    svc[key] = True
            i += 1
            continue
        if a in VALUE_FLAGS:
            if val is None:
                i += 1
                if i >= len(args):
                    raise ValueError(f"missing value for {a}")
                val = args[i]
            key = VALUE_FLAGS[a]
            if key:
                lists.setdefault(key, []).append(val)
            i += 1
            continue
        raise ValueError(f"unsupported docker run flag: {a}")
    if i >= len(args):
        raise ValueError("no image given")
    image = args[i]
    command = args[i + 1:]

    one = lambda k: lists[k][-1] if k in lists else None
    svc["image"] = image
    if command:
        svc["command"] = command
    if one("entrypoint") is not None:
        svc["entrypoint"] = [one("entrypoint")] if one("entrypoint") else []
    name = one("name")
    for k, ck in (("hostname", "hostname"), ("domainname", "domainname"), ("user", "user"), ("workdir", "working_dir"),
                  ("restart", "restart"), ("shm_size", "shm_size"), ("mem_limit", "mem_limit"),
                  ("stop_signal", "stop_signal"), ("platform", "platform"), ("pid", "pid"), ("ipc", "ipc")):
        if one(k) is not None:
            svc[ck] = one(k)
    if one("cpus"):
        svc["cpus"] = float(one("cpus"))
    if one("pids_limit"):
        svc["pids_limit"] = int(one("pids_limit"))
    if one("stop_timeout"):
        svc["stop_grace_period"] = f"{one('stop_timeout')}s"
    if "env" in lists:
        svc["environment"] = lists["env"]
    if "env_file" in lists:
        svc["env_file"] = lists["env_file"]
    if "ports" in lists:
        svc["ports"] = lists["ports"]
    if "expose" in lists:
        svc["expose"] = lists["expose"]
    vols = list(lists.get("volumes", []))
    for m in lists.get("mount", []):
        kv = dict(p.split("=", 1) if "=" in p else (p, "true") for p in m.split(","))
        v = {"type": kv.get("type", "volume"), "target": kv.get("target") or kv.get("destination") or kv.get("dst")}
        src = kv.get("source") or kv.get("src")
        if src:
            v["source"] = src
        if kv.get("readonly") in ("true", "1") or "ro" in kv:
            v["read_only"] = True
        if v["type"] == "tmpfs" and kv.get("tmpfs-size"):
            v["tmpfs"] = {"size": kv["tmpfs-size"]}
        vols.append(v)
    if vols:
        svc["volumes"] = vols
    for k in ("dns", "dns_search", "dns_opt", "extra_hosts", "cap_add", "cap_drop", "security_opt", "tmpfs",
              "devices", "group_add", "volumes_from", "links"):
        if k in lists:
            svc[k] = lists[k]
    if "sysctls" in lists:
        svc["sysctls"] = lists["sysctls"]
    if "labels" in lists:
        svc["labels"] = lists["labels"]
    if "ulimits" in lists:
        ul = {}
        for u in lists["ulimits"]:
            n, _, v = u.partition("=")
            soft, _, hard = v.partition(":")
            ul[n] = {"soft": int(soft), "hard": int(hard or soft)}
        svc["ulimits"] = ul
    if "health_cmd" in lists:
        hc = {"test": ["CMD-SHELL", one("health_cmd")]}
        for k, ck in (("health_interval", "interval"), ("health_timeout", "timeout"),
                      ("health_start_period", "start_period")):
            if one(k):
                hc[ck] = one(k)
        if one("health_retries"):
            hc["retries"] = int(one("health_retries"))
        svc["healthcheck"] = hc
    if svc.pop("no_healthcheck", False):
        svc["healthcheck"] = {"disable": True}
    net = one("network")
    top_networks = {}
    if net in ("host", "none") or (net or "").startswith("container:"):
        svc["network_mode"] = net
    elif net and net != "bridge":
        top_networks[net] = {}
    nets_cfg = {}
    if one("ip") or one("ip6") or "alias" in lists or one("mac"):
        key = net if net and net not in ("bridge", "host", "none") else "default"
        nc = {}
        if one("ip"):
            nc["ipv4_address"] = one("ip")
        if one("ip6"):
            nc["ipv6_address"] = one("ip6")
        if "alias" in lists:
            nc["aliases"] = lists["alias"]
        if one("mac"):
            nc["mac_address"] = one("mac")
        nets_cfg[key] = nc
    if top_networks and not nets_cfg:
        nets_cfg = {n: {} for n in top_networks}
    if nets_cfg:
        svc["networks"] = nets_cfg
        for n in nets_cfg:
            top_networks.setdefault(n, {})
    return name, svc, top_networks
