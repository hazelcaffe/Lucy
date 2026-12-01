package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

const svcDir = "/.lucy/svc"
const stateDir = "/.lucy/state"
const allDir = "/.lucy/all"

// ---------------------------------------------------------------------------
// process table + reaper (we are PID 1: every child must be reaped here)
// ---------------------------------------------------------------------------

type procTable struct {
	mu      sync.Mutex
	waiters map[int]chan unix.WaitStatus
}

var procs = &procTable{waiters: map[int]chan unix.WaitStatus{}}

func (p *procTable) start(fn func() (int, error)) (int, chan unix.WaitStatus, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pid, err := fn()
	if err != nil {
		return 0, nil, err
	}
	ch := make(chan unix.WaitStatus, 1)
	p.waiters[pid] = ch
	return pid, ch, nil
}

func (p *procTable) reapAll() {
	for {
		var ws unix.WaitStatus
		pid, err := unix.Wait4(-1, &ws, unix.WNOHANG, nil)
		if err == unix.EINTR {
			continue
		}
		if pid <= 0 || err != nil {
			return
		}
		p.mu.Lock()
		if ch, ok := p.waiters[pid]; ok {
			delete(p.waiters, pid)
			ch <- ws
		}
		p.mu.Unlock()
	}
}

func (p *procTable) loop() {
	ch := make(chan os.Signal, 128)
	signal.Notify(ch, syscall.SIGCHLD)
	t := time.NewTicker(2 * time.Second)
	for {
		select {
		case <-ch:
		case <-t.C:
		}
		p.reapAll()
	}
}

func newHelperCmd(self string, s *ExecSpec) *exec.Cmd {
	cmd := exec.Command(self, "_exec")
	cmd.Args[0] = "lucy-exec"
	cmd.Env = []string{"LUCY_EXEC_SPEC=" + encodeSpec(s)}
	return cmd
}

// spawnHelper starts the exec helper with the given stdio files.
func spawnHelper(s *ExecSpec, stdin, stdout, stderr *os.File, setctty bool) (int, chan unix.WaitStatus, error) {
	return spawnHelperNS(s, stdin, stdout, stderr, setctty, false)
}

// spawnHelperNS optionally starts the process as PID 1 of a new PID
// namespace - docker semantics: the application is PID 1 (s6-overlay and
// other init systems inside images require it).
func spawnHelperNS(s *ExecSpec, stdin, stdout, stderr *os.File, setctty, pidns bool) (int, chan unix.WaitStatus, error) {
	self, err := os.Executable()
	if err != nil {
		self = "/proc/self/exe"
	}
	return procs.start(func() (int, error) {
		attr := &os.ProcAttr{
			Env:   []string{"LUCY_EXEC_SPEC=" + encodeSpec(s)},
			Files: []*os.File{stdin, stdout, stderr},
			Sys:   &syscall.SysProcAttr{Setsid: setctty, Setctty: setctty, Ctty: 0},
		}
		if pidns {
			attr.Sys.Cloneflags = syscall.CLONE_NEWPID
			s2 := *s
			s2.FreshProc = true
			attr.Env = []string{"LUCY_EXEC_SPEC=" + encodeSpec(&s2)}
		}
		proc, err := os.StartProcess(self, []string{"lucy-exec", "_exec"}, attr)
		if err != nil && pidns {
			attr.Env = []string{"LUCY_EXEC_SPEC=" + encodeSpec(s)}
			ilog("cannot create a pid namespace (%v); running the app as a child of lucy-init", err)
			attr.Sys.Cloneflags = 0
			proc, err = os.StartProcess(self, []string{"lucy-exec", "_exec"}, attr)
		}
		if err != nil {
			return 0, err
		}
		pid := proc.Pid
		proc.Release()
		return pid, nil
	})
}

func exitCodeOf(ws unix.WaitStatus) int {
	if ws.Exited() {
		return ws.ExitStatus()
	}
	if ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return 255
}

