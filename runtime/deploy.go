package main

import (
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const lucyRoot = "/var/lib/lucy"

type backend interface {
	Name() string
	PrepareHost(d *deployer) error
	EnsureNetworks(d *deployer) error
	RemoveNetworks(d *deployer) error
	CreateRouter(d *deployer) error
	Create(d *deployer, svc *Service, ct *DeployCT, order int) error
	Start(ct *DeployCT) error
	Stop(ct *DeployCT, timeout int) error
	Destroy(ct *DeployCT) error
	Running(ct *DeployCT) (bool, int)
	AttachCmd(ct *DeployCT, args []string) []string
	Finalize(d *deployer) error
	Uninstall(d *deployer) error
}

type deployer struct {
	m      *Manifest
	bundle string
	root   string
	st     *DeployState
	be     backend
	svcIdx map[string]*Service
	ips    map[string]map[string]string // svc -> network -> ipv4
	ip6s   map[string]map[string]string
}

func (d *deployer) ctDir(name string) string    { return filepath.Join(d.root, "ct", name) }
func (d *deployer) stateDir(name string) string { return filepath.Join(d.root, "state", name) }
func (d *deployer) netByName(n string) *Network {
	for i := range d.m.Networks {
		if d.m.Networks[i].Name == n {
			return &d.m.Networks[i]
		}
	}
	return nil
}

func loadManifest(dir string) (*Manifest, error) {
	var m Manifest
	if err := readJSON(filepath.Join(dir, "manifest.json"), &m); err != nil {
		return nil, err
	}
	return &m, nil
}

func detectBackend(want string) string {
	if want != "" && want != "auto" {
		return want
	}
	if _, err := exec.LookPath("pct"); err == nil && fileExists("/etc/pve") {
		return "pct"
	}
	if systemdVersion() >= 240 && fileExists("/run/systemd/system") {
		return "native"
	}
	return "lxc"
}

func newBackend(name string) backend {
	switch name {
	case "pct":
		return &pctBackend{}
	case "native":
		return &nativeBackend{sdVersion: systemdVersion()}
	}
	return &lxcBackend{}
}

func hostResolv() (ns, search []string) {
	parse := func(p string) {
		b, err := os.ReadFile(p)
		if err != nil {
			return
		}
		for _, l := range strings.Split(string(b), "\n") {
			f := strings.Fields(l)
			if len(f) < 2 {
				continue
			}
			switch f[0] {
			case "nameserver":
				ip := net.ParseIP(f[1])
				if ip != nil && !ip.IsLoopback() {
					ns = append(ns, f[1])
				}
			case "search", "domain":
				if len(search) == 0 {
					search = f[1:]
				}
			}
		}
	}
	parse("/etc/resolv.conf")
	if len(ns) == 0 {
		parse("/run/systemd/resolve/resolv.conf")
	}
	if len(ns) == 0 {
		ns = []string{"8.8.8.8", "8.8.4.4"}
	}
	return
}

// ---------------------------------------------------------------------------
// deploy command
// ---------------------------------------------------------------------------

func deployMain(args []string) {
	fs := flag.NewFlagSet("deploy", flag.ExitOnError)
	self, _ := os.Executable()
	defBundle := filepath.Dir(filepath.Dir(self))
	bundle := fs.String("bundle", defBundle, "bundle directory")
	opt := DeployOptions{}
	fs.StringVar(&opt.Backend, "backend", "auto", "auto | pct (Proxmox) | native (systemd services, no container runtime) | lxc (plain LXC)")
	fs.StringVar(&opt.Mode, "mode", "single", "Proxmox only: single (one LXC for the whole project) | multi (one LXC per service)")
	fs.StringVar(&opt.Inner, "inner-backend", "native", "single mode: how services run inside the project LXC: native | lxc")
	fs.IntVar(&opt.Cores, "cores", 0, "single mode: CPU cores for the project LXC (default: all)")
	fs.IntVar(&opt.DiskGB, "disk", 0, "single mode: rootfs size in GB on non-directory storages (default: auto)")
	fs.IntVar(&opt.VMIDBase, "vmid-base", 0, "first VMID to use (pct backend, default: auto)")
	fs.StringVar(&opt.Storage, "storage", "local", "Proxmox storage for container rootfs")
	fs.StringVar(&opt.LanBridge, "lan-bridge", "vmbr0", "Proxmox bridge for the router's LAN side")
	fs.StringVar(&opt.LanIP, "lan-ip", "dhcp", "router LAN address: dhcp or CIDR (e.g. 192.168.1.50/24) (pct backend)")
	fs.StringVar(&opt.LanGW, "lan-gw", "", "router LAN gateway (with static --lan-ip)")
	fs.IntVar(&opt.Memory, "memory", 0, "default memory limit per container in MB (default: host RAM)")
	fs.IntVar(&opt.Swap, "swap", 512, "swap per container in MB (pct backend)")
	fs.BoolVar(&opt.NoStart, "no-start", false, "create everything but do not start")
	fs.BoolVar(&opt.Replace, "replace", false, "replace an existing deployment of this project (keeps volumes + data)")
	updateProject := fs.Bool("update-project", false, "overwrite existing bind-mount data with the bundle's copy")
	fs.Parse(args)
	if os.Geteuid() != 0 {
		fatalf("deploy must run as root")
	}
	m, err := loadManifest(*bundle)
	if err != nil {
		fatalf("cannot read bundle manifest in %s: %v", *bundle, err)
	}
	root := filepath.Join(lucyRoot, m.Project)
	be := newBackend(detectBackend(opt.Backend))
	if be.Name() == "pct" && opt.Mode != "multi" {
		deploySingle(m, opt, *bundle, *updateProject)
		return
	}
	fmt.Printf("==> lucy deploy: project %q, %d services, backend %s\n", m.Project, len(m.Services), be.Name())
	for _, w := range m.Warnings {
		fmt.Printf("    warning: %s\n", w)
	}

	if fileExists(filepath.Join(root, "deploy.json")) {
		if !opt.Replace {
			fatalf("project %q is already deployed (%s). Use --replace to redeploy (volumes and data are kept) or 'lucy-rt destroy %s'", m.Project, root, m.Project)
		}
		fmt.Println("==> removing previous deployment (keeping volumes and data)")
		old, err := openDeployment(m.Project)
		if err == nil {
			old.teardown(false)
		}
	}
	d := &deployer{m: m, bundle: *bundle, root: root, be: be, svcIdx: map[string]*Service{}}
	for i := range m.Services {
		d.svcIdx[m.Services[i].Name] = &m.Services[i]
	}
	ns, search := hostResolv()
	d.st = &DeployState{Project: m.Project, Backend: be.Name(), Root: root, Containers: map[string]*DeployCT{},
		Upstream: ns, Search: search, Options: opt}

	step("installing bundle into %s", root)
	if err := d.install(*updateProject); err != nil {
		fatalf("install: %v", err)
	}
	step("preparing host")
	if err := be.PrepareHost(d); err != nil {
		fatalf("prepare host: %v", err)
	}
	step("creating networks")
	if err := be.EnsureNetworks(d); err != nil {
		fatalf("networks: %v", err)
	}
	if err := writeJSONAtomic(filepath.Join(root, "deploy.json"), d.st); err != nil {
		fatalf("%v", err)
	}
	step("creating router / NAT")
	if err := be.CreateRouter(d); err != nil {
		fatalf("router: %v", err)
	}
	writeJSONAtomic(filepath.Join(root, "deploy.json"), d.st)
	for i, name := range m.Order {
		svc := d.svcIdx[name]
		ct := d.st.Containers[name]
		if ct == nil {
			ct = &DeployCT{Service: name}
			d.st.Containers[name] = ct
		}
		step("creating container %s (%s)", svc.ContainerName, svc.ImageRef)
		if err := be.Create(d, svc, ct, i+2); err != nil {
			fatalf("create %s: %v", name, err)
		}
		writeJSONAtomic(filepath.Join(root, "deploy.json"), d.st)
	}
	step("writing runtime configuration")
	for _, name := range m.Order {
		if err := d.writeRunConfig(d.svcIdx[name], d.st.Containers[name]); err != nil {
			fatalf("config %s: %v", name, err)
		}
	}
	if err := be.Finalize(d); err != nil {
		fatalf("finalize: %v", err)
	}
	writeJSONAtomic(filepath.Join(root, "deploy.json"), d.st)
	if strings.HasPrefix(d.bundle, filepath.Join(lucyRoot, ".bundles")+"/") {
		os.RemoveAll(d.bundle) // extracted .run payload, everything is installed now
	}
	if opt.NoStart {
		fmt.Println("==> created (not started). Start with: lucy-rt up", m.Project)
		return
	}
	dep, _ := openDeployment(m.Project)
	dep.up(true)
	dep.printStatus()
	dep.printAccess()
}

func step(format string, a ...any) { fmt.Printf("==> "+format+"\n", a...) }

// install copies the bundle into the deployment root.
func (d *deployer) install(updateProject bool) error {
	for _, sub := range []string{"bin", "images", "ct", "state", "volumes", "sock", "netns"} {
		os.MkdirAll(filepath.Join(d.root, sub), 0755)
	}
	os.Chmod(filepath.Join(d.root, "ct"), 0700)
	same := func(a, b string) bool {
		ra, _ := filepath.EvalSymlinks(a)
		rb, _ := filepath.EvalSymlinks(b)
		return ra == rb
	}
	if !same(d.bundle, d.root) {
		if err := copyFile(filepath.Join(d.bundle, "manifest.json"), filepath.Join(d.root, "manifest.json")); err != nil {
			return err
		}
		self, _ := os.Executable()
		dst := filepath.Join(d.root, "bin", "lucy-rt")
		if !same(self, dst) {
			if err := copyFile(self, dst+".new"); err != nil {
				return err
			}
			os.Chmod(dst+".new", 0755)
			os.Rename(dst+".new", dst)
		}
		ents, _ := os.ReadDir(filepath.Join(d.bundle, "images"))
		for _, e := range ents {
			src := filepath.Join(d.bundle, "images", e.Name())
			dst := filepath.Join(d.root, "images", e.Name())
			if st, err := os.Stat(dst); err == nil {
				if s2, err := os.Stat(src); err == nil && s2.Size() == st.Size() {
					continue
				}
			}
			if err := moveOrCopy(src, dst); err != nil {
				return err
			}
		}
		srcProj := filepath.Join(d.bundle, "project")
		dstProj := filepath.Join(d.root, "project")
		if fileExists(srcProj) {
			if !fileExists(dstProj) {
				if err := run("cp", "-a", srcProj, dstProj); err != nil {
					return err
				}
			} else if updateProject {
				if err := run("cp", "-a", srcProj+"/.", dstProj+"/"); err != nil {
					return err
				}
			} else {
				// add files that are new in the bundle, never overwrite runtime data
				run("cp", "-a", "-n", srcProj+"/.", dstProj+"/")
			}
		}
	}
	return nil
}

func copyFile(src, dst string) error {
	return run("cp", "-f", "--preserve=mode,timestamps", src, dst)
}

func moveOrCopy(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	return run("cp", "-f", src, dst)
}

// ---------------------------------------------------------------------------
// addressing / naming
// ---------------------------------------------------------------------------

func macFor(parts ...string) string {
	h := shortHash(strings.Join(parts, "/"), 10)
	return fmt.Sprintf("02:%s:%s:%s:%s:%s", h[0:2], h[2:4], h[4:6], h[6:8], h[8:10])
}

func prefixLen(cidr string) int {
	_, n, err := net.ParseCIDR(cidr)
	if err != nil {
		return 24
	}
	o, _ := n.Mask.Size()
	return o
}

func sanitizeHostname(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteRune('-')
		}
	}
	out := strings.Trim(b.String(), "-.")
	if len(out) > 63 {
		out = strings.Trim(out[:63], "-.")
	}
	if out == "" {
		out = "ct"
	}
	return out
}

