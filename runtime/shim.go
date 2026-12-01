package main

import (
	"bufio"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const shimAPIVersion = "1.45"

type shim struct {
	dp       *deployment
	mu       sync.Mutex
	execs    map[string]*execInst
	runCache map[string]runCacheEnt
	prevCPU  map[string]map[string]any
}

type runCacheEnt struct {
	at      time.Time
	running bool
	pid     int
}

type execInst struct {
	ID, Svc               string
	Cmd                   []string
	User, WorkingDir      string
	Env                   []string
	Tty, Privileged       bool
	AttachStdin           bool
	AttachStdout          bool
	AttachStderr          bool
	Running               bool
	ExitCode              *int
	Pid                   int
	created               time.Time
}

func shimMain(args []string) {
	p, _ := projectArg(args)
	dp, err := openDeployment(p)
	if err != nil {
		fatalf("%v", err)
	}
	sock := filepath.Join(dp.root, "sock", "docker.sock")
	os.MkdirAll(filepath.Dir(sock), 0755)
	os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		fatalf("listen %s: %v", sock, err)
	}
	os.Chmod(sock, 0666)
	sh := &shim{dp: dp, execs: map[string]*execInst{}, runCache: map[string]runCacheEnt{}, prevCPU: map[string]map[string]any{}}
	go sh.gcExecs()
	fmt.Printf("lucy shim: Docker Engine API %s emulation for project %s on %s\n", shimAPIVersion, p, sock)
	srv := &http.Server{Handler: sh}
	if err := srv.Serve(ln); err != nil {
		fatalf("serve: %v", err)
	}
}

func (sh *shim) gcExecs() {
	for range time.Tick(time.Minute) {
		sh.mu.Lock()
		for id, e := range sh.execs {
			if !e.Running && time.Since(e.created) > 10*time.Minute {
				delete(sh.execs, id)
			}
		}
		sh.mu.Unlock()
	}
}

var verRe = regexp.MustCompile(`^/v[0-9]+(\.[0-9]+)?`)

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Api-Version", shimAPIVersion)
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func errJSON(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"message": msg})
}

func (sh *shim) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := verRe.ReplaceAllString(r.URL.Path, "")
	parts := strings.Split(strings.Trim(path, "/"), "/")
	w.Header().Set("Server", "Docker/27.0.0 (linux) lucy")
	w.Header().Set("Api-Version", shimAPIVersion)
	w.Header().Set("Ostype", "linux")
	defer func() {
		if e := recover(); e != nil {
			errJSON(w, 500, fmt.Sprint(e))
		}
	}()
	switch {
	case path == "/_ping":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Docker-Experimental", "false")
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		w.WriteHeader(200)
		if r.Method != http.MethodHead {
			w.Write([]byte("OK"))
		}
	case path == "/version":
		writeJSON(w, 200, sh.version())
	case path == "/info":
		writeJSON(w, 200, sh.info())
	case path == "/events":
		sh.events(w, r)
	case path == "/containers/json":
		sh.listContainers(w, r)
	case len(parts) >= 3 && parts[0] == "containers":
		sh.containerRoute(w, r, parts[1], parts[2])
	case len(parts) == 3 && parts[0] == "exec":
		sh.execRoute(w, r, parts[1], parts[2])
	case path == "/networks":
		writeJSON(w, 200, sh.networks())
	case len(parts) == 2 && parts[0] == "networks":
		for _, n := range sh.networks() {
			if n["Id"] == parts[1] || n["Name"] == parts[1] {
				writeJSON(w, 200, n)
				return
			}
		}
		errJSON(w, 404, "network "+parts[1]+" not found")
	case path == "/images/json":
		writeJSON(w, 200, sh.images())
	case path == "/volumes":
		var vols []map[string]any
		for _, v := range sh.dp.m.Volumes {
			vols = append(vols, map[string]any{"Name": v.FullName, "Driver": "local", "Mountpoint": filepath.Join(sh.dp.root, "volumes", v.Name),
				"Labels": v.Labels, "Scope": "local", "Options": map[string]string{}})
		}
		writeJSON(w, 200, map[string]any{"Volumes": vols, "Warnings": []string{}})
	default:
		errJSON(w, 404, "page not found")
	}
}

func (sh *shim) version() map[string]any {
	var u unix.Utsname
	unix.Uname(&u)
	kv := strings.TrimRight(string(u.Release[:]), "\x00")
	return map[string]any{
		"Platform":      map[string]string{"Name": "lucy (Docker-API emulation over LXC)"},
		"Version":       "27.0.0", "ApiVersion": shimAPIVersion, "MinAPIVersion": "1.24",
		"GitCommit":     "lucy", "GoVersion": runtime.Version(), "Os": "linux", "Arch": runtime.GOARCH,
		"KernelVersion": kv, "BuildTime": "2026-01-01T00:00:00.000000000+00:00",
		"Components": []map[string]any{{"Name": "Engine", "Version": "27.0.0", "Details": map[string]string{"ApiVersion": shimAPIVersion, "MinAPIVersion": "1.24", "Os": "linux", "Arch": runtime.GOARCH, "KernelVersion": kv}}},
	}
}

func (sh *shim) info() map[string]any {
	running := 0
	for _, name := range sh.dp.m.Order {
		if ok, _ := sh.running(name); ok {
			running++
		}
	}
	hn, _ := os.Hostname()
	var u unix.Utsname
	unix.Uname(&u)
	mem := int64(sh.dp.memDefault()) << 20
	return map[string]any{
		"ID": shortHash(hn+sh.dp.m.Project, 32), "Containers": len(sh.dp.m.Order), "ContainersRunning": running,
		"ContainersPaused": 0, "ContainersStopped": len(sh.dp.m.Order) - running, "Images": len(sh.dp.m.Images),
		"Driver": "lxc", "DockerRootDir": sh.dp.root, "MemTotal": mem, "NCPU": runtime.NumCPU(), "Name": hn,
		"OperatingSystem": "lucy LXC", "OSType": "linux", "Architecture": "x86_64", "ServerVersion": "27.0.0",
		"KernelVersion": strings.TrimRight(string(u.Release[:]), "\x00"), "CgroupDriver": "systemd", "CgroupVersion": "2",
		"Labels": []string{}, "Warnings": []string{},
	}
}