// runCaptured runs a spec to completion capturing combined output.
func runCaptured(s *ExecSpec, timeout time.Duration) (int, string, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return -1, "", err
	}
	devnull, _ := os.Open(os.DevNull)
	defer devnull.Close()
	pid, ch, err := spawnHelper(s, devnull, w, w, false)
	w.Close()
	if err != nil {
		r.Close()
		return -1, "", err
	}
	outCh := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(io.LimitReader(r, 1<<20))
		io.Copy(io.Discard, r)
		r.Close()
		outCh <- string(b)
	}()
	var timer <-chan time.Time
	if timeout > 0 {
		timer = time.After(timeout)
	}
	select {
	case ws := <-ch:
		return exitCodeOf(ws), <-outCh, nil
	case <-timer:
		unix.Kill(pid, unix.SIGKILL)
		ws := <-ch
		_ = ws
		return -1, <-outCh, fmt.Errorf("timed out after %s", timeout)
	}
}

// ---------------------------------------------------------------------------
// logging (docker json-file compatible lines)
// ---------------------------------------------------------------------------

type logWriter struct {
	mu   sync.Mutex
	path string
	f    *os.File
	size int64
	max  int64
}

var clog *logWriter

func openLog(path string, max int64) *logWriter {
	if max <= 0 {
		max = 10 << 20
	}
	l := &logWriter{path: path, max: max}
	l.reopen()
	return l
}

func (l *logWriter) reopen() {
	if l.f != nil {
		l.f.Close()
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0640)
	if err != nil {
		l.f = nil
		return
	}
	st, _ := f.Stat()
	l.f = f
	if st != nil {
		l.size = st.Size()
	}
}

func (l *logWriter) write(stream, line string) {
	if l == nil {
		return
	}
	rec, _ := json.Marshal(map[string]string{"log": line, "stream": stream, "time": nowRFC()})
	rec = append(rec, '\n')
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f != nil {
		n, _ := l.f.Write(rec)
		l.size += int64(n)
		if l.size > l.max {
			os.Rename(l.path, l.path+".1")
			l.reopen()
			l.size = 0
		}
	}
	// best effort mirror to the LXC console, never blocking
	unix.Write(1, []byte(line))
}

func ilog(format string, a ...any) {
	msg := fmt.Sprintf("[lucy-init] "+format, a...)
	if !strings.HasSuffix(msg, "\n") {
		msg += "\n"
	}
	if clog != nil {
		clog.write("stderr", msg)
	} else {
		os.Stderr.WriteString(msg)
	}
}

func pumpLines(r io.Reader, stream string) {
	br := bufio.NewReaderSize(r, 16384)
	for {
		line, err := br.ReadSlice('\n')
		if len(line) > 0 {
			clog.write(stream, string(line))
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			return
		}
	}
}

// ---------------------------------------------------------------------------
// state
// ---------------------------------------------------------------------------

var stateMu sync.Mutex
var state = &RunState{Status: "created"}

func saveState(mut func(s *RunState)) {
	stateMu.Lock()
	defer stateMu.Unlock()
	if mut != nil {
		mut(state)
	}
	if state.Status == "exited" || state.Status == "starting" {
		state.Health = nil // a stopped/starting container is never "healthy"
	}
	dir := stateDir
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		dir = svcDir
	}
	writeJSONAtomic(filepath.Join(dir, "state.json"), state)
}

// ---------------------------------------------------------------------------
// main
// ---------------------------------------------------------------------------