// ---------------------------------------------------------------------------
// mounts
// ---------------------------------------------------------------------------

type mountLine struct {
	src, target, fstype, opts string
	depth                     int
}

func escMount(p string) string {
	return strings.NewReplacer(" ", "\\040", "\t", "\\011").Replace(p)
}

func (l mountLine) String() string {
	return fmt.Sprintf("%s %s %s %s 0 0", escMount(l.src), escMount(strings.TrimPrefix(l.target, "/")), l.fstype, l.opts)
}

// resolveInRoot resolves path inside rootfs following symlinks like a chroot
// would; returns the resulting absolute in-container path.
func resolveInRoot(rootfs, p string) string {
	parts := strings.Split(strings.Trim(filepath.Clean("/"+p), "/"), "/")
	cur := "/"
	for i := 0; i < len(parts); i++ {
		if parts[i] == "" {
			continue
		}
		next := filepath.Join(cur, parts[i])
		st, err := os.Lstat(filepath.Join(rootfs, next))
		if err == nil && st.Mode()&os.ModeSymlink != 0 {
			tgt, err := os.Readlink(filepath.Join(rootfs, next))
			if err == nil {
				var np string
				if filepath.IsAbs(tgt) {
					np = tgt
				} else {
					np = filepath.Join(cur, tgt)
				}
				rest := append(strings.Split(strings.Trim(filepath.Clean("/"+np), "/"), "/"), parts[i+1:]...)
				parts = rest
				i = -1
				cur = "/"
				if len(parts) > 64 {
					return filepath.Clean("/" + p)
				}
				continue
			}
		}
		cur = next
	}
	return cur
}