func (sh *shim) running(svc string) (bool, int) {
	ct := sh.dp.st.Containers[svc]
	if ct == nil {
		return false, 0
	}
	sh.mu.Lock()
	if e, ok := sh.runCache[svc]; ok && time.Since(e.at) < time.Second {
		sh.mu.Unlock()
		return e.running, e.pid
	}
	sh.mu.Unlock()
	r, pid := sh.dp.be.Running(ct)
	sh.mu.Lock()
	sh.runCache[svc] = runCacheEnt{at: time.Now(), running: r, pid: pid}
	sh.mu.Unlock()
	return r, pid
}

func (sh *shim) invalidate(svc string) {
	sh.mu.Lock()
	delete(sh.runCache, svc)
	sh.mu.Unlock()
}

func (sh *shim) findSvc(id string) *Service {
	id = strings.TrimPrefix(id, "/")
	for _, name := range sh.dp.m.Order {
		s := sh.dp.svcIdx[name]
		if s.ID == id || s.ContainerName == id || s.Name == id || (len(id) >= 4 && strings.HasPrefix(s.ID, id)) {
			return s
		}
	}
	return nil
}

type cstate struct {
	Status                 string
	Running, Restarting    bool
	Pid, ExitCode, Restart int
	Started, Finished, Err string
	Health                 *HealthState
}

func (sh *shim) stateOf(svc *Service) cstate {
	running, _ := sh.running(svc.Name)
	st := sh.dp.readState(svc.Name)
	cs := cstate{Status: "exited", Started: "0001-01-01T00:00:00Z", Finished: "0001-01-01T00:00:00Z"}
	if st != nil {
		cs.ExitCode, cs.Restart, cs.Err = st.ExitCode, st.RestartCount, st.Error
		if st.StartedAt != "" {
			cs.Started = st.StartedAt
		}
		if st.FinishedAt != "" {
			cs.Finished = st.FinishedAt
		}
		cs.Health = st.Health
	}
	if running {
		cs.Status, cs.Running = "running", true
		if st != nil {
			switch st.Status {
			case "restarting":
				cs.Status, cs.Restarting = "restarting", true
			case "exited":
				cs.Status, cs.Running = "exited", false
			case "created":
				cs.Status, cs.Running = "created", false
			}
			cs.Pid = st.Pid
		}
		if _, pid := sh.running(svc.Name); pid > 0 && cs.Running {
			cs.Pid = pid
		}
	} else if st == nil {
		cs.Status = "created"
	}
	return cs
}