func initMain() {
	cfg, err := loadRunConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "lucy-init: cannot load %s: %v\n", configPath, err)
		os.Exit(1)
	}
	unix.SetNonblock(1, true)
	os.MkdirAll(svcDir, 0755)
	clog = openLog(filepath.Join(svcDir, "container.log"), cfg.LogMax)
	saveState(func(s *RunState) {
		*s = RunState{Status: "starting", BootID: bootID(), StartedAt: nowRFC()}
	})
	unix.Umask(0022)

	sigs := make(chan os.Signal, 32)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGPWR, syscall.SIGHUP,
		syscall.SIGUSR1, syscall.SIGUSR2, syscall.SIGQUIT, syscall.SIGWINCH)
	go procs.loop()

	stopReq := make(chan struct{})
	var stopOnce sync.Once
	fwd := make(chan os.Signal, 32)
	go func() {
		for sig := range sigs {
			switch sig {
			case syscall.SIGTERM, syscall.SIGINT, syscall.SIGPWR:
				stopOnce.Do(func() { close(stopReq) })
			default:
				select {
				case fwd <- sig:
				default:
				}
			}
		}
	}()

	if os.Getpid() != 1 {
		// not PID 1 (native backend without pid namespaces): adopt orphans
		unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0)
	}
	if cfg.UTS == "own" {
		if cfg.Hostname != "" {
			unix.Sethostname([]byte(cfg.Hostname))
		}
		if cfg.Domainname != "" {
			unix.Setdomainname([]byte(cfg.Domainname))
		}
	}
	seedRun()
	devWritable()
	// docker's /dev has no /dev/log; systemd's private /dev links it to the
	// host journal, which breaks images that run their own syslog daemon
	if st, err := os.Lstat("/dev/log"); err == nil && (st.Mode()&os.ModeSymlink != 0 || st.Mode()&os.ModeSocket != 0) {
		os.Remove("/dev/log")
	}
	switch cfg.Net.Mode {
	case "managed":
		if err := setupNetwork(cfg); err != nil {
			ilog("network setup: %v", err)
		}
	case "netns":
		// processes join the target namespace in the exec helper
	}
	applySysctls(cfg)
	writeEtcFiles(cfg)
	for _, d := range cfg.MkDirs {
		os.MkdirAll(d, 0755)
	}
	for _, sl := range cfg.Symlinks {
		makeSymlink(sl[0], sl[1])
	}
	if cfg.DNS != nil && cfg.Net.Mode == "managed" {
		if err := startDNS(cfg); err != nil {
			ilog("embedded dns: %v", err)
		}
	}

	if !waitDeps(cfg, stopReq) {
		saveState(func(s *RunState) { s.Status = "exited"; s.FinishedAt = nowRFC() })
		os.Exit(0)
	}

	for _, ps := range cfg.Prestart {
		s := &ExecSpec{Argv: []string{"/bin/sh", "-c", ps}, Env: envMerge([]string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}, nil), User: "0", Privileged: true}
		if cfg.Net.Mode == "netns" {
			s.NetnsPath = cfg.Net.NetnsPath
		}
		code, out, err := runCaptured(s, 5*time.Minute)
		if out != "" {
			clog.write("stdout", out)
		}
		if err != nil || code != 0 {
			ilog("prestart %q failed: code=%d err=%v", ps, code, err)
		}
	}

	if cfg.Health != nil && len(cfg.Health.Test) > 0 {
		go healthLoop(cfg, stopReq)
	}

	if cfg.Idle || len(cfg.Argv) == 0 {
		saveState(func(s *RunState) { s.Status = "running"; s.Pid = 1; s.StartedAt = nowRFC() })
		<-stopReq
		saveState(func(s *RunState) { s.Status = "exited"; s.FinishedAt = nowRFC(); s.Pid = 0 })
		os.Exit(0)
	}

	restartCount := 0
	backoff := 100 * time.Millisecond
	for {
		started := time.Now()
		pid, ch, closer, err := startMain(cfg)
		if err != nil {
			ilog("start failed: %v", err)
			saveState(func(s *RunState) { s.Status = "exited"; s.ExitCode = 127; s.Error = err.Error(); s.FinishedAt = nowRFC() })
			os.Exit(127)
		}
		saveState(func(s *RunState) {
			s.Status = "running"
			s.Pid = pid
			s.StartedAt = started.UTC().Format(time.RFC3339Nano)
			s.RestartCount = restartCount
			s.Error = ""
		})
		stopping := false
		var ws unix.WaitStatus
		var killTimer <-chan time.Time
	wait:
		for {
			select {
			case ws = <-ch:
				break wait
			case sig := <-fwd:
				unix.Kill(pid, sig.(syscall.Signal))
			case <-stopReq:
				if !stopping {
					stopping = true
					stopReq = nil
					sig := parseSignal(cfg.StopSignal)
					ilog("stopping: sending %v to pid %d", sig, pid)
					unix.Kill(pid, sig)
					to := cfg.StopTimeout
					if to <= 0 {
						to = 10
					}
					killTimer = time.After(time.Duration(to * float64(time.Second)))
				}
			case <-killTimer:
				ilog("stop timeout reached, killing")
				unix.Kill(pid, unix.SIGKILL)
				killAll()
			}
		}
		code := exitCodeOf(ws)
		if closer != nil {
			closer()
		}
		killAll()
		finished := nowRFC()
		if stopping {
			saveState(func(s *RunState) { s.Status = "exited"; s.ExitCode = code; s.FinishedAt = finished; s.Pid = 0 })
			os.Exit(code)
		}
		restart := false
		pol := cfg.Restart
		switch {
		case pol == "always" || pol == "unless-stopped":
			restart = true
		case strings.HasPrefix(pol, "on-failure"):
			if code != 0 {
				restart = true
				if i := strings.Index(pol, ":"); i >= 0 {
					if max, err := strconv.Atoi(pol[i+1:]); err == nil && restartCount >= max {
						restart = false
					}
				}
			}
		}
		ilog("main process exited with code %d (restart policy %q, restart=%v)", code, pol, restart)
		if !restart {
			saveState(func(s *RunState) { s.Status = "exited"; s.ExitCode = code; s.FinishedAt = finished; s.Pid = 0 })
			os.Exit(code)
		}
		if time.Since(started) >= 10*time.Second {
			backoff = 100 * time.Millisecond
		}
		saveState(func(s *RunState) { s.Status = "restarting"; s.ExitCode = code; s.FinishedAt = finished; s.Pid = 0 })
		select {
		case <-time.After(backoff):
		case <-stopReq:
			saveState(func(s *RunState) { s.Status = "exited" })
			os.Exit(code)
		}
		backoff *= 2
		if backoff > time.Minute {
			backoff = time.Minute
		}
		restartCount++
	}
}