// mountsFor builds the lxc.mount.entry list and performs volume copy-up.
// rootfs may be "" if the root filesystem is not accessible.
func (d *deployer) mountsFor(svc *Service, rootfs string) ([]mountLine, [][2]string, error) {
	var lines []mountLine
	var symlinks [][2]string
	add := func(src, target, fstype, opts string) {
		real := target
		if rootfs != "" {
			real = resolveInRoot(rootfs, target)
		}
		lines = append(lines, mountLine{src: src, target: real, fstype: fstype, opts: opts,
			depth: strings.Count(strings.Trim(real, "/"), "/")})
	}
	ctd := d.ctDir(svc.Name)
	std := d.stateDir(svc.Name)
	os.MkdirAll(ctd, 0755)
	os.MkdirAll(std, 0755)
	shm := svc.ShmSize
	if shm <= 0 {
		shm = 64 << 20
	}
	sockUsed := false
	for _, mt := range svc.Mounts {
		ro := ""
		if mt.ReadOnly {
			ro = ",ro"
		}
		create := "create=dir"
		if mt.IsFile {
			create = "create=file"
		}
		switch mt.Type {
		case "volume":
			vdir := filepath.Join(d.root, "volumes", mt.Source)
			fresh := !fileExists(vdir) || isDirEmpty(vdir)
			os.MkdirAll(vdir, 0755)
			if fresh && rootfs != "" && !mt.NoCopy {
				src := filepath.Join(rootfs, resolveInRoot(rootfs, mt.Target))
				if st, err := os.Stat(src); err == nil && st.IsDir() {
					// docker copy-up: image content + ownership/mode of the mountpoint
					if !isDirEmpty(src) {
						if err := run("cp", "-a", src+"/.", vdir+"/"); err != nil {
							fmt.Printf("    warning: copy-up %s: %v\n", mt.Source, err)
						}
					}
					run("chown", "--reference="+src, vdir)
					run("chmod", "--reference="+src, vdir)
				}
			}
			add(vdir, mt.Target, "none", "rbind"+ro+",create=dir")
		case "bind":
			src := filepath.Join(d.root, mt.Source)
			if !fileExists(src) {
				if mt.IsFile {
					os.MkdirAll(filepath.Dir(src), 0755)
					os.WriteFile(src, nil, 0644)
				} else {
					os.MkdirAll(src, 0755)
				}
			}
			add(src, mt.Target, "none", "rbind"+ro+","+create)
		case "host":
			if !fileExists(mt.Source) {
				fmt.Printf("    note: host path %s does not exist here; skipping mount for %s\n", mt.Source, svc.Name)
				continue
			}
			add(mt.Source, mt.Target, "none", "rbind"+ro+",optional,"+create)
		case "tmpfs":
			o := "rw,nosuid,nodev"
			if mt.Size > 0 {
				o += fmt.Sprintf(",size=%d", mt.Size)
			}
			if mt.Mode != "" {
				o += ",mode=" + mt.Mode
			} else {
				o += ",mode=1777" // docker's tmpfs default
			}
			add("tmpfs", mt.Target, "tmpfs", o+",create=dir")
		case "docker-socket":
			sockUsed = true
			symlinks = append(symlinks, [2]string{mt.Target, "/.lucy/sock/docker.sock"})
		}
	}
	// the host's runtime binary shadows the copy baked into the image, so
	// upgrading /var/lib/lucy/<project>/bin/lucy-rt upgrades every container
	add(filepath.Join(d.root, "bin", "lucy-rt"), "/.lucy/init", "none", "bind,ro,create=file")
	add(ctd, "/.lucy/svc", "none", "bind,create=dir")
	add(std, "/.lucy/state", "none", "bind,create=dir")
	add(filepath.Join(d.root, "state"), "/.lucy/all", "none", "rbind,ro,create=dir")
	if sockUsed {
		add(filepath.Join(d.root, "sock"), "/.lucy/sock", "none", "bind,create=dir")
	}
	add("tmpfs", "/dev/shm", "tmpfs", fmt.Sprintf("rw,nosuid,nodev,noexec,mode=1777,size=%d,create=dir", shm))
	for _, dv := range svc.Devices {
		if !fileExists(dv.Host) {
			continue
		}
		add(dv.Host, dv.Container, "none", "bind,optional,create=file")
	}
	sort.SliceStable(lines, func(i, j int) bool { return lines[i].depth < lines[j].depth })
	return lines, symlinks, nil
}

