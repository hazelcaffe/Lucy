package main

import (
	"archive/tar"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"golang.org/x/sys/unix"
)

type lxcBackend struct {
	apparmor string
}

func (b *lxcBackend) Name() string { return "lxc" }

func lxcName(svc *Service) string {
	var sb strings.Builder
	for _, r := range svc.ContainerName {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			sb.WriteRune(r)
		} else {
			sb.WriteRune('-')
		}
	}
	return sb.String()
}

func inContainer() bool {
	if b, err := os.ReadFile("/proc/1/environ"); err == nil && strings.Contains(string(b), "container=") {
		return true
	}
	if out, err := runOut("systemd-detect-virt", "-c"); err == nil && strings.TrimSpace(out) != "none" {
		return true
	}
	return false
}

func (b *lxcBackend) PrepareHost(d *deployer) error {
	missing := []string{}
	if _, err := exec.LookPath("lxc-start"); err != nil {
		missing = append(missing, "lxc")
	}
	if _, err := exec.LookPath("iptables"); err != nil {
		missing = append(missing, "iptables")
	}
	if _, err := exec.LookPath("ip"); err != nil {
		missing = append(missing, "iproute2")
	}
	if len(missing) > 0 {
		fmt.Printf("    installing %s\n", strings.Join(missing, " "))
		var err error
		switch {
		case fileExists("/usr/bin/apt-get"):
			os.Setenv("DEBIAN_FRONTEND", "noninteractive")
			run("apt-get", "update")
			err = runLive("apt-get", append([]string{"install", "-y", "--no-install-recommends"}, missing...)...)
		case fileExists("/sbin/apk"):
			pk := []string{}
			for _, m := range missing {
				if m == "iproute2" {
					m = "iproute2"
				}
				pk = append(pk, m)
			}
			err = runLive("apk", append([]string{"add"}, pk...)...)
		case fileExists("/usr/bin/dnf"):
			err = runLive("dnf", append([]string{"install", "-y"}, missing...)...)
		default:
			err = fmt.Errorf("no supported package manager; install %v manually", missing)
		}
		if err != nil {
			return err
		}
	}
	for _, m := range []string{"nf_tables", "nft_chain_nat", "nf_nat", "xt_addrtype", "xt_conntrack", "xt_MASQUERADE", "veth", "bridge"} {
		run("modprobe", m)
	}
	// AppArmor: only usable on a bare host with the parser available
	b.apparmor = "unconfined"
	if !inContainer() {
		if bb, err := os.ReadFile("/sys/module/apparmor/parameters/enabled"); err == nil && strings.TrimSpace(string(bb)) == "Y" {
			if _, err := exec.LookPath("apparmor_parser"); err == nil {
				b.apparmor = "generated"
			}
		}
	}
	return nil
}

func (b *lxcBackend) EnsureNetworks(d *deployer) error {
	return bringUpBridges(d.m)
}

func bringUpBridges(m *Manifest) error {
	for _, n := range m.Networks {
		if !fileExists("/sys/class/net/" + n.Bridge) {
			if err := run("ip", "link", "add", "name", n.Bridge, "type", "bridge"); err != nil {
				return err
			}
		}
		if n.MTU > 0 {
			run("ip", "link", "set", n.Bridge, "mtu", strconv.Itoa(n.MTU))
		}
		if n.Gateway != "" {
			addr := fmt.Sprintf("%s/%d", n.Gateway, prefixLen(n.Subnet))
			if out, _ := runOut("ip", "-4", "addr", "show", "dev", n.Bridge); !strings.Contains(out, " "+addr+" ") {
				if err := run("ip", "addr", "add", addr, "dev", n.Bridge); err != nil {
					return err
				}
			}
		}
		if n.IPv6 && n.Gateway6 != "" {
			addr := fmt.Sprintf("%s/%d", n.Gateway6, prefixLen(n.Subnet6))
			run("ip", "-6", "addr", "add", addr, "dev", n.Bridge, "nodad")
		}
		run("ip", "link", "set", n.Bridge, "up")
	}
	return nil
}