func startMain(cfg *RunConfig) (int, chan unix.WaitStatus, func(), error) {
	s := specFromConfig(cfg)
	hn := cfg.Hostname
	if hn == "" {
		hn, _ = os.Hostname()
	}
	s.Env = envMerge([]string{"HOSTNAME=" + hn}, cfg.Env)
	if _, ok := envGet(s.Env, "TERM"); !ok && cfg.Tty {
		s.Env = append(s.Env, "TERM=xterm")
	}
	if cfg.Tty {
		s.Setsid, s.Tty = false, false // Setsid/Setctty handled by SysProcAttr
		ptmx, tty, err := pty.Open()
		if err != nil {
			return 0, nil, nil, err
		}
		pty.Setsize(ptmx, &pty.Winsize{Rows: 24, Cols: 200})
		// like runc, the container's terminal is also its /dev/console
		if st, err := os.Lstat("/dev/console"); err != nil || st.Mode()&os.ModeSymlink != 0 {
			os.Remove("/dev/console")
			os.Symlink(tty.Name(), "/dev/console")
		}
		pid, ch, err := spawnHelperNS(s, tty, tty, tty, true, true)
		tty.Close()
		if err != nil {
			ptmx.Close()
			return 0, nil, nil, err
		}
		done := make(chan struct{})
		go func() { pumpLines(ptmx, "stdout"); close(done) }()
		return pid, ch, func() {
			select {
			case <-done:
			case <-time.After(500 * time.Millisecond):
			}
			ptmx.Close()
		}, nil
	}
	s.Setsid = true
	var stdin *os.File
	if cfg.Stdin {
		// keep stdin open but empty (like docker -i without attach)
		r, w, _ := os.Pipe()
		stdin = r
		_ = w // intentionally leaked open writer: never EOF
	} else {
		stdin, _ = os.Open(os.DevNull)
	}
	or, ow, _ := os.Pipe()
	er, ew, _ := os.Pipe()
	pid, ch, err := spawnHelperNS(s, stdin, ow, ew, false, true)
	ow.Close()
	ew.Close()
	if !cfg.Stdin {
		stdin.Close()
	}
	if err != nil {
		or.Close()
		er.Close()
		return 0, nil, nil, err
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { pumpLines(or, "stdout"); wg.Done() }()
	go func() { pumpLines(er, "stderr"); wg.Done() }()
	return pid, ch, func() {
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(500 * time.Millisecond):
		}
		or.Close()
		er.Close()
	}, nil
}