func deviceAllows(svc *Service) []string {
	var out []string
	for _, dv := range svc.Devices {
		st, err := os.Stat(dv.Host)
		if err != nil {
			continue
		}
		sys, ok := st.Sys().(interface{})
		_ = sys
		_ = ok
		maj, min, typ, err := devNumbers(dv.Host)
		if err != nil {
			continue
		}
		perms := dv.Perms
		if perms == "" {
			perms = "rwm"
		}
		out = append(out, fmt.Sprintf("%s %d:%d %s", typ, maj, min, perms))
	}
	return out
}

// ---------------------------------------------------------------------------
// runtime config
// ---------------------------------------------------------------------------

func (d *deployer) memDefault() int {
	if d.st.Options.Memory > 0 {
		return d.st.Options.Memory
	}
	b, err := os.ReadFile("/proc/meminfo")
	if err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(l, "MemTotal:") {
				f := strings.Fields(l)
				if len(f) >= 2 {
					kb, _ := strconv.Atoi(f[1])
					return kb / 1024
				}
			}
		}
	}
	return 4096
}

// recordsFor returns the docker-DNS-equivalent name table visible to svc.
func (d *deployer) recordsFor(svc *Service) map[string][]string {
	rec := map[string][]string{}
	addRec := func(name, ip string) {
		if name == "" || ip == "" {
			return
		}
		name = strings.ToLower(name)
		for _, x := range rec[name] {
			if x == ip {
				return
			}
		}
		rec[name] = append(rec[name], ip)
	}
	myNets := map[string]bool{}
	for _, na := range d.effectiveNets(svc) {
		myNets[na.Network] = true
	}
	for i := range d.m.Services {
		o := &d.m.Services[i]
		for _, na := range d.effectiveNets(o) {
			if !myNets[na.Network] {
				continue
			}
			nw := d.netByName(na.Network)
			names := []string{o.Name, o.ContainerName, o.ID[:12]}
			names = append(names, na.Aliases...)
			for _, n := range names {
				for _, ip := range []string{na.IPv4, na.IPv6} {
					addRec(n, ip)
					if nw != nil {
						addRec(n+"."+nw.FullName, ip)
						if nw.FullName != nw.Name {
							addRec(n+"."+nw.Name, ip)
						}
					}
				}
			}
		}
	}
	return rec
}

