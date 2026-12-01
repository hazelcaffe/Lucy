package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"golang.org/x/sys/unix"
)

type deployment struct {
	*deployer
}

func openDeployment(project string) (*deployment, error) {
	root := filepath.Join(lucyRoot, project)
	var st DeployState
	if err := readJSON(filepath.Join(root, "deploy.json"), &st); err != nil {
		return nil, fmt.Errorf("project %q is not deployed on this host (%v)", project, err)
	}
	m, err := loadManifest(root)
	if err != nil {
		return nil, err
	}
	d := &deployer{m: m, root: root, st: &st, be: newBackend(st.Backend), svcIdx: map[string]*Service{}}
	for i := range m.Services {
		d.svcIdx[m.Services[i].Name] = &m.Services[i]
	}
	return &deployment{d}, nil
}

// projectArg resolves the project from args or, if only one is deployed, implicitly.
func projectArg(args []string) (string, []string) {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		if fileExists(filepath.Join(lucyRoot, args[0], "deploy.json")) {
			return args[0], args[1:]
		}
	}
	ents, _ := os.ReadDir(lucyRoot)
	var found []string
	for _, e := range ents {
		if fileExists(filepath.Join(lucyRoot, e.Name(), "deploy.json")) {
			found = append(found, e.Name())
		}
	}
	if len(found) == 1 {
		return found[0], args
	}
	if len(args) > 0 {
		fatalf("project %q is not deployed here (deployed: %s)", args[0], strings.Join(found, ", "))
	}
	fatalf("specify a project (deployed: %s)", strings.Join(found, ", "))
	return "", nil
}

func (dp *deployment) readState(svc string) *RunState {
	var s RunState
	if err := readJSON(filepath.Join(dp.stateDir(svc), "state.json"), &s); err != nil {
		return nil
	}
	return &s
}

func (dp *deployment) clearState(svc string) {
	os.Remove(filepath.Join(dp.stateDir(svc), "state.json"))
}

func (dp *deployment) up(wait bool) {
	if dp.be.Name() == "native" {
		run("systemctl", "start", "lucy-"+sanitizeHostname(dp.m.Project)+"-net.service")
		defer run("systemctl", "start", "--no-block", "lucy-"+sanitizeHostname(dp.m.Project)+".target")
	}
	if dp.be.Name() == "lxc" || dp.be.Name() == "native" {
		if err := bringUpBridges(dp.m); err != nil {
			fmt.Println("    warning: bridges:", err)
		}
		if out, err := runOut("sh", filepath.Join(dp.root, "router.sh")); err != nil {
			fmt.Println("    warning: router script:", err, out)
		}
		writeJSONAtomic(filepath.Join(dp.stateDir("_router"), "state.json"), &RunState{Status: "running", BootID: bootID(), StartedAt: nowRFC()})
	}
	if needsShim(dp.m) {
		run("systemctl", "start", "lucy-shim-"+dp.m.Project+".service")
	}
	if dp.st.Router != nil {
		step("starting router (CT %s)", dp.st.Router.LXCName)
		if ok, _ := dp.be.Running(dp.st.Router); !ok {
			dp.clearState("_router")
		}
		if err := dp.be.Start(dp.st.Router); err != nil {
			fmt.Println("    error:", err)
		}
		waitFor(90*time.Second, func() bool {
			s := dp.readState("_router")
			return s != nil && s.Status == "running"
		})
		if dp.st.LanIP == "" || dp.st.Options.LanIP == "dhcp" {
			if ip := dp.routerLanIP(); ip != "" {
				dp.st.LanIP = ip
				writeJSONAtomic(filepath.Join(dp.root, "deploy.json"), dp.st)
			}
		}
	}
	for _, name := range dp.m.Order {
		ct := dp.st.Containers[name]
		if ct == nil {
			continue
		}
		if ok, _ := dp.be.Running(ct); ok {
			continue
		}
		dp.clearState(name)
		step("starting %s (%s)", dp.svcIdx[name].ContainerName, ct.LXCName)
		if err := dp.be.Start(ct); err != nil {
			fmt.Printf("    error starting %s: %v\n", name, err)
		}
	}
	if !wait {
		return
	}
	step("waiting for services to come up")
	deadline := time.Now().Add(15 * time.Minute)
	began := time.Now()
	lastMsg := ""
	failed := map[string]bool{}
	noted := map[string]bool{}
	for time.Now().Before(deadline) {
		var pending []string
		for _, name := range dp.m.Order {
			svc := dp.svcIdx[name]
			if failed[name] {
				continue
			}
			s := dp.readState(name)
			if s == nil && time.Since(began) > 90*time.Second {
				if ok, _ := dp.be.Running(dp.st.Containers[name]); !ok {
					fmt.Printf("    error: %s did not start (see: lucy-rt logs %s %s)\n", name, dp.m.Project, name)
					failed[name] = true
					continue
				}
			}
			ready := false
			if s != nil && s.RestartCount >= 5 && (s.Status == "restarting" || s.Status == "running") && time.Since(began) > 30*time.Second {
				fmt.Printf("    error: %s keeps crashing (%d restarts, last exit code %d); see: lucy-rt logs %s %s\n", name, s.RestartCount, s.ExitCode, dp.m.Project, name)
				failed[name] = true
				continue
			}
			if s != nil {
				switch s.Status {
				case "running":
					ready = s.Health == nil || s.Health.Status == "healthy" || s.Health.Status == "unhealthy"
				case "exited":
					// init only records "exited" once it has given up restarting
					ready = true
					if s.ExitCode != 0 && !noted[name] {
						fmt.Printf("    note: %s exited with code %d (restart policy %q)\n", name, s.ExitCode, svc.Restart)
						noted[name] = true
					}
				}
			}
			if !ready {
				pending = append(pending, name)
			}
		}
		if len(pending) == 0 {
			if len(failed) > 0 {
				fmt.Printf("    warning: %d service(s) failed to start\n", len(failed))
				return
			}
			step("all %d services are up", len(dp.m.Order))
			return
		}
		msg := strings.Join(pending, ", ")
		if msg != lastMsg {
			fmt.Printf("    waiting for: %s\n", msg)
			lastMsg = msg
		}
		time.Sleep(2 * time.Second)
	}
	fmt.Println("    warning: some services did not become ready in time; see 'lucy-rt status' and 'lucy-rt logs <service>'")
}

