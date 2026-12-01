package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

type pctBackend struct {
	storageType string
	nextVMID    int
}

func (b *pctBackend) Name() string { return "pct" }

func (b *pctBackend) PrepareHost(d *deployer) error {
	// netfilter pieces the router / host-network services need
	for _, m := range []string{"nf_tables", "nft_chain_nat", "nft_compat", "nf_nat", "nf_conntrack", "xt_addrtype",
		"xt_conntrack", "xt_MASQUERADE", "xt_nat", "iptable_nat", "iptable_filter", "ip6table_nat", "ip6table_filter",
		"br_netfilter", "veth", "bridge"} {
		run("modprobe", m)
	}
	// br_netfilter would push bridged traffic through the host firewall; keep docker-like L2 behaviour
	os.WriteFile("/proc/sys/net/bridge/bridge-nf-call-iptables", []byte("0"), 0644)
	os.WriteFile("/proc/sys/net/bridge/bridge-nf-call-ip6tables", []byte("0"), 0644)

	b.storageType = storageType(d.st.Options.Storage)
	if b.storageType == "" {
		return fmt.Errorf("storage %q not found in /etc/pve/storage.cfg", d.st.Options.Storage)
	}
	need := len(d.m.Services) + 1
	base := d.st.Options.VMIDBase
	used := usedVMIDs()
	if base == 0 {
		for base = 9000; base < 999000; base += 10 {
			ok := true
			for i := 0; i < need; i++ {
				if used[base+i] {
					ok = false
					break
				}
			}
			if ok {
				break
			}
		}
	} else {
		for i := 0; i < need; i++ {
			if used[base+i] {
				return fmt.Errorf("VMID %d is already in use (need %d free ids from %d)", base+i, need, base)
			}
		}
	}
	b.nextVMID = base
	d.st.Options.VMIDBase = base
	fmt.Printf("    using VMIDs %d-%d on storage %s (%s)\n", base, base+need-1, d.st.Options.Storage, b.storageType)
	return nil
}

func storageType(name string) string {
	b, err := os.ReadFile("/etc/pve/storage.cfg")
	if err != nil {
		return ""
	}
	re := regexp.MustCompile(`(?m)^(\w+):\s*(\S+)\s*$`)
	for _, m := range re.FindAllStringSubmatch(string(b), -1) {
		if m[2] == name {
			return m[1]
		}
	}
	return ""
}

func usedVMIDs() map[int]bool {
	used := map[int]bool{}
	out, err := runOut("pvesh", "get", "/cluster/resources", "--type", "vm", "--output-format", "json")
	if err == nil {
		var res []struct {
			VMID int `json:"vmid"`
		}
		if json.Unmarshal([]byte(out), &res) == nil {
			for _, r := range res {
				used[r.VMID] = true
			}
		}
	}
	for _, g := range []string{"/etc/pve/nodes/*/lxc/*.conf", "/etc/pve/nodes/*/qemu-server/*.conf"} {
		files, _ := filepath.Glob(g)
		for _, f := range files {
			if n, err := strconv.Atoi(strings.TrimSuffix(filepath.Base(f), ".conf")); err == nil {
				used[n] = true
			}
		}
	}
	return used
}

func (b *pctBackend) allocVMID() int {
	id := b.nextVMID
	b.nextVMID++
	return id
}

func (b *pctBackend) rootfsArg(d *deployer, imgSize int64) string {
	switch b.storageType {
	case "dir", "zfspool", "btrfs":
		return d.st.Options.Storage + ":0"
	}
	gb := int(math.Ceil(float64(imgSize)*1.5/float64(1<<30))) + 4
	return fmt.Sprintf("%s:%d", d.st.Options.Storage, gb)
}

func netFile(project string) string {
	return "/etc/network/interfaces.d/lucy-" + project
}