// effectiveNets resolves network_mode service:x to x's attachments.
func (d *deployer) effectiveNets(svc *Service) []NetAttach {
	if strings.HasPrefix(svc.NetworkMode, "service:") || strings.HasPrefix(svc.NetworkMode, "container:") {
		t := svc.NetworkMode[strings.Index(svc.NetworkMode, ":")+1:]
		if o := d.svcIdx[t]; o != nil && o != svc {
			return d.effectiveNets(o)
		}
		for i := range d.m.Services {
			if d.m.Services[i].ContainerName == t {
				return d.effectiveNets(&d.m.Services[i])
			}
		}
		return nil
	}
	if svc.NetworkMode == "host" || svc.NetworkMode == "none" {
		return nil
	}
	return svc.Networks
}

func (d *deployer) writeRunConfig(svc *Service, ct *DeployCT) error {
	rc := &RunConfig{
		Project: d.m.Project, Name: svc.ContainerName, Service: svc.Name, ID: svc.ID,
		Hostname: svc.Hostname, Domainname: svc.Domainname,
		Argv: svc.Argv, Env: svc.Env, User: svc.User, WorkingDir: svc.WorkingDir, GroupAdd: svc.GroupAdd,
		Privileged: svc.Privileged, Tty: svc.Tty, Stdin: svc.StdinOpen,
		Restart: svc.Restart, StopSignal: svc.StopSignal, StopTimeout: svc.StopGrace,
		Rlimits: svc.Ulimits, Sysctls: svc.Sysctls, Health: svc.Healthcheck,
	}
	if rc.Hostname == "" {
		rc.Hostname = svc.ID[:12]
	}
	// dockerd defaults for containers with their own network namespace
	if svc.NetworkMode != "host" && !strings.HasPrefix(svc.NetworkMode, "service:") && !strings.HasPrefix(svc.NetworkMode, "container:") {
		sc := map[string]string{"net.ipv4.ip_unprivileged_port_start": "0", "net.ipv4.ping_group_range": "0 2147483647"}
		for k, v := range svc.Sysctls {
			sc[k] = v
		}
		rc.Sysctls = sc
	}
	if !svc.Privileged {
		rc.Caps = computeCaps(svc.CapAdd, svc.CapDrop)
	}
	for _, so := range svc.SecurityOpt {
		if strings.HasPrefix(so, "no-new-privileges") && !strings.HasSuffix(so, "false") {
			rc.NoNewPrivs = true
		}
	}
	for dep, c := range svc.DependsOn {
		if _, ok := d.svcIdx[dep]; !ok {
			continue
		}
		rc.Deps = append(rc.Deps, RunDep{Name: dep, Condition: c.Condition, Required: c.Required})
	}
	sort.Slice(rc.Deps, func(i, j int) bool { return rc.Deps[i].Name < rc.Deps[j].Name })

	// networking
	mode := svc.NetworkMode
	var hosts []HostEntry
	switch {
	case mode == "host" || strings.HasPrefix(mode, "service:") || strings.HasPrefix(mode, "container:"):
		if d.be.Name() == "pct" {
			rc.Net = RunNet{Mode: "netns", NetnsPath: "/.lucy/netns"}
		} else {
			rc.Net = RunNet{Mode: "host"}
		}
	case mode == "none":
		rc.Net = RunNet{Mode: "managed"}
	default:
		rc.Net = RunNet{Mode: "managed"}
		for i, na := range svc.Networks {
			nw := d.netByName(na.Network)
			if nw == nil {
				continue
			}
			ifc := RunIface{Name: fmt.Sprintf("eth%d", i), MAC: na.MAC, MTU: nw.MTU}
			if na.IPv4 != "" {
				ifc.Addrs = append(ifc.Addrs, fmt.Sprintf("%s/%d", na.IPv4, prefixLen(nw.Subnet)))
			}
			if na.IPv6 != "" && nw.Subnet6 != "" {
				ifc.Addrs = append(ifc.Addrs, fmt.Sprintf("%s/%d", na.IPv6, prefixLen(nw.Subnet6)))
			}
			rc.Net.Ifaces = append(rc.Net.Ifaces, ifc)
			if rc.Net.Gateway4 == "" && !nw.Internal && nw.Gateway != "" {
				rc.Net.Gateway4 = nw.Gateway
			}
			if rc.Net.Gateway6 == "" && !nw.Internal && nw.Gateway6 != "" && na.IPv6 != "" {
				rc.Net.Gateway6 = nw.Gateway6
			}
		}
	}
	// /etc/hosts: own address first, then extra_hosts and all peers
	own := ""
	for _, na := range d.effectiveNets(svc) {
		if na.IPv4 != "" {
			own = na.IPv4
			break
		}
	}
	if own != "" {
		names := []string{rc.Hostname}
		if svc.Domainname != "" {
			names = []string{rc.Hostname + "." + svc.Domainname, rc.Hostname}
		}
		hosts = append(hosts, HostEntry{IP: own, Names: names})
	}
	for _, eh := range svc.ExtraHosts {
		i := strings.IndexAny(eh, ":=")
		if i < 0 {
			continue
		}
		name, ip := eh[:i], strings.Trim(eh[i+1:], "[]")
		if ip == "host-gateway" {
			ip = d.hostGateway(svc)
		}
		hosts = append(hosts, HostEntry{IP: ip, Names: []string{name}})
	}
	recs := d.recordsFor(svc)
	byIP := map[string][]string{}
	var ipOrder []string
	keys := make([]string, 0, len(recs))
	for k := range recs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, n := range keys {
		for _, ip := range recs[n] {
			if _, ok := byIP[ip]; !ok {
				ipOrder = append(ipOrder, ip)
			}
			byIP[ip] = append(byIP[ip], n)
		}
	}
	for _, ip := range ipOrder {
		hosts = append(hosts, HostEntry{IP: ip, Names: byIP[ip]})
	}
	rc.Hosts = hosts

	upstream := svc.DNS
	if len(upstream) == 0 {
		upstream = d.st.Upstream
	}
	search := svc.DNSSearch
	if len(search) == 0 {
		search = d.st.Search
	}
	if rc.Net.Mode == "managed" && len(svc.Networks) > 0 {
		rc.DNS = &DNSConfig{Listen: "127.0.0.11", Records: recs, Upstream: upstream, Search: search}
		opts := append([]string{"ndots:0"}, svc.DNSOpt...)
		rc.Resolv = Resolv{Nameservers: []string{"127.0.0.11"}, Search: search, Options: opts}
	} else {
		rc.Resolv = Resolv{Nameservers: upstream, Search: search, Options: svc.DNSOpt}
	}
	switch {
	case mode == "host":
		rc.UTS = ""
	case d.be.Name() == "native":
		rc.UTS = "helper"
	default:
		rc.UTS = "own"
	}
	rc.Symlinks = d.symlinksFor(svc)
	rc.LogMax = 20 << 20
	return writeJSONAtomic(filepath.Join(d.ctDir(svc.Name), "config.json"), rc)
}

