package main

// single mode (Proxmox): the whole compose project becomes ONE Proxmox LXC.
// lucy creates a Debian container, copies the bundle in and installs the
// stack inside it with the native backend (systemd services, no Docker).
// Host-side lucy-rt commands are proxied into that container.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

func templateStorage() string {
	b, err := os.ReadFile("/etc/pve/storage.cfg")
	if err != nil {
		return "local"
	}
	cur := ""
	for _, l := range strings.Split(string(b), "\n") {
		if m := regexp.MustCompile(`^\w+:\s*(\S+)`).FindStringSubmatch(l); m != nil {
			cur = m[1]
			continue
		}
		if strings.Contains(l, "content") && strings.Contains(l, "vztmpl") && cur != "" {
			return cur
		}
	}
	return "local"
}

func findDebianTemplate() (string, error) {
	st := templateStorage()
	pick := func() string {
		out, _ := runOut("pveam", "list", st)
		var c []string
		for _, l := range strings.Split(out, "\n") {
			f := strings.Fields(l)
			if len(f) > 0 && regexp.MustCompile(`debian-1[2-9]-standard`).MatchString(f[0]) {
				c = append(c, f[0])
			}
		}
		sort.Strings(c)
		if len(c) == 0 {
			return ""
		}
		return c[len(c)-1]
	}
	if t := pick(); t != "" {
		return t, nil
	}
	fmt.Println("    downloading a Debian container template (pveam)")
	run("pveam", "update")
	out, err := runOut("pveam", "available", "--section", "system")
	if err != nil {
		return "", err
	}
	var c []string
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) >= 2 && regexp.MustCompile(`^debian-1[2-9]-standard`).MatchString(f[1]) {
			c = append(c, f[1])
		}
	}
	sort.Strings(c)
	if len(c) == 0 {
		return "", fmt.Errorf("no Debian template available via pveam")
	}
	if err := runLive("pveam", "download", st, c[len(c)-1]); err != nil {
		return "", err
	}
	if t := pick(); t != "" {
		return t, nil
	}
	return "", fmt.Errorf("template download failed")
}

func pctExecLive(vmid int, args ...string) error {
	cmd := exec.Command("pct", append([]string{"exec", strconv.Itoa(vmid), "--"}, args...)...)
	cmd.Stdout, cmd.Stderr, cmd.Stdin = os.Stdout, os.Stderr, os.Stdin
	return cmd.Run()
}