// seedRun restores the image's /run content when /run is a fresh tmpfs.
func seedRun() {
	seed := "/.lucy/run-seed"
	if !fileExists(seed) {
		return
	}
	filepath.Walk(seed, func(p string, info os.FileInfo, err error) error {
		if err != nil || p == seed {
			return nil
		}
		rel, _ := filepath.Rel(seed, p)
		dst := filepath.Join("/run", rel)
		if fileExists(dst) {
			return nil
		}
		st, _ := info.Sys().(*syscall.Stat_t)
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			if t, err := os.Readlink(p); err == nil {
				os.Symlink(t, dst)
			}
		case info.IsDir():
			os.Mkdir(dst, info.Mode().Perm())
		case info.Mode().IsRegular():
			if b, err := os.ReadFile(p); err == nil {
				os.WriteFile(dst, b, info.Mode().Perm())
			}
		default:
			return nil
		}
		if st != nil {
			os.Lchown(dst, int(st.Uid), int(st.Gid))
		}
		if info.Mode()&os.ModeSymlink == 0 {
			os.Chmod(dst, info.Mode())
		}
		return nil
	})
}

// descendants returns all processes below pid (via /proc ppid links).
func descendants(root int) []int {
	children := map[int][]int{}
	ents, _ := os.ReadDir("/proc")
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if err != nil {
			continue
		}
		s := string(b)
		f := strings.Fields(s[strings.LastIndex(s, ")")+1:])
		if len(f) > 1 {
			if pp, err := strconv.Atoi(f[1]); err == nil {
				children[pp] = append(children[pp], pid)
			}
		}
	}
	var out []int
	var walk func(int)
	walk = func(p int) {
		for _, c := range children[p] {
			out = append(out, c)
			walk(c)
		}
	}
	walk(root)
	return out
}