func (d *deployer) symlinksFor(svc *Service) [][2]string {
	var out [][2]string
	for _, mt := range svc.Mounts {
		if mt.Type == "docker-socket" {
			out = append(out, [2]string{mt.Target, "/.lucy/sock/docker.sock"})
		}
	}
	return out
}

func (d *deployer) hostGateway(svc *Service) string {
	for _, na := range d.effectiveNets(svc) {
		if nw := d.netByName(na.Network); nw != nil && nw.Gateway != "" {
			return nw.Gateway
		}
	}
	return "127.0.0.1"
}

// ---------------------------------------------------------------------------
// router / NAT script (runs inside the router CT, or on the lxc host)
// ---------------------------------------------------------------------------

func (d *deployer) routerScript(ifaceFor func(n *Network) string, insertFwd bool) string {
	var b strings.Builder
	p := "DKR_" + strings.ToUpper(shortHash(d.m.Project, 6))
	w := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	w("#!/bin/sh")
	w("# generated by lucy for project %s", d.m.Project)
	w("P=%s", p)
	w("echo 1 > /proc/sys/net/ipv4/ip_forward")
	w("echo 1 > /proc/sys/net/ipv4/conf/all/route_localnet 2>/dev/null")
	anyV6 := false
	for _, n := range d.m.Networks {
		if n.IPv6 && n.Subnet6 != "" {
			anyV6 = true
		}
	}
	if anyV6 {
		w("echo 1 > /proc/sys/net/ipv6/conf/all/forwarding 2>/dev/null")
	}
	for _, ipt := range []string{"iptables", "ip6tables"} {
		if ipt == "ip6tables" && !anyV6 {
			continue
		}
		v6 := ipt == "ip6tables"
		w("I=\"%s -w\"", ipt)
		w("for c in ${P}_PRE ${P}_OUT ${P}_POST; do $I -t nat -N $c 2>/dev/null; $I -t nat -F $c; done")
		w("$I -t filter -N ${P}_FWD 2>/dev/null; $I -t filter -F ${P}_FWD")
		w("$I -t nat -C PREROUTING -m addrtype --dst-type LOCAL -j ${P}_PRE 2>/dev/null || $I -t nat -A PREROUTING -m addrtype --dst-type LOCAL -j ${P}_PRE")
		w("$I -t nat -C OUTPUT -m addrtype --dst-type LOCAL -j ${P}_OUT 2>/dev/null || $I -t nat -A OUTPUT -m addrtype --dst-type LOCAL -j ${P}_OUT")
		w("$I -t nat -C POSTROUTING -j ${P}_POST 2>/dev/null || $I -t nat -A POSTROUTING -j ${P}_POST")
		if insertFwd {
			w("$I -C FORWARD -j ${P}_FWD 2>/dev/null || $I -I FORWARD 1 -j ${P}_FWD")
		} else {
			w("$I -C FORWARD -j ${P}_FWD 2>/dev/null || $I -A FORWARD -j ${P}_FWD")
		}
		for i := range d.m.Networks {
			n := &d.m.Networks[i]
			sub, br := n.Subnet, ifaceFor(n)
			if v6 {
				if !n.IPv6 || n.Subnet6 == "" {
					continue
				}
				sub = n.Subnet6
			}
			if sub == "" {
				continue
			}
			for j := range d.m.Networks {
				o := &d.m.Networks[j]
				if o.Name != n.Name {
					w("$I -A ${P}_FWD -i %s -o %s -j DROP", br, ifaceFor(o))
				}
			}
			w("$I -A ${P}_FWD -o %s -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT", br)
			w("$I -A ${P}_FWD -o %s -m conntrack --ctstate DNAT -j ACCEPT", br)
			w("$I -A ${P}_FWD -i %s -o %s -j ACCEPT", br, br)
			if n.Internal {
				w("$I -A ${P}_FWD -i %s -j DROP", br)
			} else {
				w("$I -A ${P}_FWD -i %s -j ACCEPT", br)
				w("$I -t nat -A ${P}_POST -s %s ! -o %s -j MASQUERADE", sub, br)
			}
			w("$I -t nat -A ${P}_POST -s %s -d %s -o %s -m conntrack --ctstate DNAT -j MASQUERADE", sub, sub, br)
			w("$I -A ${P}_FWD -o %s -j DROP", br)
		}
		// published ports
		for _, name := range d.m.Order {
			svc := d.svcIdx[name]
			nets := d.effectiveNets(svc)
			cip := ""
			for _, na := range nets {
				if v6 {
					if na.IPv6 != "" {
						cip = na.IPv6
						break
					}
				} else if na.IPv4 != "" {
					cip = na.IPv4
					break
				}
			}
			if cip == "" {
				continue
			}
			for _, pt := range svc.Ports {
				if pt.Published == 0 {
					continue
				}
				proto := pt.Protocol
				if proto == "" {
					proto = "tcp"
				}
				hip := pt.HostIP
				if v6 {
					if hip != "" && hip != "::" && strings.Contains(hip, ".") {
						continue
					}
				} else if strings.Contains(hip, ":") {
					continue
				}
				to := fmt.Sprintf("%s:%d", cip, pt.Target)
				if v6 {
					to = fmt.Sprintf("[%s]:%d", cip, pt.Target)
				}
				switch {
				case hip == "127.0.0.1" || hip == "::1":
					w("$I -t nat -A ${P}_OUT -d %s -p %s --dport %d -j DNAT --to-destination %s", hip, proto, pt.Published, to)
					w("$I -t nat -A ${P}_POST -s %s -d %s -p %s --dport %d -j MASQUERADE", hip, cip, proto, pt.Target)
				case hip == "" || hip == "0.0.0.0" || hip == "::":
					w("$I -t nat -A ${P}_PRE -p %s --dport %d -j DNAT --to-destination %s", proto, pt.Published, to)
					lo := "127.0.0.0/8"
					if v6 {
						lo = "::1/128"
					}
					w("$I -t nat -A ${P}_OUT ! -d %s -p %s --dport %d -j DNAT --to-destination %s", lo, proto, pt.Published, to)
				default:
					w("$I -t nat -A ${P}_PRE -d %s -p %s --dport %d -j DNAT --to-destination %s", hip, proto, pt.Published, to)
					w("$I -t nat -A ${P}_OUT -d %s -p %s --dport %d -j DNAT --to-destination %s", hip, proto, pt.Published, to)
				}
			}
		}
	}
	w("exit 0")
	return b.String()
}

// waitFor polls cond until true or timeout.
func waitFor(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(300 * time.Millisecond)
	}
	return cond()
}