func (dp *deployment) routerLanIP() string {
	if dp.st.Router == nil {
		return ""
	}
	out, err := runOut(dp.be.AttachCmd(dp.st.Router, []string{"ip", "-4", "-o", "addr", "show", "dev", "eth0"})[0],
		dp.be.AttachCmd(dp.st.Router, []string{"ip", "-4", "-o", "addr", "show", "dev", "eth0"})[1:]...)
	if err != nil {
		return ""
	}
	f := strings.Fields(out)
	for i := range f {
		if f[i] == "inet" && i+1 < len(f) {
			return strings.Split(f[i+1], "/")[0]
		}
	}
	return ""
}

func (dp *deployment) down() {
	for i := len(dp.m.Order) - 1; i >= 0; i-- {
		name := dp.m.Order[i]
		ct := dp.st.Containers[name]
		if ct == nil {
			continue
		}
		if ok, _ := dp.be.Running(ct); !ok {
			continue
		}
		svc := dp.svcIdx[name]
		to := int(svc.StopGrace) + 5
		if svc.StopGrace <= 0 {
			to = 15
		}
		step("stopping %s", svc.ContainerName)
		if err := dp.be.Stop(ct, to); err != nil {
			fmt.Println("    warning:", err)
		}
	}
	if dp.st.Router != nil {
		step("stopping router")
		dp.be.Stop(dp.st.Router, 10)
	}
}

// teardown removes containers, router, networks, units. purge also removes
// volumes and bind data.
func (dp *deployment) teardown(purge bool) {
	for i := len(dp.m.Order) - 1; i >= 0; i-- {
		name := dp.m.Order[i]
		if ct := dp.st.Containers[name]; ct != nil {
			step("removing %s (%s)", name, ct.LXCName)
			dp.be.Destroy(ct)
		}
	}
	if dp.st.Router != nil {
		step("removing router (%s)", dp.st.Router.LXCName)
		dp.be.Destroy(dp.st.Router)
	}
	dp.be.Uninstall(dp.deployer)
	dp.be.RemoveNetworks(dp.deployer)
	if dp.be.Name() == "lxc" || dp.be.Name() == "native" {
		dp.removeLXCRules()
	}
	for _, f := range []string{"deploy.json"} {
		os.Remove(filepath.Join(dp.root, f))
	}
	os.RemoveAll(filepath.Join(dp.root, "state"))
	os.RemoveAll(filepath.Join(dp.root, "ct"))
	ents, _ := os.ReadDir(filepath.Join(dp.root, "netns"))
	for _, e := range ents {
		unix.Unmount(filepath.Join(dp.root, "netns", e.Name()), unix.MNT_DETACH)
	}
	os.RemoveAll(filepath.Join(dp.root, "netns"))
	if purge {
		step("purging %s (volumes, data, images)", dp.root)
		os.RemoveAll(dp.root)
	}
}