// killAll kills every process in the container except init itself.
func killAll() {
	if os.Getpid() != 1 {
		// no pid namespace: only our own descendants (we are a subreaper)
		for i := 0; i < 50; i++ {
			d := descendants(os.Getpid())
			if len(d) == 0 {
				return
			}
			for _, p := range d {
				unix.Kill(p, unix.SIGKILL)
			}
			procs.reapAll()
			time.Sleep(20 * time.Millisecond)
		}
		return
	}
	for i := 0; i < 50; i++ {
		ents, _ := os.ReadDir("/proc")
		left := 0
		for _, e := range ents {
			pid, err := strconv.Atoi(e.Name())
			if err != nil || pid == 1 {
				continue
			}
			// skip kernel threads / zombies already dead
			b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
			if err != nil {
				continue
			}
			if f := strings.Fields(string(b)[strings.LastIndex(string(b), ")")+1:]); len(f) > 0 && f[0] == "Z" {
				continue
			}
			left++
			unix.Kill(pid, unix.SIGKILL)
		}
		procs.reapAll()
		if left == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// ---------------------------------------------------------------------------
// files, sysctls, symlinks
// ---------------------------------------------------------------------------

func writeFileReplacing(path string, data []byte) {
	if st, err := os.Lstat(path); err == nil && st.Mode()&os.ModeSymlink != 0 {
		os.Remove(path)
	}
	os.MkdirAll(filepath.Dir(path), 0755)
	if err := os.WriteFile(path, data, 0644); err != nil {
		ilog("write %s: %v", path, err)
	}
}

func writeEtcFiles(cfg *RunConfig) {
	var b strings.Builder
	b.WriteString("127.0.0.1\tlocalhost\n::1\tlocalhost ip6-localhost ip6-loopback\nfe00::0\tip6-localnet\nff00::0\tip6-mcastprefix\nff02::1\tip6-allnodes\nff02::2\tip6-allrouters\n")
	for _, h := range cfg.Hosts {
		if h.IP == "" || len(h.Names) == 0 {
			continue
		}
		b.WriteString(h.IP + "\t" + strings.Join(h.Names, " ") + "\n")
	}
	writeFileReplacing("/etc/hosts", []byte(b.String()))
	if len(cfg.Resolv.Nameservers) > 0 {
		var r strings.Builder
		for _, ns := range cfg.Resolv.Nameservers {
			r.WriteString("nameserver " + ns + "\n")
		}
		if len(cfg.Resolv.Search) > 0 {
			r.WriteString("search " + strings.Join(cfg.Resolv.Search, " ") + "\n")
		}
		if len(cfg.Resolv.Options) > 0 {
			r.WriteString("options " + strings.Join(cfg.Resolv.Options, " ") + "\n")
		}
		writeFileReplacing("/etc/resolv.conf", []byte(r.String()))
	}
	if cfg.Hostname != "" {
		writeFileReplacing("/etc/hostname", []byte(cfg.Hostname+"\n"))
	}
}

func applySysctls(cfg *RunConfig) {
	for k, v := range cfg.Sysctls {
		p := "/proc/sys/" + strings.ReplaceAll(k, ".", "/")
		if err := os.WriteFile(p, []byte(v), 0644); err != nil {
			ilog("sysctl %s=%s: %v", k, v, err)
		}
	}
}

func makeSymlink(path, target string) {
	if st, err := os.Lstat(path); err == nil {
		if st.Mode()&os.ModeSymlink != 0 {
			if cur, _ := os.Readlink(path); cur == target {
				return
			}
		}
		if st.IsDir() {
			os.RemoveAll(path)
		} else {
			os.Remove(path)
		}
	}
	os.MkdirAll(filepath.Dir(path), 0755)
	if err := os.Symlink(target, path); err != nil {
		ilog("symlink %s -> %s: %v", path, target, err)
	}
}

// ---------------------------------------------------------------------------
// depends_on
// ---------------------------------------------------------------------------

func readDepState(name string) *RunState {
	var s RunState
	if err := readJSON(filepath.Join(allDir, name, "state.json"), &s); err != nil {
		return nil
	}
	return &s
}

func waitDeps(cfg *RunConfig, stop <-chan struct{}) bool {
	me := bootID()
	myStart := time.Now()
	for _, d := range cfg.Deps {
		limit := 120 * time.Second
		if d.Condition == "service_healthy" || d.Condition == "service_completed_successfully" {
			limit = 600 * time.Second
		}
		deadline := time.Now().Add(limit)
		logged := false
		for {
			s := readDepState(d.Name)
			ok := false
			if s != nil && sameBoot(s.BootID, me) {
				switch d.Condition {
				case "service_healthy":
					ok = s.Health != nil && s.Health.Status == "healthy"
					if s.Health == nil && s.Status == "running" {
						ok = true // dependency has no healthcheck
					}
				case "service_completed_successfully":
					ok = s.Status == "exited" && s.ExitCode == 0 && startedSince(s, myStart.Add(-10*time.Minute))
				default:
					// running now, or a one-shot that ran during this start-up
					ok = s.Status == "running" || s.Status == "restarting" ||
						(s.Status == "exited" && startedSince(s, myStart.Add(-2*time.Minute)))
				}
			}
			if ok {
				break
			}
			if time.Now().After(deadline) {
				ilog("dependency %s did not reach %s in %s, continuing", d.Name, d.Condition, limit)
				break
			}
			if !logged {
				ilog("waiting for dependency %s (%s)", d.Name, d.Condition)
				logged = true
			}
			select {
			case <-stop:
				return false
			case <-time.After(500 * time.Millisecond):
			}
		}
	}
	return true
}

func startedSince(s *RunState, t time.Time) bool {
	st, err := time.Parse(time.RFC3339Nano, s.StartedAt)
	return err == nil && st.After(t)
}

// devWritable makes /dev read-write like docker's (systemd's PrivateDevices
// mounts it read-only). Only touches our own mount namespace.
func devWritable() {
	b, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return
	}
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) > 5 && f[4] == "/dev" {
			ro := false
			for _, o := range strings.Split(f[5], ",") {
				if o == "ro" {
					ro = true
				}
			}
			if ro {
				if err := unix.Mount("none", "/dev", "", unix.MS_REMOUNT|unix.MS_BIND|unix.MS_NOSUID|unix.MS_NOEXEC, ""); err != nil {
					ilog("remount /dev rw: %v", err)
				}
			}
		}
	}
}