func (b *pctBackend) EnsureNetworks(d *deployer) error {
	var sb strings.Builder
	fmt.Fprintf(&sb, "# managed by lucy for project %s - do not edit\n", d.m.Project)
	for _, n := range d.m.Networks {
		if fileExists("/sys/class/net/" + n.Bridge) {
			owned := false
			if bb, err := os.ReadFile(netFile(d.m.Project)); err == nil && strings.Contains(string(bb), "iface "+n.Bridge+" ") {
				owned = true
			}
			if !owned {
				return fmt.Errorf("bridge %s already exists on this host and is not managed by this project", n.Bridge)
			}
		}
		fmt.Fprintf(&sb, "\nauto %s\niface %s inet manual\n\tbridge-ports none\n\tbridge-stp off\n\tbridge-fd 0\n", n.Bridge, n.Bridge)
		if n.MTU > 0 {
			fmt.Fprintf(&sb, "\tmtu %d\n", n.MTU)
		}
	}
	if err := os.WriteFile(netFile(d.m.Project), []byte(sb.String()), 0644); err != nil {
		return err
	}
	for _, n := range d.m.Networks {
		if fileExists("/sys/class/net/" + n.Bridge) {
			continue
		}
		if err := run("ifup", n.Bridge); err != nil {
			if err2 := run("ip", "link", "add", n.Bridge, "type", "bridge"); err2 != nil {
				return fmt.Errorf("create bridge %s: %v / %v", n.Bridge, err, err2)
			}
			run("ip", "link", "set", n.Bridge, "up")
		}
	}
	return nil
}

func (b *pctBackend) RemoveNetworks(d *deployer) error {
	for _, n := range d.m.Networks {
		run("ifdown", n.Bridge)
		if fileExists("/sys/class/net/" + n.Bridge) {
			run("ip", "link", "del", n.Bridge)
		}
	}
	os.Remove(netFile(d.m.Project))
	return nil
}

func (b *pctBackend) pctCreate(vmid int, template string, args []string) error {
	full := append([]string{"create", strconv.Itoa(vmid), template}, args...)
	out, err := runOut("pct", full...)
	if err != nil {
		return fmt.Errorf("%v\n%s", err, out)
	}
	return nil
}

func appendPveConf(vmid int, entries [][2]string) error {
	p := fmt.Sprintf("/etc/pve/lxc/%d.conf", vmid)
	cur, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	var sb strings.Builder
	sb.Write(cur)
	if len(cur) > 0 && cur[len(cur)-1] != '\n' {
		sb.WriteString("\n")
	}
	for _, e := range entries {
		sb.WriteString(e[0] + ": " + e[1] + "\n")
	}
	return os.WriteFile(p, []byte(sb.String()), 0640)
}