func humanUp(started string) string {
	t, err := time.Parse(time.RFC3339Nano, started)
	if err != nil {
		return "Up"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("Up %d seconds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("Up %d minutes", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("Up %d hours", int(d.Hours()))
	}
	return fmt.Sprintf("Up %d days", int(d.Hours()/24))
}

func (sh *shim) netSettings(svc *Service) map[string]any {
	nets := map[string]any{}
	first := map[string]any{}
	for _, na := range sh.dp.effectiveNets(svc) {
		nw := sh.dp.netByName(na.Network)
		if nw == nil {
			continue
		}
		e := map[string]any{
			"IPAMConfig": map[string]string{"IPv4Address": na.IPv4, "IPv6Address": na.IPv6}, "Links": nil,
			"Aliases": append([]string{svc.ContainerName, svc.Name}, na.Aliases...), "MacAddress": na.MAC,
			"NetworkID": nw.ID, "EndpointID": shortHash(svc.ID+nw.Name, 64), "Gateway": nw.Gateway,
			"IPAddress": na.IPv4, "IPPrefixLen": prefixLen(nw.Subnet), "IPv6Gateway": nw.Gateway6,
			"GlobalIPv6Address": na.IPv6, "GlobalIPv6PrefixLen": 0, "DriverOpts": nil,
			"DNSNames": append([]string{svc.ContainerName, svc.ID[:12], svc.Name}, na.Aliases...),
		}
		if na.IPv6 != "" {
			e["GlobalIPv6PrefixLen"] = prefixLen(nw.Subnet6)
		}
		nets[nw.FullName] = e
		if len(first) == 0 {
			first = e
		}
	}
	if svc.NetworkMode == "host" {
		nets["host"] = map[string]any{"NetworkID": shortHash("host", 64), "IPAddress": "", "Gateway": "", "MacAddress": ""}
	}
	ports := map[string]any{}
	for _, p := range svc.Ports {
		k := fmt.Sprintf("%d/%s", p.Target, p.Protocol)
		cur, _ := ports[k].([]map[string]string)
		if p.Published > 0 {
			hip := p.HostIP
			if hip == "" {
				hip = "0.0.0.0"
			}
			cur = append(cur, map[string]string{"HostIp": hip, "HostPort": strconv.Itoa(p.Published)})
		}
		ports[k] = cur
	}
	// like dockerd: every exposed port is listed, unpublished ones as null
	for _, e := range exposedKeys(svc) {
		if _, ok := ports[e]; !ok {
			ports[e] = nil
		}
	}
	ns := map[string]any{
		"Bridge": "", "SandboxID": shortHash(svc.ID+"sandbox", 64), "SandboxKey": "/var/run/docker/netns/" + svc.ID[:12],
		"HairpinMode": false, "LinkLocalIPv6Address": "", "LinkLocalIPv6PrefixLen": 0, "Ports": ports,
		"Networks": nets, "EndpointID": "", "Gateway": "", "IPAddress": "", "IPPrefixLen": 0, "MacAddress": "",
		"GlobalIPv6Address": "", "GlobalIPv6PrefixLen": 0, "IPv6Gateway": "", "SecondaryIPAddresses": nil, "SecondaryIPv6Addresses": nil,
	}
	if len(first) > 0 {
		ns["Gateway"], ns["IPAddress"], ns["IPPrefixLen"], ns["MacAddress"] = first["Gateway"], first["IPAddress"], first["IPPrefixLen"], first["MacAddress"]
	}
	return ns
}

func (sh *shim) mountsOf(svc *Service) []map[string]any {
	var out []map[string]any
	for _, m := range svc.Mounts {
		e := map[string]any{"Destination": m.Target, "RW": !m.ReadOnly, "Mode": "", "Propagation": "rprivate"}
		switch m.Type {
		case "volume":
			e["Type"], e["Name"], e["Driver"] = "volume", m.Source, "local"
			e["Source"] = filepath.Join(sh.dp.root, "volumes", m.Source)
		case "bind":
			e["Type"], e["Source"] = "bind", filepath.Join(sh.dp.root, m.Source)
		case "host":
			e["Type"], e["Source"] = "bind", m.Source
		case "docker-socket":
			e["Type"], e["Source"] = "bind", "/var/run/docker.sock"
		case "tmpfs":
			e["Type"], e["Source"] = "tmpfs", ""
		}
		out = append(out, e)
	}
	if out == nil {
		out = []map[string]any{}
	}
	return out
}

func (sh *shim) imageID(svc *Service) string {
	if img, ok := sh.dp.m.Images[svc.Image]; ok && img.ID != "" {
		return img.ID
	}
	return "sha256:" + shortHash(svc.ImageRef, 64)
}

func (sh *shim) inspect(svc *Service) map[string]any {
	cs := sh.stateOf(svc)
	state := map[string]any{
		"Status": cs.Status, "Running": cs.Running, "Paused": false, "Restarting": cs.Restarting, "OOMKilled": false,
		"Dead": false, "Pid": cs.Pid, "ExitCode": cs.ExitCode, "Error": cs.Err, "StartedAt": cs.Started, "FinishedAt": cs.Finished,
	}
	if cs.Health != nil {
		state["Health"] = cs.Health
	}
	var path string
	var args []string
	if len(svc.Argv) > 0 {
		path, args = svc.Argv[0], svc.Argv[1:]
	}
	if args == nil {
		args = []string{}
	}
	ct := sh.dp.st.Containers[svc.Name]
	created := "2026-01-01T00:00:00Z"
	if st, err := os.Stat(filepath.Join(sh.dp.ctDir(svc.Name), "config.json")); err == nil {
		created = st.ModTime().UTC().Format(time.RFC3339Nano)
	}
	restartName, maxRetry := svc.Restart, 0
	if i := strings.Index(restartName, ":"); i >= 0 {
		maxRetry, _ = strconv.Atoi(restartName[i+1:])
		restartName = restartName[:i]
	}
	if restartName == "" {
		restartName = "no"
	}
	pb := map[string]any{}
	for _, p := range svc.Ports {
		if p.Published > 0 {
			k := fmt.Sprintf("%d/%s", p.Target, p.Protocol)
			cur, _ := pb[k].([]map[string]string)
			pb[k] = append(cur, map[string]string{"HostIp": p.HostIP, "HostPort": strconv.Itoa(p.Published)})
		}
	}
	netMode := svc.NetworkMode
	if netMode == "" && len(svc.Networks) > 0 {
		if nw := sh.dp.netByName(svc.Networks[0].Network); nw != nil {
			netMode = nw.FullName
		}
	}
	exposed := map[string]any{}
	for _, e := range svc.Expose {
		if !strings.Contains(e, "/") {
			e += "/tcp"
		}
		exposed[e] = map[string]any{}
	}
	var hc any
	if svc.Healthcheck != nil {
		h := svc.Healthcheck
		hc = map[string]any{"Test": h.Test, "Interval": int64(h.Interval * 1e9), "Timeout": int64(h.Timeout * 1e9),
			"StartPeriod": int64(h.StartPeriod * 1e9), "Retries": h.Retries}
	}
	hn := svc.Hostname
	if hn == "" {
		hn = svc.ID[:12]
	}
	lxcName := ""
	if ct != nil {
		lxcName = ct.LXCName
	}
	return map[string]any{
		"Id": svc.ID, "Created": created, "Path": path, "Args": args, "State": state, "Image": sh.imageID(svc),
		"ResolvConfPath": "/etc/resolv.conf", "HostnamePath": "/etc/hostname", "HostsPath": "/etc/hosts",
		"LogPath":        filepath.Join(sh.dp.ctDir(svc.Name), "container.log"), "Name": "/" + svc.ContainerName,
		"RestartCount": cs.Restart, "Driver": "lxc", "Platform": "linux", "MountLabel": "", "ProcessLabel": "",
		"AppArmorProfile": "", "ExecIDs": nil,
		"HostConfig": map[string]any{
			"NetworkMode": netMode, "RestartPolicy": map[string]any{"Name": restartName, "MaximumRetryCount": maxRetry},
			"Privileged": svc.Privileged, "CapAdd": svc.CapAdd, "CapDrop": svc.CapDrop, "PortBindings": pb,
			"Memory": svc.MemLimit, "NanoCpus": int64(svc.Cpus * 1e9), "Dns": svc.DNS, "DnsSearch": svc.DNSSearch,
			"ExtraHosts": svc.ExtraHosts, "SecurityOpt": svc.SecurityOpt, "ShmSize": svc.ShmSize, "LogConfig": map[string]any{"Type": "json-file", "Config": map[string]string{}},
			"Runtime": "lxc", "Init": true, "Sysctls": svc.Sysctls,
		},
		"GraphDriver": map[string]any{"Name": "lxc", "Data": map[string]string{"LXC": lxcName}},
		"Mounts":      sh.mountsOf(svc),
		"Config": map[string]any{
			"Hostname": hn, "Domainname": svc.Domainname, "User": svc.User, "AttachStdin": false,
			"AttachStdout": false, "AttachStderr": false, "ExposedPorts": exposed, "Tty": svc.Tty, "OpenStdin": svc.StdinOpen,
			"StdinOnce": false, "Env": svc.Env, "Cmd": svc.Cmd, "Healthcheck": hc, "Image": svc.ImageRef, "Volumes": nil,
			"WorkingDir": svc.WorkingDir, "Entrypoint": svc.Entrypoint, "OnBuild": nil, "Labels": svc.Labels, "StopSignal": svc.StopSignal,
		},
		"NetworkSettings": sh.netSettings(svc),
	}
}

func (sh *shim) summary(svc *Service) map[string]any {
	cs := sh.stateOf(svc)
	status := fmt.Sprintf("Exited (%d)", cs.ExitCode)
	switch cs.Status {
	case "running":
		status = humanUp(cs.Started)
		if cs.Health != nil {
			status += " (" + cs.Health.Status + ")"
		}
	case "restarting":
		status = "Restarting"
	case "created":
		status = "Created"
	}
	var ports []map[string]any
	for _, p := range svc.Ports {
		e := map[string]any{"PrivatePort": p.Target, "Type": p.Protocol}
		if p.Published > 0 {
			hip := p.HostIP
			if hip == "" {
				hip = "0.0.0.0"
			}
			e["IP"], e["PublicPort"] = hip, p.Published
		}
		ports = append(ports, e)
	}
	seen := map[string]bool{}
	for _, p := range svc.Ports {
		seen[fmt.Sprintf("%d/%s", p.Target, p.Protocol)] = true
	}
	for _, e := range exposedKeys(svc) {
		if seen[e] {
			continue
		}
		parts := strings.SplitN(e, "/", 2)
		if n, err := strconv.Atoi(parts[0]); err == nil {
			ports = append(ports, map[string]any{"PrivatePort": n, "Type": parts[1]})
		}
	}
	if ports == nil {
		ports = []map[string]any{}
	}
	created := time.Now().Unix()
	if st, err := os.Stat(filepath.Join(sh.dp.ctDir(svc.Name), "config.json")); err == nil {
		created = st.ModTime().Unix()
	}
	netMode := svc.NetworkMode
	if netMode == "" {
		netMode = "bridge"
	}
	ns := sh.netSettings(svc)
	return map[string]any{
		"Id": svc.ID, "Names": []string{"/" + svc.ContainerName}, "Image": svc.ImageRef, "ImageID": sh.imageID(svc),
		"Command": strings.Join(svc.Argv, " "), "Created": created, "Ports": ports, "Labels": svc.Labels,
		"State": cs.Status, "Status": status, "HostConfig": map[string]any{"NetworkMode": netMode},
		"NetworkSettings": map[string]any{"Networks": ns["Networks"]}, "Mounts": sh.mountsOf(svc),
	}
}

// filters: {"key": ["v1","v2"]} or {"key": {"v1": true}}
func parseFilters(raw string) map[string][]string {
	out := map[string][]string{}
	if raw == "" {
		return out
	}
	var m map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &m) != nil {
		return out
	}
	for k, v := range m {
		var list []string
		if json.Unmarshal(v, &list) == nil {
			out[k] = list
			continue
		}
		var mm map[string]bool
		if json.Unmarshal(v, &mm) == nil {
			for x, ok := range mm {
				if ok {
					out[k] = append(out[k], x)
				}
			}
		}
	}
	return out
}