func (b *lxcBackend) RemoveNetworks(d *deployer) error {
	for _, n := range d.m.Networks {
		if fileExists("/sys/class/net/" + n.Bridge) {
			run("ip", "link", "del", n.Bridge)
		}
	}
	return nil
}

func (b *lxcBackend) CreateRouter(d *deployer) error {
	script := d.routerScript(func(n *Network) string { return n.Bridge }, true)
	p := filepath.Join(d.root, "router.sh")
	if err := os.WriteFile(p, []byte(script), 0755); err != nil {
		return err
	}
	if out, err := runOut("sh", p); err != nil {
		return fmt.Errorf("router script: %v %s", err, out)
	}
	os.MkdirAll(d.stateDir("_router"), 0755)
	writeJSONAtomic(filepath.Join(d.stateDir("_router"), "state.json"), &RunState{Status: "running", BootID: bootID(), StartedAt: nowRFC()})
	if ip := defaultRouteIP(); ip != "" {
		d.st.LanIP = ip
	}
	return nil
}

func defaultRouteIP() string {
	out, err := runOut("ip", "-4", "route", "get", "1.1.1.1")
	if err != nil {
		return ""
	}
	f := strings.Fields(out)
	for i := range f {
		if f[i] == "src" && i+1 < len(f) {
			return f[i+1]
		}
	}
	return ""
}

func (b *lxcBackend) Create(d *deployer, svc *Service, ct *DeployCT, order int) error {
	img, ok := d.m.Images[svc.Image]
	if !ok {
		return fmt.Errorf("image %s missing from bundle", svc.Image)
	}
	name := lxcName(svc)
	ct.LXCName = name
	dir := filepath.Join("/var/lib/lxc", name)
	if fileExists(dir) {
		run("lxc-stop", "-k", "-n", name)
		run("lxc-destroy", "-n", name)
		os.RemoveAll(dir)
	}
	rootfs := filepath.Join(dir, "rootfs")
	if err := os.MkdirAll(rootfs, 0755); err != nil {
		return err
	}
	if err := extractTarZst(filepath.Join(d.root, img.File), rootfs); err != nil {
		return fmt.Errorf("extract %s: %v", img.File, err)
	}
	lines, _, err := d.mountsFor(svc, rootfs)
	if err != nil {
		return err
	}
	var c strings.Builder
	w := func(k, v string) { fmt.Fprintf(&c, "%s = %s\n", k, v) }
	fmt.Fprintf(&c, "# lucy: service %s of compose project %s (image %s)\n", svc.Name, d.m.Project, svc.ImageRef)
	w("lxc.include", "/usr/share/lxc/config/common.conf")
	w("lxc.arch", "linux64")
	w("lxc.uts.name", sanitizeHostname(svc.ContainerName))
	w("lxc.rootfs.path", "dir:"+rootfs)
	w("lxc.init.cmd", "/.lucy/init")
	w("lxc.signal.halt", "SIGTERM")
	w("lxc.tty.max", "0")
	w("lxc.pty.max", "1024")
	w("lxc.autodev", "1")
	w("lxc.apparmor.profile", b.apparmor)
	if svc.Privileged {
		w("lxc.apparmor.profile", "unconfined")
		w("lxc.cgroup2.devices.allow", "a")
	}
	switch {
	case svc.NetworkMode == "host":
		w("lxc.net.0.type", "none")
	case strings.HasPrefix(svc.NetworkMode, "service:") || strings.HasPrefix(svc.NetworkMode, "container:"):
		t := svc.NetworkMode[strings.Index(svc.NetworkMode, ":")+1:]
		target := t
		if o := d.svcIdx[t]; o != nil {
			target = lxcName(o)
		}
		w("lxc.namespace.share.net", target)
	case svc.NetworkMode == "none":
		w("lxc.net.0.type", "empty")
	default:
		for i, na := range svc.Networks {
			nw := d.netByName(na.Network)
			if nw == nil {
				continue
			}
			k := fmt.Sprintf("lxc.net.%d.", i)
			w(k+"type", "veth")
			w(k+"link", nw.Bridge)
			w(k+"flags", "up")
			w(k+"hwaddr", na.MAC)
			w(k+"name", fmt.Sprintf("eth%d", i))
			if nw.MTU > 0 {
				w(k+"mtu", strconv.Itoa(nw.MTU))
			}
		}
	}
	for _, l := range lines {
		w("lxc.mount.entry", l.String())
	}
	for _, a := range deviceAllows(svc) {
		w("lxc.cgroup2.devices.allow", a)
	}
	if svc.MemLimit > 0 {
		w("lxc.cgroup2.memory.max", strconv.FormatInt(svc.MemLimit, 10))
	}
	if svc.PidsLimit > 0 {
		w("lxc.cgroup2.pids.max", strconv.FormatInt(svc.PidsLimit, 10))
	}
	if svc.Cpus > 0 {
		w("lxc.cgroup2.cpu.max", fmt.Sprintf("%d 100000", int(svc.Cpus*100000)))
	}
	return os.WriteFile(filepath.Join(dir, "config"), []byte(c.String()), 0644)
}