func deploySingle(m *Manifest, opt DeployOptions, bundle string, updateProject bool) {
	if os.Geteuid() != 0 {
		fatalf("deploy must run as root")
	}
	root := filepath.Join(lucyRoot, m.Project)
	var st DeployState
	existing := readJSON(filepath.Join(root, "deploy.json"), &st) == nil
	if existing && st.Backend != "single" {
		fatalf("project %q is deployed in %s mode on this host; destroy it first or deploy with --mode multi", m.Project, st.Backend)
	}
	if existing && !opt.Replace {
		fatalf("project %q is already deployed (CT %d). Use --replace to update it in place (data is kept) or 'lucy-rt destroy %s --purge'", m.Project, st.Single.VMID, m.Project)
	}
	fmt.Printf("==> lucy deploy: project %q, %d services, mode single (one Proxmox LXC, services run %s inside)\n", m.Project, len(m.Services), opt.Inner)
	for _, w := range m.Warnings {
		fmt.Printf("    warning: %s\n", w)
	}
	pb := &pctBackend{}
	pb.storageType = storageType(opt.Storage)
	if pb.storageType == "" {
		fatalf("storage %q not found", opt.Storage)
	}
	for _, mod := range []string{"nf_tables", "nft_chain_nat", "nft_compat", "nf_nat", "nf_conntrack", "xt_addrtype",
		"xt_conntrack", "xt_MASQUERADE", "xt_nat", "iptable_nat", "iptable_filter", "ip6table_nat", "veth", "bridge", "overlay"} {
		run("modprobe", mod)
	}
	var vmid int
	if existing {
		vmid = st.Single.VMID
	} else {
		used := usedVMIDs()
		vmid = opt.VMIDBase
		if vmid == 0 {
			for vmid = 9000; used[vmid]; vmid++ {
			}
		} else if used[vmid] {
			fatalf("VMID %d is in use", vmid)
		}
		tmpl, err := findDebianTemplate()
		if err != nil {
			fatalf("template: %v", err)
		}
		mem := opt.Memory
		if mem <= 0 {
			mem = (&deployer{st: &DeployState{Options: opt}}).memDefault()
		}
		cores := opt.Cores
		if cores <= 0 {
			cores = runtime.NumCPU()
		}
		var imgBytes int64
		for _, img := range m.Images {
			imgBytes += img.Size
		}
		rootfs := opt.Storage + ":0"
		if pb.storageType != "dir" && pb.storageType != "zfspool" && pb.storageType != "btrfs" {
			gb := opt.DiskGB
			if gb <= 0 {
				gb = int(imgBytes*3/(1<<30)) + 16
			}
			rootfs = fmt.Sprintf("%s:%d", opt.Storage, gb)
		}
		net := fmt.Sprintf("name=eth0,bridge=%s,hwaddr=%s,firewall=0", opt.LanBridge, macFor(m.Project, "_single"))
		if opt.LanIP == "" || opt.LanIP == "dhcp" {
			net += ",ip=dhcp"
		} else {
			net += ",ip=" + opt.LanIP
			if opt.LanGW != "" {
				net += ",gw=" + opt.LanGW
			}
		}
		step("creating project container CT %d from %s", vmid, tmpl)
		args := []string{"create", strconv.Itoa(vmid), tmpl, "--hostname", sanitizeHostname(m.Project),
			"--unprivileged", "0", "--features", "nesting=1", "--memory", strconv.Itoa(mem), "--swap", strconv.Itoa(opt.Swap),
			"--cores", strconv.Itoa(cores), "--rootfs", rootfs, "--net0", net, "--onboot", "1",
			"--tags", "lucy;" + tagSafe(m.Project), "--description", fmt.Sprintf("lucy: compose project %s (%d services, no Docker)", m.Project, len(m.Services))}
		if out, err := runOut("pct", args...); err != nil {
			fatalf("pct create: %v\n%s", err, out)
		}
		os.MkdirAll(root, 0755)
		st = DeployState{Project: m.Project, Backend: "single", Root: root, Containers: map[string]*DeployCT{},
			Single: &DeployCT{Service: "_project", LXCName: strconv.Itoa(vmid), VMID: vmid}, Options: opt}
		writeJSONAtomic(filepath.Join(root, "deploy.json"), &st)
		installHostRuntime(root, bundle) // so a half-finished deploy can still be destroyed
	}
	if ok, _ := lxcInfo(strconv.Itoa(vmid)); !ok {
		if err := run("pct", "start", strconv.Itoa(vmid)); err != nil {
			fatalf("start CT %d: %v", vmid, err)
		}
	}
	step("waiting for CT %d network", vmid)
	if !waitFor(120*time.Second, func() bool {
		return exec.Command("pct", "exec", strconv.Itoa(vmid), "--", "sh", "-c", "ip -4 route | grep -q default && getent hosts deb.debian.org >/dev/null").Run() == nil
	}) {
		fmt.Println("    warning: no internet access detected inside the CT (package installation may fail)")
	}
	step("copying bundle into CT %d", vmid)
	tar := exec.Command("tar", "-C", bundle, "-cf", "-", ".")
	push := exec.Command("pct", "exec", strconv.Itoa(vmid), "--", "sh", "-c", "rm -rf /root/lucy-bundle && mkdir -p /root/lucy-bundle && tar -x -C /root/lucy-bundle")
	pipe, _ := tar.StdoutPipe()
	push.Stdin = pipe
	push.Stderr = os.Stderr
	if err := push.Start(); err != nil {
		fatalf("%v", err)
	}
	if err := tar.Run(); err != nil {
		fatalf("tar: %v", err)
	}
	if err := push.Wait(); err != nil {
		fatalf("copy into CT failed: %v", err)
	}
	step("installing inside CT %d", vmid)
	inner := []string{"/root/lucy-bundle/bin/lucy-rt", "deploy", "--bundle", "/root/lucy-bundle", "--backend", opt.Inner}
	if existing {
		inner = append(inner, "--replace")
	}
	if updateProject {
		inner = append(inner, "--update-project")
	}
	if opt.NoStart {
		inner = append(inner, "--no-start")
	}
	err := pctExecLive(vmid, inner...)
	exec.Command("pct", "exec", strconv.Itoa(vmid), "--", "rm", "-rf", "/root/lucy-bundle").Run()
	if err != nil {
		fatalf("deployment inside CT %d failed: %v", vmid, err)
	}
	// host-side bookkeeping so lucy-rt status/logs/exec/destroy work from the host
	dst := installHostRuntime(root, bundle)
	if out, err := runOut("pct", "exec", strconv.Itoa(vmid), "--", "sh", "-c", "ip -4 -o addr show dev eth0 | awk '{print $4}' | cut -d/ -f1 | head -1"); err == nil {
		st.LanIP = strings.TrimSpace(out)
	}
	writeJSONAtomic(filepath.Join(root, "deploy.json"), &st)
	if strings.HasPrefix(bundle, filepath.Join(lucyRoot, ".bundles")+"/") {
		os.RemoveAll(bundle)
	}
	fmt.Printf("\n==> project %s runs in CT %d (%s). Manage it from this host with:\n", m.Project, vmid, st.LanIP)
	fmt.Printf("      %s status %s | logs %s <service> | exec %s <service> -- sh | destroy %s --purge\n", dst, m.Project, m.Project, m.Project, m.Project)
}