func (sh *shim) matches(svc *Service, f map[string][]string, cs cstate) bool {
	for k, vals := range f {
		any := false
		for _, v := range vals {
			switch k {
			case "id":
				any = any || strings.HasPrefix(svc.ID, v)
			case "name":
				n := "/" + svc.ContainerName
				if re, err := regexp.Compile(v); err == nil {
					any = any || re.MatchString(n)
				} else {
					any = any || strings.Contains(n, v)
				}
			case "label":
				if i := strings.Index(v, "="); i >= 0 {
					val, ok := svc.Labels[v[:i]]
					any = any || (ok && val == v[i+1:])
				} else {
					_, ok := svc.Labels[v]
					any = any || ok
				}
			case "status":
				any = any || cs.Status == v
			case "ancestor":
				any = any || svc.ImageRef == v || strings.HasPrefix(sh.imageID(svc), v)
			case "network":
				for _, na := range svc.Networks {
					if nw := sh.dp.netByName(na.Network); nw != nil && (nw.FullName == v || nw.Name == v || nw.ID == v) {
						any = true
					}
				}
			default:
				any = true
			}
		}
		if !any {
			return false
		}
	}
	return true
}

func (sh *shim) listContainers(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	all := q.Get("all") == "1" || q.Get("all") == "true" || q.Get("all") == "True"
	f := parseFilters(q.Get("filters"))
	out := []map[string]any{}
	for _, name := range sh.dp.m.Order {
		svc := sh.dp.svcIdx[name]
		cs := sh.stateOf(svc)
		if !all && cs.Status != "running" && cs.Status != "restarting" {
			if _, ok := f["status"]; !ok {
				continue
			}
		}
		if !sh.matches(svc, f, cs) {
			continue
		}
		out = append(out, sh.summary(svc))
	}
	writeJSON(w, 200, out)
}