func (dp *deployment) removeLXCRules() {
	p := "DKR_" + strings.ToUpper(shortHash(dp.m.Project, 6))
	for _, ipt := range []string{"iptables", "ip6tables"} {
		run(ipt, "-w", "-t", "nat", "-D", "PREROUTING", "-m", "addrtype", "--dst-type", "LOCAL", "-j", p+"_PRE")
		run(ipt, "-w", "-t", "nat", "-D", "OUTPUT", "-m", "addrtype", "--dst-type", "LOCAL", "-j", p+"_OUT")
		run(ipt, "-w", "-t", "nat", "-D", "POSTROUTING", "-j", p+"_POST")
		run(ipt, "-w", "-D", "FORWARD", "-j", p+"_FWD")
		for _, c := range []string{"_PRE", "_OUT", "_POST"} {
			run(ipt, "-w", "-t", "nat", "-F", p+c)
			run(ipt, "-w", "-t", "nat", "-X", p+c)
		}
		run(ipt, "-w", "-F", p+"_FWD")
		run(ipt, "-w", "-X", p+"_FWD")
	}
}

func (dp *deployment) printStatus() {
	tw := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "SERVICE\tLXC\tSTATE\tHEALTH\tIP\tPORTS\tUPTIME")
	if dp.st.Router != nil {
		ok, _ := dp.be.Running(dp.st.Router)
		s := "stopped"
		if ok {
			s = "running"
		}
		fmt.Fprintf(tw, "(router)\t%s\t%s\t\t%s\t\t\n", dp.st.Router.LXCName, s, dp.st.LanIP)
	}
	for _, name := range dp.m.Order {
		svc := dp.svcIdx[name]
		ct := dp.st.Containers[name]
		if ct == nil {
			continue
		}
		running, _ := dp.be.Running(ct)
		st := dp.readState(name)
		state, health, up := "stopped", "", ""
		if running {
			state = "running"
			if st != nil {
				state = st.Status
				if st.Status == "exited" {
					state = fmt.Sprintf("exited(%d)", st.ExitCode)
				}
				if st.Health != nil {
					health = st.Health.Status
				}
				if t, err := time.Parse(time.RFC3339Nano, st.StartedAt); err == nil && st.Status == "running" {
					up = time.Since(t).Round(time.Second).String()
				}
			}
		} else if st != nil && st.Status == "exited" {
			state = fmt.Sprintf("exited(%d)", st.ExitCode)
		}
		ip := ""
		for _, na := range dp.effectiveNets(svc) {
			if na.IPv4 != "" {
				ip = na.IPv4
				break
			}
		}
		if svc.NetworkMode == "host" {
			ip = "host"
		}
		var ports []string
		for _, p := range svc.Ports {
			if p.Published == 0 {
				continue
			}
			hip := p.HostIP
			if hip == "" {
				hip = "*"
			}
			ports = append(ports, fmt.Sprintf("%s:%d->%d/%s", hip, p.Published, p.Target, p.Protocol))
		}
		pstr := strings.Join(ports, ",")
		if len(pstr) > 60 {
			pstr = pstr[:57] + "..."
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", name, ct.LXCName, state, health, ip, pstr, up)
	}
	tw.Flush()
}

func (dp *deployment) printAccess() {
	var ports []string
	for _, name := range dp.m.Order {
		for _, p := range dp.svcIdx[name].Ports {
			if p.Published != 0 && (p.HostIP == "" || p.HostIP == "0.0.0.0" || p.HostIP == "::") {
				ports = append(ports, fmt.Sprintf("%d/%s", p.Published, p.Protocol))
			}
		}
	}
	if len(ports) == 0 {
		return
	}
	where := dp.st.LanIP
	if where == "" {
		where = "<host-ip>"
	}
	if dp.st.Router != nil {
		fmt.Printf("\nPublished ports are reachable on the router address %s: %s\n", where, strings.Join(ports, " "))
	} else {
		fmt.Printf("\nPublished ports are reachable on this host (%s): %s\n", where, strings.Join(ports, " "))
	}
}

