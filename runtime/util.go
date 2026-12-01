package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func writeJSONAtomic(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func nowRFC() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func shortHash(s string, n int) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])[:n]
}

func fatalf(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "lucy: "+format+"\n", a...)
	os.Exit(1)
}

func run(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func runOut(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func runLive(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func fileExists(p string) bool { _, err := os.Lstat(p); return err == nil }

func isDirEmpty(p string) bool {
	f, err := os.Open(p)
	if err != nil {
		return true
	}
	defer f.Close()
	names, _ := f.Readdirnames(1)
	return len(names) == 0
}

// ---------------------------------------------------------------------------
// capabilities
// ---------------------------------------------------------------------------

var capNames = map[string]int{
	"CHOWN": 0, "DAC_OVERRIDE": 1, "DAC_READ_SEARCH": 2, "FOWNER": 3, "FSETID": 4, "KILL": 5,
	"SETGID": 6, "SETUID": 7, "SETPCAP": 8, "LINUX_IMMUTABLE": 9, "NET_BIND_SERVICE": 10,
	"NET_BROADCAST": 11, "NET_ADMIN": 12, "NET_RAW": 13, "IPC_LOCK": 14, "IPC_OWNER": 15,
	"SYS_MODULE": 16, "SYS_RAWIO": 17, "SYS_CHROOT": 18, "SYS_PTRACE": 19, "SYS_PACCT": 20,
	"SYS_ADMIN": 21, "SYS_BOOT": 22, "SYS_NICE": 23, "SYS_RESOURCE": 24, "SYS_TIME": 25,
	"SYS_TTY_CONFIG": 26, "MKNOD": 27, "LEASE": 28, "AUDIT_WRITE": 29, "AUDIT_CONTROL": 30,
	"SETFCAP": 31, "MAC_OVERRIDE": 32, "MAC_ADMIN": 33, "SYSLOG": 34, "WAKE_ALARM": 35,
	"BLOCK_SUSPEND": 36, "AUDIT_READ": 37, "PERFMON": 38, "BPF": 39, "CHECKPOINT_RESTORE": 40,
}

var dockerDefaultCaps = []string{"CHOWN", "DAC_OVERRIDE", "FSETID", "FOWNER", "MKNOD", "NET_RAW",
	"SETGID", "SETUID", "SETFCAP", "SETPCAP", "NET_BIND_SERVICE", "SYS_CHROOT", "KILL", "AUDIT_WRITE"}

func normCap(c string) string {
	c = strings.ToUpper(strings.TrimSpace(c))
	return strings.TrimPrefix(c, "CAP_")
}

// computeCaps returns the docker-equivalent capability set.
func computeCaps(add, drop []string) []string {
	set := map[string]bool{}
	for _, c := range dockerDefaultCaps {
		set[c] = true
	}
	for _, c := range add {
		c = normCap(c)
		if c == "ALL" {
			for n := range capNames {
				set[n] = true
			}
			continue
		}
		set[c] = true
	}
	for _, c := range drop {
		c = normCap(c)
		if c == "ALL" {
			set = map[string]bool{}
			for _, a := range add {
				if normCap(a) != "ALL" {
					set[normCap(a)] = true
				}
			}
			continue
		}
		delete(set, c)
	}
	var out []string
	for c := range set {
		if _, ok := capNames[c]; ok {
			out = append(out, c)
		}
	}
	return out
}

func lastCap() int {
	b, err := os.ReadFile("/proc/sys/kernel/cap_last_cap")
	if err != nil {
		return 40
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return 40
	}
	return n
}

// dropBoundingSet drops every capability not in keep from the bounding set of
// the calling thread (the caller must hold runtime.LockOSThread and exec soon).
func dropBoundingSet(keep []string) error {
	k := map[int]bool{}
	for _, c := range keep {
		if n, ok := capNames[normCap(c)]; ok {
			k[n] = true
		}
	}
	last := lastCap()
	for i := 0; i <= last; i++ {
		if k[i] {
			continue
		}
		if err := unix.Prctl(unix.PR_CAPBSET_DROP, uintptr(i), 0, 0, 0); err != nil && err != unix.EINVAL {
			return fmt.Errorf("capbset drop %d: %v", i, err)
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// signals
// ---------------------------------------------------------------------------

var sigNames = map[string]syscall.Signal{
	"HUP": syscall.SIGHUP, "INT": syscall.SIGINT, "QUIT": syscall.SIGQUIT, "ILL": syscall.SIGILL,
	"TRAP": syscall.SIGTRAP, "ABRT": syscall.SIGABRT, "BUS": syscall.SIGBUS, "FPE": syscall.SIGFPE,
	"KILL": syscall.SIGKILL, "USR1": syscall.SIGUSR1, "SEGV": syscall.SIGSEGV, "USR2": syscall.SIGUSR2,
	"PIPE": syscall.SIGPIPE, "ALRM": syscall.SIGALRM, "TERM": syscall.SIGTERM, "CHLD": syscall.SIGCHLD,
	"CONT": syscall.SIGCONT, "STOP": syscall.SIGSTOP, "TSTP": syscall.SIGTSTP, "TTIN": syscall.SIGTTIN,
	"TTOU": syscall.SIGTTOU, "URG": syscall.SIGURG, "XCPU": syscall.SIGXCPU, "XFSZ": syscall.SIGXFSZ,
	"VTALRM": syscall.SIGVTALRM, "PROF": syscall.SIGPROF, "WINCH": syscall.SIGWINCH, "IO": syscall.SIGIO,
	"PWR": syscall.SIGPWR, "SYS": syscall.SIGSYS,
}

func parseSignal(s string) syscall.Signal {
	s = strings.ToUpper(strings.TrimSpace(s))
	if s == "" {
		return syscall.SIGTERM
	}
	if n, err := strconv.Atoi(s); err == nil {
		return syscall.Signal(n)
	}
	s = strings.TrimPrefix(s, "SIG")
	if strings.HasPrefix(s, "RTMIN") || strings.HasPrefix(s, "RTMAX") {
		base := 34
		if strings.HasPrefix(s, "RTMAX") {
			base = 64
		}
		rest := s[5:]
		off := 0
		if rest != "" {
			off, _ = strconv.Atoi(rest)
		}
		return syscall.Signal(base + off)
	}
	if sig, ok := sigNames[s]; ok {
		return sig
	}
	return syscall.SIGTERM
}

// ---------------------------------------------------------------------------
// users (resolved against the container's own /etc/passwd + /etc/group)
// ---------------------------------------------------------------------------

type userInfo struct {
	UID, GID int
	Home     string
	Groups   []int
	Name     string
}

func parseColonFile(path string) [][]string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out [][]string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, strings.Split(line, ":"))
	}
	return out
}

func lookupGroup(root, g string) (int, bool) {
	if n, err := strconv.Atoi(g); err == nil {
		return n, true
	}
	for _, f := range parseColonFile(filepath.Join(root, "etc/group")) {
		if len(f) >= 3 && f[0] == g {
			n, err := strconv.Atoi(f[2])
			return n, err == nil
		}
	}
	return 0, false
}

// resolveUser implements docker's "user[:group]" semantics.
func resolveUser(root, spec string, groupAdd []string) (*userInfo, error) {
	u := &userInfo{UID: 0, GID: 0, Home: "/root", Name: "root"}
	userPart, groupPart := spec, ""
	if i := strings.Index(spec, ":"); i >= 0 {
		userPart, groupPart = spec[:i], spec[i+1:]
	}
	passwd := parseColonFile(filepath.Join(root, "etc/passwd"))
	found := false
	if userPart == "" {
		userPart = "0"
	}
	if n, err := strconv.Atoi(userPart); err == nil {
		u.UID, u.GID, u.Name = n, n, ""
		if n == 0 {
			u.GID = 0
		}
		for _, f := range passwd {
			if len(f) >= 7 && f[2] == userPart {
				u.Name, u.Home = f[0], f[5]
				if g, err := strconv.Atoi(f[3]); err == nil {
					u.GID = g
				}
				found = true
				break
			}
		}
		if !found {
			u.Home = "/"
			if n == 0 {
				u.Home = "/root"
			}
			u.GID = 0
			if n != 0 {
				u.GID = n
			}
		}
	} else {
		for _, f := range passwd {
			if len(f) >= 7 && f[0] == userPart {
				u.Name, u.Home = f[0], f[5]
				u.UID, _ = strconv.Atoi(f[2])
				u.GID, _ = strconv.Atoi(f[3])
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("unable to find user %s: no matching entries in passwd file", userPart)
		}
	}
	if groupPart != "" {
		g, ok := lookupGroup(root, groupPart)
		if !ok {
			return nil, fmt.Errorf("unable to find group %s", groupPart)
		}
		u.GID = g
	}
	// supplementary groups: those listing the user by name
	seen := map[int]bool{}
	if u.Name != "" && groupPart == "" {
		for _, f := range parseColonFile(filepath.Join(root, "etc/group")) {
			if len(f) < 4 {
				continue
			}
			for _, m := range strings.Split(f[3], ",") {
				if m == u.Name {
					if n, err := strconv.Atoi(f[2]); err == nil && !seen[n] {
						seen[n] = true
						u.Groups = append(u.Groups, n)
					}
				}
			}
		}
	}
	for _, g := range groupAdd {
		if n, ok := lookupGroup(root, g); ok && !seen[n] {
			seen[n] = true
			u.Groups = append(u.Groups, n)
		}
	}
	if !seen[u.GID] {
		u.Groups = append([]int{u.GID}, u.Groups...)
	}
	return u, nil
}

// ---------------------------------------------------------------------------
// rlimits
// ---------------------------------------------------------------------------

var rlimitNames = map[string]int{
	"core": unix.RLIMIT_CORE, "cpu": unix.RLIMIT_CPU, "data": unix.RLIMIT_DATA, "fsize": unix.RLIMIT_FSIZE,
	"locks": unix.RLIMIT_LOCKS, "memlock": unix.RLIMIT_MEMLOCK, "msgqueue": unix.RLIMIT_MSGQUEUE,
	"nice": unix.RLIMIT_NICE, "nofile": unix.RLIMIT_NOFILE, "nproc": unix.RLIMIT_NPROC,
	"rss": unix.RLIMIT_RSS, "rtprio": unix.RLIMIT_RTPRIO, "rttime": unix.RLIMIT_RTTIME,
	"sigpending": unix.RLIMIT_SIGPENDING, "stack": unix.RLIMIT_STACK, "as": unix.RLIMIT_AS,
}

func applyRlimits(lims map[string][2]int64) {
	for name, v := range lims {
		res, ok := rlimitNames[strings.ToLower(name)]
		if !ok {
			continue
		}
		conv := func(x int64) uint64 {
			if x < 0 {
				return unix.RLIM_INFINITY
			}
			return uint64(x)
		}
		rl := unix.Rlimit{Cur: conv(v[0]), Max: conv(v[1])}
		if err := unix.Setrlimit(res, &rl); err != nil {
			fmt.Fprintf(os.Stderr, "lucy: setrlimit %s: %v\n", name, err)
		}
	}
}

// envGet returns the value of key from a KEY=VAL list.
func envGet(env []string, key string) (string, bool) {
	for i := len(env) - 1; i >= 0; i-- {
		if strings.HasPrefix(env[i], key+"=") {
			return env[i][len(key)+1:], true
		}
	}
	return "", false
}

// envMerge overlays b on a (KEY=VAL lists), keeping a's order.
func envMerge(a, b []string) []string {
	idx := map[string]int{}
	out := []string{}
	add := func(kv string) {
		k := kv
		if i := strings.Index(kv, "="); i >= 0 {
			k = kv[:i]
		}
		if j, ok := idx[k]; ok {
			out[j] = kv
			return
		}
		idx[k] = len(out)
		out = append(out, kv)
	}
	for _, kv := range a {
		add(kv)
	}
	for _, kv := range b {
		add(kv)
	}
	return out
}

func lookPath(file string, env []string) (string, error) {
	if strings.Contains(file, "/") {
		return file, nil
	}
	path, ok := envGet(env, "PATH")
	if !ok {
		path = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	}
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			dir = "."
		}
		p := filepath.Join(dir, file)
		st, err := os.Stat(p)
		if err == nil && !st.IsDir() && st.Mode()&0111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("exec: %q: executable file not found in $PATH", file)
}

// bootID returns the host boot epoch (seconds). LXC virtualises boot_id per
// container, but CLOCK_BOOTTIME is shared by every container on the host.
func bootID() string {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts); err != nil {
		return ""
	}
	return strconv.FormatInt(time.Now().Unix()-ts.Sec, 10)
}

func sameBoot(a, b string) bool {
	x, err1 := strconv.ParseInt(a, 10, 64)
	y, err2 := strconv.ParseInt(b, 10, 64)
	if err1 != nil || err2 != nil {
		return false
	}
	d := x - y
	return d > -120 && d < 120
}