func (b *lxcBackend) Start(ct *DeployCT) error {
	if ok, _ := b.Running(ct); ok {
		return nil
	}
	out, err := runOut("lxc-start", "-n", ct.LXCName, "-d", "-l", "INFO", "-o", filepath.Join("/var/lib/lxc", ct.LXCName, "lxc.log"))
	if err != nil {
		return fmt.Errorf("%v %s", err, out)
	}
	return nil
}

func (b *lxcBackend) Stop(ct *DeployCT, timeout int) error {
	if ok, _ := b.Running(ct); !ok {
		return nil
	}
	return run("lxc-stop", "-n", ct.LXCName, "-t", strconv.Itoa(timeout))
}

func (b *lxcBackend) Destroy(ct *DeployCT) error {
	run("lxc-stop", "-k", "-n", ct.LXCName)
	run("lxc-destroy", "-n", ct.LXCName)
	if ct.LXCName != "" {
		os.RemoveAll(filepath.Join("/var/lib/lxc", ct.LXCName))
	}
	return nil
}

func (b *lxcBackend) Running(ct *DeployCT) (bool, int) { return lxcInfo(ct.LXCName) }

func (b *lxcBackend) AttachCmd(ct *DeployCT, args []string) []string {
	return append([]string{"lxc-attach", "-n", ct.LXCName, "--clear-env", "--"}, args...)
}

func (b *lxcBackend) Finalize(d *deployer) error {
	name := "lucy-" + d.m.Project + ".service"
	unit := fmt.Sprintf(`[Unit]
Description=lucy project %s (LXC containers converted from docker compose)
After=network-online.target lucy-shim-%s.service
Wants=network-online.target

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=%s up %s
ExecStop=%s down %s
TimeoutStartSec=0
TimeoutStopSec=600

[Install]
WantedBy=multi-user.target
`, d.m.Project, d.m.Project, filepath.Join(d.root, "bin", "lucy-rt"), d.m.Project, filepath.Join(d.root, "bin", "lucy-rt"), d.m.Project)
	if err := os.WriteFile("/etc/systemd/system/"+name, []byte(unit), 0644); err == nil {
		run("systemctl", "daemon-reload")
		run("systemctl", "enable", name)
	}
	return installShimUnit(d, name)
}

func (b *lxcBackend) Uninstall(d *deployer) error {
	removeUnit("lucy-shim-" + d.m.Project + ".service")
	if fileExists("/etc/systemd/system/lucy-" + d.m.Project + ".service") {
		os.Remove("/etc/systemd/system/lucy-" + d.m.Project + ".service")
		run("systemctl", "disable", "lucy-"+d.m.Project+".service")
		run("systemctl", "daemon-reload")
	}
	return nil
}