func (dp *deployment) ctFor(name string) (*Service, *DeployCT) {
	if name == "router" || name == "_router" {
		return &Service{Name: "_router", ContainerName: "router"}, dp.st.Router
	}
	if svc := dp.svcIdx[name]; svc != nil {
		return svc, dp.st.Containers[name]
	}
	for n, svc := range dp.svcIdx {
		if svc.ContainerName == name || strings.HasPrefix(svc.ID, name) {
			return svc, dp.st.Containers[n]
		}
	}
	fatalf("no service %q in project %s", name, dp.m.Project)
	return nil, nil
}

// ---------------------------------------------------------------------------
// CLI subcommands operating on a deployment
// ---------------------------------------------------------------------------

func cmdStatus(args []string) {
	p, _ := projectArg(args)
	dp, err := openDeployment(p)
	if err != nil {
		fatalf("%v", err)
	}
	fmt.Printf("project %s (backend %s, root %s)\n", p, dp.st.Backend, dp.root)
	dp.printStatus()
	dp.printAccess()
}

func cmdUp(args []string) {
	p, _ := projectArg(args)
	dp, err := openDeployment(p)
	if err != nil {
		fatalf("%v", err)
	}
	dp.up(dp.be.Name() != "lxc" || os.Getenv("INVOCATION_ID") == "")
}

func cmdDown(args []string) {
	p, _ := projectArg(args)
	dp, err := openDeployment(p)
	if err != nil {
		fatalf("%v", err)
	}
	dp.down()
}

func cmdDestroy(args []string) {
	purge := false
	var rest []string
	for _, a := range args {
		if a == "--purge" || a == "--volumes" {
			purge = true
		} else {
			rest = append(rest, a)
		}
	}
	p, _ := projectArg(rest)
	dp, err := openDeployment(p)
	if err != nil {
		fatalf("%v", err)
	}
	dp.down()
	dp.teardown(purge)
	if !purge {
		fmt.Printf("==> removed. Volumes and data kept in %s (use --purge to delete)\n", dp.root)
	}
}

func cmdServiceAction(action string, args []string) {
	p, rest := projectArg(args)
	dp, err := openDeployment(p)
	if err != nil {
		fatalf("%v", err)
	}
	targets := rest
	if len(targets) == 0 {
		targets = dp.m.Order
	}
	for _, t := range targets {
		svc, ct := dp.ctFor(t)
		to := int(svc.StopGrace) + 5
		if svc.StopGrace <= 0 {
			to = 15
		}
		switch action {
		case "stop":
			err = dp.be.Stop(ct, to)
		case "start":
			dp.clearState(svc.Name)
			err = dp.be.Start(ct)
		case "restart":
			dp.be.Stop(ct, to)
			dp.clearState(svc.Name)
			err = dp.be.Start(ct)
		}
		if err != nil {
			fmt.Printf("%s %s: %v\n", action, t, err)
		} else {
			fmt.Printf("%s %s: ok\n", action, t)
		}
	}
}

func cmdExec(args []string) {
	p, rest := projectArg(args)
	dp, err := openDeployment(p)
	if err != nil {
		fatalf("%v", err)
	}
	if len(rest) == 0 {
		fatalf("usage: lucy-rt exec [project] <service> [-u user] [-w dir] [-e K=V] [-t] [--] cmd...")
	}
	_, ct := dp.ctFor(rest[0])
	inner := append([]string{"/.lucy/init", "exec"}, rest[1:]...)
	argv := dp.be.AttachCmd(ct, inner)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	err = cmd.Run()
	if ee, ok := err.(*exec.ExitError); ok {
		os.Exit(ee.ExitCode())
	}
}

func cmdLogs(args []string) {
	p, rest := projectArg(args)
	dp, err := openDeployment(p)
	if err != nil {
		fatalf("%v", err)
	}
	follow, tail, ts := false, -1, false
	var svcs []string
	for i := 0; i < len(rest); i++ {
		switch rest[i] {
		case "-f", "--follow":
			follow = true
		case "-t", "--timestamps":
			ts = true
		case "-n", "--tail":
			i++
			if i < len(rest) {
				tail, _ = strconv.Atoi(rest[i])
			}
		default:
			svcs = append(svcs, rest[i])
		}
	}
	if len(svcs) == 0 {
		svcs = dp.m.Order
	}
	prefix := len(svcs) > 1
	for _, s := range svcs {
		svc, _ := dp.ctFor(s)
		path := filepath.Join(dp.ctDir(svc.Name), "container.log")
		lines := readLogLines(path, tail)
		for _, l := range lines {
			printLogLine(svc.Name, l, prefix, ts)
		}
	}
	if follow && len(svcs) == 1 {
		svc, _ := dp.ctFor(svcs[0])
		path := filepath.Join(dp.ctDir(svc.Name), "container.log")
		followLog(path, func(l logRec) { printLogLine(svc.Name, l, false, ts) })
	}
}

