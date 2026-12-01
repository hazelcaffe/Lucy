package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

const configPath = "/.lucy/svc/config.json"

// ExecSpec describes a process to start inside the container with
// docker-equivalent credentials and capabilities.
type ExecSpec struct {
	Argv       []string            `json:"argv"`
	Env        []string            `json:"env"`
	User       string              `json:"user"`
	GroupAdd   []string            `json:"group_add"`
	WorkDir    string              `json:"workdir"`
	Caps       []string            `json:"caps"`
	Privileged bool                `json:"privileged"`
	NoNewPrivs bool                `json:"no_new_privs"`
	Rlimits    map[string][2]int64 `json:"rlimits"`
	Setsid     bool                `json:"setsid"`
	Tty        bool                `json:"tty"`
	NetnsPath  string              `json:"netns_path"`
	Hostname   string              `json:"hostname"`
	FreshProc  bool                `json:"fresh_proc"`
	Domainname string              `json:"domainname"`
}

func encodeSpec(s *ExecSpec) string {
	b, _ := json.Marshal(s)
	return base64.StdEncoding.EncodeToString(b)
}

// helperMain is run as "lucy-rt _exec" with LUCY_EXEC_SPEC in the env.
// It applies credentials on a locked OS thread and execve()s the target.
func helperMain() {
	runtime.LockOSThread()
	raw := os.Getenv("LUCY_EXEC_SPEC")
	os.Unsetenv("LUCY_EXEC_SPEC")
	b, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		fmt.Fprintln(os.Stderr, "lucy: bad exec spec")
		os.Exit(126)
	}
	var s ExecSpec
	if err := json.Unmarshal(b, &s); err != nil {
		fmt.Fprintln(os.Stderr, "lucy: bad exec spec:", err)
		os.Exit(126)
	}
	execSpecNow(&s)
}