// proxySingle forwards a host-side command into the project CT. Returns
// false if the project is not a single-mode deployment.
func proxySingle(cmd string, args []string) bool {
	if fileExists("/.lucy") || !fileExists(lucyRoot) {
		return false
	}
	var project string
	rest := args
	if len(args) > 0 && fileExists(filepath.Join(lucyRoot, args[0], "deploy.json")) {
		project, rest = args[0], args[1:]
	} else {
		ents, _ := os.ReadDir(lucyRoot)
		var found []string
		for _, e := range ents {
			if fileExists(filepath.Join(lucyRoot, e.Name(), "deploy.json")) {
				found = append(found, e.Name())
			}
		}
		if len(found) != 1 {
			return false
		}
		project = found[0]
	}
	var st DeployState
	if readJSON(filepath.Join(lucyRoot, project, "deploy.json"), &st) != nil || st.Backend != "single" || st.Single == nil {
		return false
	}
	vmid := st.Single.VMID
	if cmd == "destroy" || cmd == "rm" {
		purge := false
		for _, a := range rest {
			if a == "--purge" || a == "--volumes" {
				purge = true
			}
		}
		if purge {
			step("destroying project container CT %d (all data)", vmid)
			run("pct", "stop", strconv.Itoa(vmid))
			if err := run("pct", "destroy", strconv.Itoa(vmid), "--purge", "1", "--force", "1"); err != nil {
				fatalf("%v", err)
			}
			os.RemoveAll(filepath.Join(lucyRoot, project))
			fmt.Println("==> removed")
			os.Exit(0)
		}
	}
	if ok, _ := lxcInfo(strconv.Itoa(vmid)); !ok {
		if cmd == "up" || cmd == "start" {
			run("pct", "start", strconv.Itoa(vmid))
			waitFor(60*time.Second, func() bool {
				return exec.Command("pct", "exec", strconv.Itoa(vmid), "--", "true").Run() == nil
			})
		} else {
			fatalf("project CT %d is not running (start it with: pct start %d)", vmid, vmid)
		}
	}
	inner := append([]string{"exec", strconv.Itoa(vmid), "--", filepath.Join(lucyRoot, project, "bin", "lucy-rt"), cmd, project}, rest...)
	c := exec.Command("pct", inner...)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	err := c.Run()
	if cmd == "destroy" || cmd == "rm" {
		fmt.Printf("==> services removed inside CT %d; volumes kept there. 'lucy-rt destroy %s --purge' removes the CT.\n", vmid, project)
	}
	if ee, ok := err.(*exec.ExitError); ok {
		os.Exit(ee.ExitCode())
	}
	os.Exit(0)
	return true
}

func installHostRuntime(root, bundle string) string {
	os.MkdirAll(filepath.Join(root, "bin"), 0755)
	copyFile(filepath.Join(bundle, "manifest.json"), filepath.Join(root, "manifest.json"))
	self, _ := os.Executable()
	dst := filepath.Join(root, "bin", "lucy-rt")
	if abs, _ := filepath.EvalSymlinks(self); abs != dst {
		copyFile(self, dst+".new")
		os.Chmod(dst+".new", 0755)
		os.Rename(dst+".new", dst)
	}
	return dst
}