func (sh *shim) containerRoute(w http.ResponseWriter, r *http.Request, id, action string) {
	svc := sh.findSvc(id)
	if svc == nil {
		errJSON(w, 404, "No such container: "+id)
		return
	}
	ct := sh.dp.st.Containers[svc.Name]
	q := r.URL.Query()
	timeout := int(svc.StopGrace)
	if timeout <= 0 {
		timeout = 10
	}
	if t := q.Get("t"); t != "" {
		timeout, _ = strconv.Atoi(t)
	}
	switch action {
	case "json":
		writeJSON(w, 200, sh.inspect(svc))
	case "start":
		if ok, _ := sh.running(svc.Name); ok {
			w.WriteHeader(304)
			return
		}
		sh.dp.clearState(svc.Name)
		if err := sh.dp.be.Start(ct); err != nil {
			errJSON(w, 500, err.Error())
			return
		}
		sh.invalidate(svc.Name)
		w.WriteHeader(204)
	case "stop", "kill":
		if ok, _ := sh.running(svc.Name); !ok {
			w.WriteHeader(304)
			return
		}
		if action == "kill" {
			if sig := q.Get("signal"); sig != "" && parseSignal(sig) != unix.SIGKILL {
				// deliver to the main process via init
				exec.Command(sh.dp.be.AttachCmd(ct, []string{"/bin/sh", "-c", "kill -" + strings.TrimPrefix(strings.ToUpper(sig), "SIG") + " 1"})[0],
					sh.dp.be.AttachCmd(ct, []string{"/bin/sh", "-c", "kill -" + strings.TrimPrefix(strings.ToUpper(sig), "SIG") + " 1"})[1:]...).Run()
				w.WriteHeader(204)
				return
			}
			timeout = 0
		}
		if err := sh.dp.be.Stop(ct, timeout+5); err != nil {
			errJSON(w, 500, err.Error())
			return
		}
		sh.invalidate(svc.Name)
		w.WriteHeader(204)
	case "restart":
		sh.dp.be.Stop(ct, timeout+5)
		sh.dp.clearState(svc.Name)
		if err := sh.dp.be.Start(ct); err != nil {
			errJSON(w, 500, err.Error())
			return
		}
		sh.invalidate(svc.Name)
		waitFor(30*time.Second, func() bool {
			s := sh.dp.readState(svc.Name)
			return s != nil && s.Status == "running"
		})
		w.WriteHeader(204)
	case "pause", "unpause", "update", "rename", "resize", "wait":
		if action == "wait" {
			for {
				if ok, _ := sh.running(svc.Name); !ok {
					break
				}
				select {
				case <-r.Context().Done():
					return
				case <-time.After(time.Second):
					sh.invalidate(svc.Name)
				}
			}
			cs := sh.stateOf(svc)
			writeJSON(w, 200, map[string]any{"StatusCode": cs.ExitCode, "Error": nil})
			return
		}
		w.WriteHeader(204)
	case "exec":
		sh.createExec(w, r, svc)
	case "top":
		writeJSON(w, 200, sh.top(svc))
	case "stats":
		sh.stats(w, r, svc)
	case "logs":
		sh.logs(w, r, svc)
	default:
		errJSON(w, 404, "page not found")
	}
}

func (sh *shim) createExec(w http.ResponseWriter, r *http.Request, svc *Service) {
	if ok, _ := sh.running(svc.Name); !ok {
		errJSON(w, 409, "Container "+svc.ID+" is not running")
		return
	}
	var body struct {
		AttachStdin, AttachStdout, AttachStderr, Tty, Privileged bool
		Cmd                                                      []string
		User, WorkingDir                                         string
		Env                                                      []string
	}
	json.NewDecoder(r.Body).Decode(&body)
	if len(body.Cmd) == 0 {
		errJSON(w, 400, "No exec command specified")
		return
	}
	id := shortHash(fmt.Sprintf("%s%d%d", svc.ID, time.Now().UnixNano(), os.Getpid()), 64)
	e := &execInst{ID: id, Svc: svc.Name, Cmd: body.Cmd, User: body.User, WorkingDir: body.WorkingDir, Env: body.Env,
		Tty: body.Tty, Privileged: body.Privileged, AttachStdin: body.AttachStdin, AttachStdout: body.AttachStdout,
		AttachStderr: body.AttachStderr, created: time.Now()}
	sh.mu.Lock()
	sh.execs[id] = e
	sh.mu.Unlock()
	writeJSON(w, 201, map[string]string{"Id": id})
}

func (sh *shim) execRoute(w http.ResponseWriter, r *http.Request, id, action string) {
	sh.mu.Lock()
	e := sh.execs[id]
	sh.mu.Unlock()
	if e == nil {
		errJSON(w, 404, "No such exec instance: "+id)
		return
	}
	svc := sh.dp.svcIdx[e.Svc]
	switch action {
	case "json":
		sh.mu.Lock()
		var code any
		if e.ExitCode != nil {
			code = *e.ExitCode
		}
		resp := map[string]any{"ID": e.ID, "Running": e.Running, "ExitCode": code, "ProcessConfig": map[string]any{
			"tty": e.Tty, "entrypoint": e.Cmd[0], "arguments": e.Cmd[1:], "privileged": e.Privileged, "user": e.User},
			"OpenStdin": e.AttachStdin, "OpenStderr": e.AttachStderr, "OpenStdout": e.AttachStdout, "CanRemove": false,
			"ContainerID": svc.ID, "DetachKeys": "", "Pid": e.Pid}
		sh.mu.Unlock()
		writeJSON(w, 200, resp)
	case "resize":
		w.WriteHeader(200)
	case "start":
		sh.startExec(w, r, e, svc)
	default:
		errJSON(w, 404, "page not found")
	}
}

func (sh *shim) execCommand(e *execInst, svc *Service) *exec.Cmd {
	spec := map[string]any{"user": e.User, "workdir": e.WorkingDir, "env": e.Env, "tty": e.Tty, "privileged": e.Privileged, "argv": e.Cmd}
	b, _ := json.Marshal(spec)
	argv := sh.dp.be.AttachCmd(sh.dp.st.Containers[svc.Name], []string{"/.lucy/init", "exec", "--spec", base64.StdEncoding.EncodeToString(b)})
	return exec.Command(argv[0], argv[1:]...)
}

func (sh *shim) finishExec(e *execInst, err error) {
	code := 0
	if err != nil {
		code = 126
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
	}
	sh.mu.Lock()
	e.Running = false
	e.ExitCode = &code
	sh.mu.Unlock()
}