type logRec struct {
	Log    string `json:"log"`
	Stream string `json:"stream"`
	Time   string `json:"time"`
}

func readLogLines(path string, tail int) []logRec {
	var out []logRec
	for _, p := range []string{path + ".1", path} {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 1<<22)
		for sc.Scan() {
			var r logRec
			if json.Unmarshal(sc.Bytes(), &r) == nil {
				out = append(out, r)
			}
		}
		f.Close()
	}
	if tail >= 0 && len(out) > tail {
		out = out[len(out)-tail:]
	}
	return out
}

func printLogLine(svc string, r logRec, prefix, ts bool) {
	s := r.Log
	if ts {
		s = r.Time + " " + s
	}
	if prefix {
		s = svc + " | " + s
	}
	if !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	os.Stdout.WriteString(s)
}

func followLog(path string, fn func(logRec)) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	f.Seek(0, io.SeekEnd)
	br := bufio.NewReader(f)
	for {
		line, err := br.ReadBytes('\n')
		if err == nil {
			var r logRec
			if json.Unmarshal(line, &r) == nil {
				fn(r)
			}
			continue
		}
		time.Sleep(300 * time.Millisecond)
		if st, e := os.Stat(path); e == nil {
			if cur, _ := f.Seek(0, io.SeekCurrent); st.Size() < cur {
				f.Close()
				f, _ = os.Open(path)
				br = bufio.NewReader(f)
			}
		}
	}
}

func cmdList() {
	ents, _ := os.ReadDir(lucyRoot)
	var names []string
	for _, e := range ents {
		if fileExists(filepath.Join(lucyRoot, e.Name(), "deploy.json")) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Println(n)
	}
}

// ---------------------------------------------------------------------------
// LXC pre-start hook: bind the target container's netns to a file
// ---------------------------------------------------------------------------

func cmdHook(args []string) {
	// lucy-rt hook netns <target-lxc> <file> [lxc appended args...]
	if len(args) < 3 || args[0] != "netns" {
		fatalf("usage: hook netns <target> <file>")
	}
	target, file := args[1], args[2]
	var pid int
	ok := waitFor(120*time.Second, func() bool {
		var r bool
		r, pid = lxcInfo(target)
		return r && pid > 0
	})
	if !ok {
		fatalf("hook: target container %s is not running", target)
	}
	src := fmt.Sprintf("/proc/%d/ns/net", pid)
	self, _ := os.Executable()
	// lxc-start runs hooks under an AppArmor profile that forbids mounts;
	// let systemd (PID 1, unconfined) perform the bind.
	if _, err := exec.LookPath("systemd-run"); err == nil {
		out, err := runOut("systemd-run", "--quiet", "--wait", "--collect", "--pipe", self, "_bindns", src, file)
		if err == nil {
			return
		}
		fmt.Fprintln(os.Stderr, "hook: systemd-run:", err, out)
	}
	if err := bindNetns(src, file); err != nil {
		fatalf("hook: %v", err)
	}
}

func bindNetns(src, file string) error {
	os.MkdirAll(filepath.Dir(file), 0755)
	for i := 0; i < 10; i++ {
		if err := unix.Unmount(file, unix.MNT_DETACH); err != nil {
			break
		}
	}
	if !fileExists(file) {
		if err := os.WriteFile(file, nil, 0644); err != nil {
			return err
		}
	}
	if err := unix.Mount(src, file, "", unix.MS_BIND, ""); err != nil {
		return fmt.Errorf("bind %s -> %s: %v", src, file, err)
	}
	return nil
}

func cmdBindNS(args []string) {
	if len(args) < 2 {
		fatalf("usage: _bindns <src> <file>")
	}
	if err := bindNetns(args[0], args[1]); err != nil {
		fatalf("%v", err)
	}
}

var _ = syscall.SIGTERM
