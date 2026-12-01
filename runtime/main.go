package main

import (
	"fmt"
	"os"
	"path/filepath"
)

var version = "1.0.0"

const usage = `lucy-rt %s - runtime for docker->LXC conversions made by lucy

Commands (on the deployment host, as root):
  deploy [flags]                   install a bundle (run from the bundle's bin/)
                                   Proxmox: --mode single (default, one LXC) | multi (LXC per service)
                                   other hosts: native systemd services (default) or --backend lxc
  status   [project]               show containers, state, health, ports
  up       [project]               start everything (router first, dependency order)
  down     [project]               stop everything (reverse order)
  start|stop|restart [project] [service...]
  logs     [project] [-f] [-n N] [-t] [service...]
  exec     [project] <service> [-u user] [-w dir] [-e K=V] [-t] [--] cmd...
  destroy  [project] [--purge]     remove containers/networks (--purge: also data)
  list                             list deployed projects
  shim     <project>               Docker Engine API emulation (systemd service)
  version

Inside converted containers:
  init                             PID 1 (default when invoked as /.lucy/init)
  exec ...                         docker-exec semantics (used via lxc-attach)
`

func main() {
	args := os.Args[1:]
	base := filepath.Base(os.Args[0])
	if base == "init" && (len(args) == 0 || args[0] != "exec") {
		initMain()
		return
	}
	if len(args) == 0 {
		fmt.Printf(usage, version)
		os.Exit(2)
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "status", "ps", "up", "down", "start", "stop", "restart", "logs", "destroy", "rm":
		proxySingle(cmd, rest)
	case "exec":
		if !fileExists(configPath) {
			proxySingle(cmd, rest)
		}
	}
	switch cmd {
	case "init":
		initMain()
	case "_exec":
		helperMain()
	case "exec":
		if fileExists(configPath) && os.Getenv("LUCY_HOST_EXEC") == "" && !fileExists(lucyRoot) {
			execMain(rest)
		} else {
			cmdExec(rest)
		}
	case "deploy":
		deployMain(rest)
	case "status", "ps":
		cmdStatus(rest)
	case "up":
		cmdUp(rest)
	case "down":
		cmdDown(rest)
	case "start", "stop", "restart":
		cmdServiceAction(cmd, rest)
	case "logs":
		cmdLogs(rest)
	case "destroy", "rm":
		cmdDestroy(rest)
	case "list", "ls":
		cmdList()
	case "shim":
		shimMain(rest)
	case "hook":
		cmdHook(rest)
	case "_bindns":
		cmdBindNS(rest)
	case "netns-up":
		cmdNetnsUp(rest)
	case "net-up":
		cmdNetUp(rest)
	case "net-down":
		cmdNetDown(rest)
	case "version", "--version":
		fmt.Println("lucy-rt", version)
	case "help", "-h", "--help":
		fmt.Printf(usage, version)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n", cmd)
		fmt.Printf(usage, version)
		os.Exit(2)
	}
}