func (b *pctBackend) CreateRouter(d *deployer) error {
	img, ok := d.m.Images[d.m.Router]
	if !ok {
		return fmt.Errorf("bundle has no router image")
	}
	vmid := b.allocVMID()
	ct := &DeployCT{Service: "_router", LXCName: strconv.Itoa(vmid), VMID: vmid}
	d.st.Router = ct
	args := []string{"--hostname", sanitizeHostname("lucy-" + d.m.Project + "-router"), "--ostype", "unmanaged",
		"--arch", "amd64", "--unprivileged", "0", "--memory", "256", "--swap", "0",
		"--rootfs", b.rootfsArg(d, img.Size), "--onboot", "1", "--startup", "order=1",
		"--tags", "lucy;" + tagSafe(d.m.Project), "--description", "lucy router/NAT for compose project " + d.m.Project,
		"--net0", fmt.Sprintf("name=eth0,bridge=%s,hwaddr=%s,firewall=0", d.st.Options.LanBridge, macFor(d.m.Project, "_router", "lan"))}
	ifaceFor := func(n *Network) string { return n.Bridge }
	for i, n := range d.m.Networks {
		nd := fmt.Sprintf("name=%s,bridge=%s,hwaddr=%s,firewall=0", ifaceFor(&n), n.Bridge, macFor(d.m.Project, "_router", n.Name))
		if n.MTU > 0 {
			nd += fmt.Sprintf(",mtu=%d", n.MTU)
		}
		args = append(args, fmt.Sprintf("--net%d", i+1), nd)
	}
	if err := b.pctCreate(vmid, filepath.Join(d.root, img.File), args); err != nil {
		return err
	}
	ctd, std := d.ctDir("_router"), d.stateDir("_router")
	os.MkdirAll(ctd, 0755)
	os.MkdirAll(std, 0755)
	os.WriteFile(filepath.Join(ctd, "router.sh"), []byte(d.routerScript(ifaceFor, false)), 0755)
	entries := [][2]string{
		{"lxc.init.cmd", "/.lucy/init"},
		{"lxc.signal.halt", "SIGTERM"},
		{"lxc.mount.entry", mountLine{src: filepath.Join(d.root, "bin", "lucy-rt"), target: ".lucy/init", fstype: "none", opts: "bind,ro,create=file"}.String()},
		{"lxc.mount.entry", mountLine{src: ctd, target: ".lucy/svc", fstype: "none", opts: "bind,create=dir"}.String()},
		{"lxc.mount.entry", mountLine{src: std, target: ".lucy/state", fstype: "none", opts: "bind,create=dir"}.String()},
	}
	if err := appendPveConf(vmid, entries); err != nil {
		return err
	}
	rc := &RunConfig{Project: d.m.Project, Name: "router", Service: "_router", ID: shortHash(d.m.Project+"/_router", 64),
		Hostname: "router", Idle: true, Prestart: []string{"sh /.lucy/svc/router.sh"}, LogMax: 5 << 20,
		Resolv: Resolv{Nameservers: d.st.Upstream, Search: d.st.Search}}
	lan := RunIface{Name: "eth0", MAC: macFor(d.m.Project, "_router", "lan")}
	if d.st.Options.LanIP == "" || d.st.Options.LanIP == "dhcp" {
		lan.DHCP = true
	} else {
		lan.Addrs = []string{d.st.Options.LanIP}
		rc.Net.Gateway4 = d.st.Options.LanGW
		d.st.LanIP = strings.Split(d.st.Options.LanIP, "/")[0]
	}
	rc.Net.Mode = "managed"
	rc.Net.Ifaces = append(rc.Net.Ifaces, lan)
	for _, n := range d.m.Networks {
		ifc := RunIface{Name: ifaceFor(&n), MAC: macFor(d.m.Project, "_router", n.Name), MTU: n.MTU}
		if n.Gateway != "" {
			ifc.Addrs = append(ifc.Addrs, fmt.Sprintf("%s/%d", n.Gateway, prefixLen(n.Subnet)))
		}
		if n.IPv6 && n.Gateway6 != "" {
			ifc.Addrs = append(ifc.Addrs, fmt.Sprintf("%s/%d", n.Gateway6, prefixLen(n.Subnet6)))
		}
		rc.Net.Ifaces = append(rc.Net.Ifaces, ifc)
	}
	return writeJSONAtomic(filepath.Join(ctd, "config.json"), rc)
}