// execSpecNow never returns.
func execSpecNow(s *ExecSpec) {
	runtime.LockOSThread()
	if len(s.Argv) == 0 {
		fmt.Fprintln(os.Stderr, "lucy: no command specified")
		os.Exit(126)
	}
	if s.NetnsPath != "" {
		fd, err := unix.Open(s.NetnsPath, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err == nil {
			err = unix.Setns(fd, unix.CLONE_NEWNET)
			unix.Close(fd)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "lucy: join netns %s: %v\n", s.NetnsPath, err)
			os.Exit(126)
		}
	}
	if s.Hostname != "" {
		// private UTS namespace per process (native backend): same hostname
		// for every process of the service, host untouched
		if err := unix.Unshare(unix.CLONE_NEWUTS); err == nil {
			unix.Sethostname([]byte(s.Hostname))
			if s.Domainname != "" {
				unix.Setdomainname([]byte(s.Domainname))
			}
		}
	}
	if s.FreshProc && os.Getpid() == 1 {
		freshProc()
	}
	applyRlimits(s.Rlimits)
	u, err := resolveUser("/", s.User, s.GroupAdd)
	if err != nil {
		fmt.Fprintln(os.Stderr, "lucy:", err)
		os.Exit(126)
	}
	env := s.Env
	if _, ok := envGet(env, "PATH"); !ok {
		env = append(env, "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	}
	if _, ok := envGet(env, "HOME"); !ok {
		env = append(env, "HOME="+u.Home)
	}
	wd := s.WorkDir
	if wd == "" {
		wd = "/"
	}
	if _, err := os.Stat(wd); err != nil {
		os.MkdirAll(wd, 0755)
	}
	if err := os.Chdir(wd); err != nil {
		fmt.Fprintf(os.Stderr, "lucy: chdir %s: %v\n", wd, err)
		os.Exit(126)
	}
	if s.Setsid {
		unix.Setsid()
	}
	if s.Tty {
		unix.IoctlSetInt(0, unix.TIOCSCTTY, 0)
	}
	if s.NoNewPrivs {
		unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0)
	}
	if !s.Privileged {
		if err := dropBoundingSet(s.Caps); err != nil {
			fmt.Fprintln(os.Stderr, "lucy:", err)
		}
	}
	if u.UID != 0 || u.GID != 0 {
		chownStdio(u.UID, u.GID)
	}
	if err := syscall.Setgroups(u.Groups); err != nil {
		fmt.Fprintln(os.Stderr, "lucy: setgroups:", err)
		os.Exit(126)
	}
	if err := syscall.Setgid(u.GID); err != nil {
		fmt.Fprintln(os.Stderr, "lucy: setgid:", err)
		os.Exit(126)
	}
	if err := syscall.Setuid(u.UID); err != nil {
		fmt.Fprintln(os.Stderr, "lucy: setuid:", err)
		os.Exit(126)
	}
	// restore default signal dispositions/mask for the new image
	signal.Reset()
	path, err := lookPath(s.Argv[0], env)
	if err != nil {
		fmt.Fprintln(os.Stderr, "lucy:", err)
		os.Exit(127)
	}
	err = syscall.Exec(path, s.Argv, env)
	fmt.Fprintf(os.Stderr, "lucy: exec %s: %v\n", path, err)
	if err == syscall.ENOENT {
		os.Exit(127)
	}
	os.Exit(126)
}

func loadRunConfig() (*RunConfig, error) {
	var c RunConfig
	if p := os.Getenv("LUCY_CONFIG"); p != "" {
		return &c, readJSON(p, &c)
	}
	return &c, readJSON(configPath, &c)
}

func specFromConfig(c *RunConfig) *ExecSpec {
	s := &ExecSpec{
		Argv: c.Argv, Env: c.Env, User: c.User, GroupAdd: c.GroupAdd, WorkDir: c.WorkingDir,
		Caps: c.Caps, Privileged: c.Privileged, NoNewPrivs: c.NoNewPrivs, Rlimits: c.Rlimits,
	}
	if c.Net.Mode == "netns" {
		s.NetnsPath = c.Net.NetnsPath
	}
	if c.UTS == "helper" {
		s.Hostname, s.Domainname = c.Hostname, c.Domainname
	}
	return s
}

// execMain implements "lucy-rt exec" (run inside the container through
// lxc-attach): docker-exec semantics using the container's configuration.
func execMain(args []string) {
	c, err := loadRunConfig()
	if err != nil {
		fatalf("load config: %v", err)
	}
	s := specFromConfig(c)
	tty := false
	var extraEnv []string
	i := 0
	for ; i < len(args); i++ {
		a := args[i]
		next := func() string {
			i++
			if i >= len(args) {
				fatalf("missing value for %s", a)
			}
			return args[i]
		}
		switch {
		case a == "--":
			i++
			goto done
		case a == "-u" || a == "--user":
			s.User = next()
		case a == "-w" || a == "--workdir":
			s.WorkDir = next()
		case a == "-e" || a == "--env":
			extraEnv = append(extraEnv, next())
		case a == "-t" || a == "--tty":
			tty = true
		case a == "--privileged":
			s.Privileged = true
		case a == "--spec":
			b, err := base64.StdEncoding.DecodeString(next())
			if err != nil {
				fatalf("bad spec")
			}
			var x struct {
				User       string   `json:"user"`
				WorkDir    string   `json:"workdir"`
				Env        []string `json:"env"`
				Tty        bool     `json:"tty"`
				Privileged bool     `json:"privileged"`
				Argv       []string `json:"argv"`
			}
			json.Unmarshal(b, &x)
			if x.User != "" {
				s.User = x.User
			}
			if x.WorkDir != "" {
				s.WorkDir = x.WorkDir
			}
			extraEnv = append(extraEnv, x.Env...)
			tty = tty || x.Tty
			s.Privileged = s.Privileged || x.Privileged
			if len(x.Argv) > 0 {
				s.Argv = x.Argv
				i = len(args)
				goto done
			}
		case strings.HasPrefix(a, "-"):
			fatalf("unknown exec flag %s", a)
		default:
			goto done
		}
	}
done:
	if i < len(args) {
		s.Argv = args[i:]
	}
	if len(s.Argv) == 0 {
		fatalf("no command")
	}
	hn, _ := os.Hostname()
	s.Env = envMerge(append([]string{"HOSTNAME=" + hn}, c.Env...), extraEnv)
	if !tty {
		execSpecNow(s)
	}
	// TTY requested: run the helper on a fresh pty and relay.
	s.Setsid, s.Tty = true, true
	self, _ := os.Executable()
	cmd := newHelperCmd(self, s)
	ptmx, err := pty.Start(cmd)
	if err != nil {
		fatalf("pty: %v", err)
	}
	go io.Copy(ptmx, os.Stdin)
	io.Copy(os.Stdout, ptmx)
	err = cmd.Wait()
	if ee, ok := err.(interface{ ExitCode() int }); ok {
		os.Exit(ee.ExitCode())
	}
	os.Exit(0)
}

// freshProc gives PID 1 of a new pid namespace its own /proc (like runc):
// private mount namespace, new procfs, kernel knobs read-only.
func freshProc() {
	if err := unix.Unshare(unix.CLONE_NEWNS); err != nil {
		fmt.Fprintln(os.Stderr, "lucy: unshare mount ns:", err)
		return
	}
	unix.Mount("", "/", "", unix.MS_REC|unix.MS_SLAVE, "")
	if err := unix.Mount("proc", "/proc", "proc", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, ""); err != nil {
		fmt.Fprintln(os.Stderr, "lucy: mount /proc:", err)
		return
	}
	for _, p := range []string{"/proc/sys", "/proc/sysrq-trigger", "/proc/irq", "/proc/bus", "/proc/fs"} {
		if _, err := os.Stat(p); err != nil {
			continue
		}
		if unix.Mount(p, p, "", unix.MS_BIND|unix.MS_REC, "") == nil {
			unix.Mount(p, p, "", unix.MS_BIND|unix.MS_REMOUNT|unix.MS_RDONLY|unix.MS_REC, "")
		}
	}
}

// chownStdio hands stdio pipes/sockets/ptys to the target user, like runc,
// so that reopening /dev/stdout or /proc/self/fd/N works for non-root apps
// (e.g. nginx images link error.log to /dev/stderr).
func chownStdio(uid, gid int) {
	for fd := 0; fd <= 2; fd++ {
		var st unix.Stat_t
		if unix.Fstat(fd, &st) != nil {
			continue
		}
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFIFO, unix.S_IFSOCK:
			unix.Fchown(fd, uid, gid)
		case unix.S_IFCHR:
			if maj := unix.Major(uint64(st.Rdev)); maj >= 136 && maj <= 143 { // pty slaves
				unix.Fchown(fd, uid, gid)
			}
		}
	}
}