func (sh *shim) startExec(w http.ResponseWriter, r *http.Request, e *execInst, svc *Service) {
	var body struct{ Detach, Tty bool }
	json.NewDecoder(r.Body).Decode(&body)
	sh.mu.Lock()
	if e.Running || e.ExitCode != nil {
		sh.mu.Unlock()
		errJSON(w, 409, "exec "+e.ID+" has already been started")
		return
	}
	e.Running = true
	sh.mu.Unlock()
	cmd := sh.execCommand(e, svc)
	if body.Detach {
		devnull, _ := os.Open(os.DevNull)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = devnull, devnull, devnull
		if err := cmd.Start(); err != nil {
			sh.finishExec(e, err)
			errJSON(w, 500, err.Error())
			return
		}
		e.Pid = cmd.Process.Pid
		go func() { sh.finishExec(e, cmd.Wait()); devnull.Close() }()
		w.WriteHeader(200)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		errJSON(w, 500, "hijack not supported")
		return
	}
	conn, bufrw, err := hj.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	ctype := "application/vnd.docker.raw-stream"
	if !e.Tty {
		ctype = "application/vnd.docker.multiplexed-stream"
	}
	if r.Header.Get("Upgrade") != "" {
		fmt.Fprintf(bufrw, "HTTP/1.1 101 UPGRADED\r\nContent-Type: %s\r\nConnection: Upgrade\r\nUpgrade: tcp\r\nApi-Version: %s\r\n\r\n", ctype, shimAPIVersion)
	} else {
		fmt.Fprintf(bufrw, "HTTP/1.1 200 OK\r\nContent-Type: %s\r\nApi-Version: %s\r\n\r\n", ctype, shimAPIVersion)
	}
	bufrw.Flush()
	var wmu sync.Mutex
	frame := func(stream byte) io.Writer {
		return writerFunc(func(p []byte) (int, error) {
			wmu.Lock()
			defer wmu.Unlock()
			if e.Tty {
				return conn.Write(p)
			}
			hdr := make([]byte, 8)
			hdr[0] = stream
			binary.BigEndian.PutUint32(hdr[4:], uint32(len(p)))
			if _, err := conn.Write(hdr); err != nil {
				return 0, err
			}
			return conn.Write(p)
		})
	}
	if e.AttachStdin {
		stdin, _ := cmd.StdinPipe()
		go func() {
			io.Copy(stdin, bufrw.Reader)
			stdin.Close()
		}()
	} else {
		devnull, _ := os.Open(os.DevNull)
		defer devnull.Close()
		cmd.Stdin = devnull
	}
	if e.AttachStdout || e.Tty {
		cmd.Stdout = frame(1)
	} else {
		cmd.Stdout = io.Discard
	}
	if e.AttachStderr {
		cmd.Stderr = frame(2)
		if e.Tty {
			cmd.Stderr = frame(1)
		}
	} else {
		cmd.Stderr = io.Discard
	}
	if err := cmd.Start(); err != nil {
		sh.finishExec(e, err)
		frame(2).Write([]byte(err.Error() + "\n"))
		return
	}
	e.Pid = cmd.Process.Pid
	err = cmd.Wait()
	sh.finishExec(e, err)
	if tc, ok := conn.(interface{ CloseWrite() error }); ok {
		tc.CloseWrite()
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// ---------------------------------------------------------------------------
// cgroup helpers for top / stats
// ---------------------------------------------------------------------------

func (sh *shim) cgroupDir(svc *Service) (string, int) {
	_, pid := sh.running(svc.Name)
	if pid <= 0 {
		return "", 0
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		return "", pid
	}
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "0::") {
			p := strings.TrimPrefix(l, "0::")
			if filepath.Base(p) == "ns" {
				p = filepath.Dir(p)
			}
			return filepath.Join("/sys/fs/cgroup", p), pid
		}
	}
	return "", pid
}

func cgroupPids(dir string) []int {
	var out []int
	filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || info.Name() != "cgroup.procs" {
			return nil
		}
		b, _ := os.ReadFile(p)
		for _, l := range strings.Fields(string(b)) {
			if n, err := strconv.Atoi(l); err == nil {
				out = append(out, n)
			}
		}
		return nil
	})
	sort.Ints(out)
	return out
}

func (sh *shim) top(svc *Service) map[string]any {
	dir, _ := sh.cgroupDir(svc)
	titles := []string{"UID", "PID", "PPID", "C", "STIME", "TTY", "TIME", "CMD"}
	procs := [][]string{}
	if dir == "" {
		return map[string]any{"Titles": titles, "Processes": procs}
	}
	for _, pid := range cgroupPids(dir) {
		stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			continue
		}
		s := string(stat)
		f := strings.Fields(s[strings.LastIndex(s, ")")+2:])
		ppid := "0"
		var cpu int64
		if len(f) > 13 {
			ppid = f[1]
			u, _ := strconv.ParseInt(f[11], 10, 64)
			st, _ := strconv.ParseInt(f[12], 10, 64)
			cpu = (u + st) / 100
		}
		cmd, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		c := strings.TrimSpace(strings.ReplaceAll(string(cmd), "\x00", " "))
		if c == "" {
			c = "[" + s[strings.Index(s, "(")+1:strings.LastIndex(s, ")")] + "]"
		}
		uid := "0"
		if st, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid)); err == nil {
			for _, l := range strings.Split(string(st), "\n") {
				if strings.HasPrefix(l, "Uid:") {
					if ff := strings.Fields(l); len(ff) > 1 {
						uid = ff[1]
					}
				}
			}
		}
		procs = append(procs, []string{uid, strconv.Itoa(pid), ppid, "0", "", "?",
			fmt.Sprintf("%02d:%02d:%02d", cpu/3600, (cpu/60)%60, cpu%60), c})
	}
	return map[string]any{"Titles": titles, "Processes": procs}
}

func readKV(path string) map[string]uint64 {
	out := map[string]uint64{}
	b, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) == 2 {
			n, _ := strconv.ParseUint(f[1], 10, 64)
			out[f[0]] = n
		}
	}
	return out
}

func readUint(path string) uint64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n, _ := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
	return n
}

func systemCPUns() uint64 {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0
	}
	l := strings.SplitN(string(b), "\n", 2)[0]
	var total uint64
	for _, f := range strings.Fields(l)[1:] {
		n, _ := strconv.ParseUint(f, 10, 64)
		total += n
	}
	return total * 1e7 // jiffies (USER_HZ=100) -> ns
}