func tagSafe(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func (b *pctBackend) Create(d *deployer, svc *Service, ct *DeployCT, order int) error {
	img, ok := d.m.Images[svc.Image]
	if !ok {
		return fmt.Errorf("image %s missing from bundle", svc.Image)
	}
	vmid := b.allocVMID()
	ct.VMID, ct.LXCName = vmid, strconv.Itoa(vmid)
	mem := d.memDefault()
	if svc.MemLimit > 0 {
		mem = int(svc.MemLimit / (1 << 20))
		if mem < 16 {
			mem = 16
		}
	}
	args := []string{"--hostname", sanitizeHostname(svc.ContainerName), "--ostype", "unmanaged", "--arch", "amd64",
		"--unprivileged", "0", "--memory", strconv.Itoa(mem), "--swap", strconv.Itoa(d.st.Options.Swap),
		"--rootfs", b.rootfsArg(d, img.Size), "--onboot", "1", "--startup", fmt.Sprintf("order=%d", order),
		"--tags", "lucy;" + tagSafe(d.m.Project), "--cmode", "console", "--tty", "0",
		// nesting: lets the app's PID namespace mount its own /proc (AppArmor)
		"--features", "nesting=1",
		"--description", fmt.Sprintf("lucy: service %s of compose project %s (image %s)", svc.Name, d.m.Project, svc.ImageRef)}
	if svc.Cpus > 0 {
		args = append(args, "--cores", strconv.Itoa(int(math.Ceil(svc.Cpus))), "--cpulimit", fmt.Sprintf("%g", svc.Cpus))
	}
	if svc.NetworkMode == "" || svc.NetworkMode == "bridge" {
		for i, na := range svc.Networks {
			nw := d.netByName(na.Network)
			if nw == nil {
				continue
			}
			nd := fmt.Sprintf("name=eth%d,bridge=%s,hwaddr=%s,firewall=0", i, nw.Bridge, na.MAC)
			if nw.MTU > 0 {
				nd += fmt.Sprintf(",mtu=%d", nw.MTU)
			}
			args = append(args, fmt.Sprintf("--net%d", i), nd)
		}
	}
	if err := b.pctCreate(vmid, filepath.Join(d.root, img.File), args); err != nil {
		return err
	}
	out, err := runOut("pct", "mount", strconv.Itoa(vmid))
	rootfs := ""
	if err == nil {
		rootfs = fmt.Sprintf("/var/lib/lxc/%d/rootfs", vmid)
		if m := regexp.MustCompile(`'([^']+)'`).FindStringSubmatch(out); m != nil {
			rootfs = m[1]
		}
	} else {
		fmt.Printf("    warning: cannot mount rootfs for copy-up: %v\n", err)
	}
	lines, _, merr := d.mountsFor(svc, rootfs)
	if rootfs != "" {
		run("pct", "unmount", strconv.Itoa(vmid))
	}
	if merr != nil {
		return merr
	}
	entries := [][2]string{{"lxc.init.cmd", "/.lucy/init"}, {"lxc.signal.halt", "SIGTERM"}}
	if svc.Privileged {
		entries = append(entries, [2]string{"lxc.apparmor.profile", "unconfined"},
			[2]string{"lxc.cgroup2.devices.allow", "a"})
	}
	if t := netnsTarget(d, svc); t != "" {
		nsfile := filepath.Join(d.root, "netns", svc.Name)
		entries = append(entries, [2]string{"lxc.hook.pre-start",
			fmt.Sprintf("%s hook netns %s %s", filepath.Join(d.root, "bin", "lucy-rt"), t, nsfile)})
		lines = append(lines, mountLine{src: nsfile, target: "/.lucy/netns", fstype: "none", opts: "bind,create=file"})
	}
	for _, l := range lines {
		entries = append(entries, [2]string{"lxc.mount.entry", l.String()})
	}
	for _, a := range deviceAllows(svc) {
		entries = append(entries, [2]string{"lxc.cgroup2.devices.allow", a})
	}
	if svc.PidsLimit > 0 {
		entries = append(entries, [2]string{"lxc.cgroup2.pids.max", strconv.FormatInt(svc.PidsLimit, 10)})
	}
	return appendPveConf(vmid, entries)
}

// netnsTarget returns the LXC name whose netns svc must join (pct backend).
func netnsTarget(d *deployer, svc *Service) string {
	mode := svc.NetworkMode
	if mode == "host" {
		return d.st.Router.LXCName
	}
	if strings.HasPrefix(mode, "service:") || strings.HasPrefix(mode, "container:") {
		t := mode[strings.Index(mode, ":")+1:]
		for name, ct := range d.st.Containers {
			o := d.svcIdx[name]
			if name == t || (o != nil && o.ContainerName == t) {
				return ct.LXCName
			}
		}
	}
	return ""
}

func (b *pctBackend) Start(ct *DeployCT) error {
	if ok, _ := b.Running(ct); ok {
		return nil
	}
	return run("pct", "start", strconv.Itoa(ct.VMID))
}

func (b *pctBackend) Stop(ct *DeployCT, timeout int) error {
	if ok, _ := b.Running(ct); !ok {
		return nil
	}
	return run("pct", "shutdown", strconv.Itoa(ct.VMID), "--timeout", strconv.Itoa(timeout), "--forceStop", "1")
}

func (b *pctBackend) Destroy(ct *DeployCT) error {
	id := strconv.Itoa(ct.VMID)
	if !fileExists("/etc/pve/lxc/" + id + ".conf") {
		return nil
	}
	run("pct", "stop", id)
	return run("pct", "destroy", id, "--purge", "1", "--force", "1")
}

func (b *pctBackend) Running(ct *DeployCT) (bool, int) {
	return lxcInfo(ct.LXCName)
}

func lxcInfo(name string) (bool, int) {
	out, err := runOut("lxc-info", "-n", name, "-s", "-p", "-H")
	if err != nil {
		return false, 0
	}
	running, pid := false, 0
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(strings.Replace(l, ":", " ", 1))
		if len(f) < 2 {
			if len(f) == 1 && f[0] == "RUNNING" {
				running = true
			}
			continue
		}
		switch strings.ToLower(f[0]) {
		case "state":
			running = f[1] == "RUNNING"
		case "pid":
			pid, _ = strconv.Atoi(f[1])
		}
	}
	if !running {
		return false, 0
	}
	return true, pid
}