// ---------------------------------------------------------------------------
// tar.zst extraction preserving ownership, modes, xattrs, devices, links
// ---------------------------------------------------------------------------

func safeJoin(root, name string) string {
	name = filepath.Clean("/" + name)
	dir := resolveInRoot(root, filepath.Dir(name))
	return filepath.Join(root, dir, filepath.Base(name))
}

func extractTarZst(file, root string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	zr, err := zstd.NewReader(f)
	if err != nil {
		return err
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	type dmt struct {
		path string
		t    time.Time
	}
	var dirs []dmt
	unix.Umask(0)
	defer unix.Umask(0022)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if h.Name == "." || h.Name == "./" {
			continue
		}
		p := safeJoin(root, h.Name)
		mode := uint32(h.Mode & 07777)
		switch h.Typeflag {
		case tar.TypeDir:
			if st, err := os.Lstat(p); err == nil && !st.IsDir() {
				os.Remove(p)
			}
			if err := os.MkdirAll(p, 0755); err != nil {
				return err
			}
			dirs = append(dirs, dmt{p, h.ModTime})
		case tar.TypeReg, tar.TypeRegA:
			os.MkdirAll(filepath.Dir(p), 0755)
			os.Remove(p)
			out, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				return err
			}
			out.Close()
		case tar.TypeSymlink:
			os.MkdirAll(filepath.Dir(p), 0755)
			os.RemoveAll(p)
			if err := os.Symlink(h.Linkname, p); err != nil {
				return err
			}
		case tar.TypeLink:
			os.MkdirAll(filepath.Dir(p), 0755)
			os.Remove(p)
			if err := os.Link(safeJoin(root, h.Linkname), p); err != nil {
				return err
			}
			continue
		case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
			os.MkdirAll(filepath.Dir(p), 0755)
			os.Remove(p)
			m := mode
			switch h.Typeflag {
			case tar.TypeChar:
				m |= unix.S_IFCHR
			case tar.TypeBlock:
				m |= unix.S_IFBLK
			default:
				m |= unix.S_IFIFO
			}
			if err := unix.Mknod(p, m, int(unix.Mkdev(uint32(h.Devmajor), uint32(h.Devminor)))); err != nil {
				continue // devices are provided by LXC autodev anyway
			}
		default:
			continue
		}
		unix.Lchown(p, h.Uid, h.Gid)
		if h.Typeflag != tar.TypeSymlink {
			unix.Chmod(p, mode)
		}
		for k, v := range h.PAXRecords {
			if strings.HasPrefix(k, "SCHILY.xattr.") {
				unix.Lsetxattr(p, strings.TrimPrefix(k, "SCHILY.xattr."), []byte(v), 0)
			}
		}
		if h.Typeflag != tar.TypeDir {
			ts := []unix.Timespec{unix.NsecToTimespec(h.AccessTime.UnixNano()), unix.NsecToTimespec(h.ModTime.UnixNano())}
			if h.AccessTime.IsZero() {
				ts[0] = ts[1]
			}
			unix.UtimesNanoAt(unix.AT_FDCWD, p, ts, unix.AT_SYMLINK_NOFOLLOW)
		}
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		ts := []unix.Timespec{unix.NsecToTimespec(dirs[i].t.UnixNano()), unix.NsecToTimespec(dirs[i].t.UnixNano())}
		unix.UtimesNanoAt(unix.AT_FDCWD, dirs[i].path, ts, unix.AT_SYMLINK_NOFOLLOW)
	}
	return nil
}

func devNumbers(path string) (uint32, uint32, string, error) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return 0, 0, "", err
	}
	typ := "c"
	if st.Mode&unix.S_IFMT == unix.S_IFBLK {
		typ = "b"
	} else if st.Mode&unix.S_IFMT != unix.S_IFCHR {
		return 0, 0, "", fmt.Errorf("not a device")
	}
	return unix.Major(uint64(st.Rdev)), unix.Minor(uint64(st.Rdev)), typ, nil
}