func (sh *shim) sample(svc *Service) map[string]any {
	dir, pid := sh.cgroupDir(svc)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	ncpu := runtime.NumCPU()
	cpu := readKV(filepath.Join(dir, "cpu.stat"))
	mem := readKV(filepath.Join(dir, "memory.stat"))
	limit := readUint(filepath.Join(dir, "memory.max"))
	if limit == 0 {
		limit = uint64(sh.dp.memDefault()) << 20
	}
	networks := map[string]any{}
	if pid > 0 {
		if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/net/dev", pid)); err == nil {
			for _, l := range strings.Split(string(b), "\n")[2:] {
				i := strings.Index(l, ":")
				if i < 0 {
					continue
				}
				name := strings.TrimSpace(l[:i])
				if name == "lo" {
					continue
				}
				f := strings.Fields(l[i+1:])
				if len(f) < 16 {
					continue
				}
				n := func(k int) uint64 { v, _ := strconv.ParseUint(f[k], 10, 64); return v }
				networks[name] = map[string]uint64{"rx_bytes": n(0), "rx_packets": n(1), "rx_errors": n(2), "rx_dropped": n(3),
					"tx_bytes": n(8), "tx_packets": n(9), "tx_errors": n(10), "tx_dropped": n(11)}
			}
		}
	}
	var ioRecs []map[string]any
	if b, err := os.ReadFile(filepath.Join(dir, "io.stat")); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			f := strings.Fields(l)
			if len(f) < 2 {
				continue
			}
			mm := strings.SplitN(f[0], ":", 2)
			if len(mm) != 2 {
				continue
			}
			maj, _ := strconv.Atoi(mm[0])
			min, _ := strconv.Atoi(mm[1])
			for _, kv := range f[1:] {
				p := strings.SplitN(kv, "=", 2)
				if len(p) != 2 {
					continue
				}
				v, _ := strconv.ParseUint(p[1], 10, 64)
				op := map[string]string{"rbytes": "read", "wbytes": "write"}[p[0]]
				if op != "" {
					ioRecs = append(ioRecs, map[string]any{"major": maj, "minor": min, "op": op, "value": v})
				}
			}
		}
	}
	return map[string]any{
		"read": now, "preread": "0001-01-01T00:00:00Z", "name": "/" + svc.ContainerName, "id": svc.ID,
		"pids_stats": map[string]uint64{"current": readUint(filepath.Join(dir, "pids.current"))},
		"cpu_stats": map[string]any{
			"cpu_usage": map[string]uint64{"total_usage": cpu["usage_usec"] * 1000, "usage_in_kernelmode": cpu["system_usec"] * 1000,
				"usage_in_usermode": cpu["user_usec"] * 1000},
			"system_cpu_usage": systemCPUns(), "online_cpus": ncpu,
			"throttling_data":  map[string]uint64{"periods": cpu["nr_periods"], "throttled_periods": cpu["nr_throttled"], "throttled_time": cpu["throttled_usec"] * 1000},
		},
		"memory_stats": map[string]any{"usage": readUint(filepath.Join(dir, "memory.current")), "limit": limit, "stats": mem},
		"blkio_stats":  map[string]any{"io_service_bytes_recursive": ioRecs},
		"networks":     networks,
	}
}