func (b *pctBackend) AttachCmd(ct *DeployCT, args []string) []string {
	return append([]string{"lxc-attach", "-n", ct.LXCName, "--clear-env", "--"}, args...)
}

func (b *pctBackend) Finalize(d *deployer) error {
	return installShimUnit(d, "pve-guests.service")
}

func (b *pctBackend) Uninstall(d *deployer) error {
	removeUnit("lucy-shim-" + d.m.Project + ".service")
	return nil
}

// ---------------------------------------------------------------------------
// systemd helpers (shared)
// ---------------------------------------------------------------------------

func needsShim(m *Manifest) bool {
	for _, s := range m.Services {
		for _, mt := range s.Mounts {
			if mt.Type == "docker-socket" {
				return true
			}
		}
	}
	return false
}

func installShimUnit(d *deployer, before string) error {
	if !needsShim(d.m) {
		return nil
	}
	name := "lucy-shim-" + d.m.Project + ".service"
	unit := fmt.Sprintf(`[Unit]
Description=lucy Docker-API emulation for project %s
After=network.target
Before=%s

[Service]
ExecStart=%s shim %s
Restart=always
RestartSec=1

[Install]
WantedBy=multi-user.target
`, d.m.Project, before, filepath.Join(d.root, "bin", "lucy-rt"), d.m.Project)
	if err := os.WriteFile("/etc/systemd/system/"+name, []byte(unit), 0644); err != nil {
		return err
	}
	run("systemctl", "daemon-reload")
	run("systemctl", "enable", name)
	return run("systemctl", "restart", name)
}

func removeUnit(name string) {
	if !fileExists("/etc/systemd/system/" + name) {
		return
	}
	run("systemctl", "disable", "--now", name)
	os.Remove("/etc/systemd/system/" + name)
	run("systemctl", "daemon-reload")
}

func sortedKeys[V any](m map[string]V) []string {
	k := make([]string, 0, len(m))
	for x := range m {
		k = append(k, x)
	}
	sort.Strings(k)
	return k
}