func (sh *shim) stats(w http.ResponseWriter, r *http.Request, svc *Service) {
	q := r.URL.Query()
	stream := !(q.Get("stream") == "0" || q.Get("stream") == "false" || q.Get("stream") == "False")
	oneShot := q.Get("one-shot") == "1" || q.Get("one-shot") == "true"
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	enc := json.NewEncoder(w)
	sh.mu.Lock()
	prev := sh.prevCPU[svc.ID]
	sh.mu.Unlock()
	if prev == nil && !oneShot {
		prev = sh.sample(svc)
		time.Sleep(time.Second)
	}
	for {
		cur := sh.sample(svc)
		if prev != nil {
			cur["precpu_stats"] = prev["cpu_stats"]
			cur["preread"] = prev["read"]
		} else {
			cur["precpu_stats"] = map[string]any{"cpu_usage": map[string]uint64{"total_usage": 0}, "system_cpu_usage": 0, "online_cpus": 0}
		}
		sh.mu.Lock()
		sh.prevCPU[svc.ID] = cur
		sh.mu.Unlock()
		if err := enc.Encode(cur); err != nil || !stream {
			return
		}
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		prev = cur
		select {
		case <-r.Context().Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func (sh *shim) logs(w http.ResponseWriter, r *http.Request, svc *Service) {
	q := r.URL.Query()
	truthy := func(k string) bool { v := q.Get(k); return v == "1" || v == "true" || v == "True" }
	wantOut, wantErr := truthy("stdout"), truthy("stderr")
	if !wantOut && !wantErr {
		wantOut, wantErr = true, true
	}
	tail := -1
	if t := q.Get("tail"); t != "" && t != "all" {
		tail, _ = strconv.Atoi(t)
	}
	ts := truthy("timestamps")
	var since time.Time
	if s := q.Get("since"); s != "" {
		if f, err := strconv.ParseFloat(s, 64); err == nil && f > 0 {
			since = time.Unix(int64(f), 0)
		}
	}
	w.Header().Set("Content-Type", "application/vnd.docker.multiplexed-stream")
	if svc.Tty {
		w.Header().Set("Content-Type", "application/vnd.docker.raw-stream")
	}
	w.WriteHeader(200)
	emit := func(l logRec) {
		if (l.Stream == "stdout" && !wantOut) || (l.Stream == "stderr" && !wantErr) {
			return
		}
		if !since.IsZero() {
			if t, err := time.Parse(time.RFC3339Nano, l.Time); err == nil && t.Before(since) {
				return
			}
		}
		data := l.Log
		if ts {
			data = l.Time + " " + data
		}
		if svc.Tty {
			w.Write([]byte(data))
			return
		}
		hdr := make([]byte, 8)
		hdr[0] = 1
		if l.Stream == "stderr" {
			hdr[0] = 2
		}
		binary.BigEndian.PutUint32(hdr[4:], uint32(len(data)))
		w.Write(hdr)
		w.Write([]byte(data))
	}
	path := filepath.Join(sh.dp.ctDir(svc.Name), "container.log")
	for _, l := range readLogLines(path, tail) {
		emit(l)
	}
	if !truthy("follow") {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	f.Seek(0, io.SeekEnd)
	br := bufio.NewReader(f)
	for {
		line, err := br.ReadBytes('\n')
		if err == nil {
			var l logRec
			if json.Unmarshal(line, &l) == nil {
				emit(l)
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
			}
			continue
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(300 * time.Millisecond):
		}
	}
}

func (sh *shim) networks() []map[string]any {
	var out []map[string]any
	for _, n := range sh.dp.m.Networks {
		cfg := []map[string]string{{"Subnet": n.Subnet, "Gateway": n.Gateway}}
		if n.IPv6 && n.Subnet6 != "" {
			cfg = append(cfg, map[string]string{"Subnet": n.Subnet6, "Gateway": n.Gateway6})
		}
		ctrs := map[string]any{}
		for _, name := range sh.dp.m.Order {
			svc := sh.dp.svcIdx[name]
			for _, na := range svc.Networks {
				if na.Network == n.Name {
					ctrs[svc.ID] = map[string]any{"Name": svc.ContainerName, "MacAddress": na.MAC,
						"IPv4Address": fmt.Sprintf("%s/%d", na.IPv4, prefixLen(n.Subnet)), "IPv6Address": na.IPv6}
				}
			}
		}
		out = append(out, map[string]any{"Name": n.FullName, "Id": n.ID, "Created": "2026-01-01T00:00:00Z", "Scope": "local",
			"Driver": "bridge", "EnableIPv6": n.IPv6, "IPAM": map[string]any{"Driver": "default", "Config": cfg},
			"Internal": n.Internal, "Attachable": false, "Ingress": false, "Containers": ctrs,
			"Options": map[string]string{"com.docker.network.bridge.name": n.Bridge}, "Labels": n.Labels})
	}
	return out
}

func (sh *shim) images() []map[string]any {
	var out []map[string]any
	for _, img := range sh.dp.m.Images {
		out = append(out, map[string]any{"Id": img.ID, "RepoTags": []string{img.Ref}, "RepoDigests": []string{},
			"Created": time.Now().Unix(), "Size": img.Size, "Labels": img.Labels, "Containers": -1, "SharedSize": -1, "ParentId": ""})
	}
	return out
}

// exposedKeys returns "port/proto" for every exposed port (image EXPOSE,
// compose expose) - ranges are expanded.
func exposedKeys(svc *Service) []string {
	var out []string
	for _, e := range svc.Expose {
		proto := "tcp"
		if i := strings.Index(e, "/"); i >= 0 {
			e, proto = e[:i], e[i+1:]
		}
		if a, b, ok := strings.Cut(e, "-"); ok {
			x, err1 := strconv.Atoi(a)
			y, err2 := strconv.Atoi(b)
			if err1 == nil && err2 == nil && y >= x && y-x < 1000 {
				for p := x; p <= y; p++ {
					out = append(out, fmt.Sprintf("%d/%s", p, proto))
				}
			}
			continue
		}
		if _, err := strconv.Atoi(e); err == nil {
			out = append(out, e+"/"+proto)
		}
	}
	return out
}

// events streams container lifecycle events (start/die/stop/health_status)
// derived from state changes, like `docker events`. Traefik and others rely
// on them to notice containers that start after they do.
func (sh *shim) events(w http.ResponseWriter, r *http.Request) {
	f := parseFilters(r.URL.Query().Get("filters"))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	fl, _ := w.(http.Flusher)
	if fl != nil {
		fl.Flush()
	}
	enc := json.NewEncoder(w)
	want := func(svc *Service, action string) bool {
		if t, ok := f["type"]; ok && !contains(t, "container") {
			return false
		}
		if ev, ok := f["event"]; ok {
			base := action
			if i := strings.Index(base, ":"); i >= 0 {
				base = base[:i]
			}
			if !contains(ev, action) && !contains(ev, base) {
				return false
			}
		}
		fc := map[string][]string{}
		for _, k := range []string{"label", "container", "name", "id"} {
			if v, ok := f[k]; ok {
				if k == "container" {
					k = "name"
				}
				fc[k] = v
			}
		}
		return sh.matches(svc, fc, cstate{})
	}
	emit := func(svc *Service, action string) {
		if !want(svc, action) {
			return
		}
		now := time.Now()
		attrs := map[string]string{"name": svc.ContainerName, "image": svc.ImageRef}
		for k, v := range svc.Labels {
			attrs[k] = v
		}
		status := action
		enc.Encode(map[string]any{
			"status": status, "id": svc.ID, "from": svc.ImageRef, "Type": "container", "Action": action,
			"Actor": map[string]any{"ID": svc.ID, "Attributes": attrs}, "scope": "local",
			"time": now.Unix(), "timeNano": now.UnixNano(),
		})
		if fl != nil {
			fl.Flush()
		}
	}
	type snap struct{ status, health string }
	last := map[string]snap{}
	take := func() map[string]snap {
		cur := map[string]snap{}
		for _, name := range sh.dp.m.Order {
			svc := sh.dp.svcIdx[name]
			sh.invalidate(name)
			cs := sh.stateOf(svc)
			h := ""
			if cs.Health != nil {
				h = cs.Health.Status
			}
			cur[name] = snap{cs.Status, h}
		}
		return cur
	}
	last = take()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(time.Second):
		}
		cur := take()
		for _, name := range sh.dp.m.Order {
			svc := sh.dp.svcIdx[name]
			a, b := last[name], cur[name]
			if a.status != b.status {
				switch {
				case b.status == "running":
					emit(svc, "start")
				case a.status == "running" || a.status == "restarting":
					emit(svc, "die")
					if b.status != "restarting" {
						emit(svc, "stop")
					}
				}
			}
			if b.health != "" && a.health != b.health && b.health != "starting" {
				emit(svc, "health_status: "+b.health)
			}
		}
		last = cur
	}
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}
