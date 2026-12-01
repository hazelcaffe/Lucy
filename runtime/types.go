package main

// ---------------------------------------------------------------------------
// Bundle manifest (written by the converter, read by the deployer + shim)
// ---------------------------------------------------------------------------

type Manifest struct {
	Version     int              `json:"version"`
	Project     string           `json:"project"`
	ProjectDir  string           `json:"project_dir"`
	ConfigFiles []string         `json:"config_files"`
	Networks    []Network        `json:"networks"`
	Volumes     []Volume         `json:"volumes"`
	Images      map[string]Image `json:"images"`
	Services    []Service        `json:"services"`
	Order       []string         `json:"order"`
	Router      string           `json:"router_image"`
	Warnings    []string         `json:"warnings"`
}

type Network struct {
	Name     string            `json:"name"`
	FullName string            `json:"full_name"`
	Subnet   string            `json:"subnet"`
	Gateway  string            `json:"gateway"`
	Subnet6  string            `json:"subnet6"`
	Gateway6 string            `json:"gateway6"`
	IPv6     bool              `json:"ipv6"`
	Internal bool              `json:"internal"`
	Bridge   string            `json:"bridge"`
	MTU      int               `json:"mtu"`
	Labels   map[string]string `json:"labels"`
	ID       string            `json:"id"`
}

type Volume struct {
	Name     string            `json:"name"`
	FullName string            `json:"full_name"`
	External bool              `json:"external"`
	Labels   map[string]string `json:"labels"`
}

type Image struct {
	File    string            `json:"file"`
	Ref     string            `json:"ref"`
	ID      string            `json:"id"`
	Size    int64             `json:"size"`
	Created string            `json:"created"`
	Labels  map[string]string `json:"labels"`
	Arch    string            `json:"arch"`
}

type Mount struct {
	// bind | volume | tmpfs | docker-socket | host
	Type     string `json:"type"`
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only"`
	IsFile   bool   `json:"is_file"`
	NoCopy   bool   `json:"no_copy"`
	Size     int64  `json:"size"`
	Mode     string `json:"mode"`
}

type NetAttach struct {
	Network string   `json:"network"`
	IPv4    string   `json:"ipv4"`
	IPv6    string   `json:"ipv6"`
	MAC     string   `json:"mac"`
	Aliases []string `json:"aliases"`
	Iface   string   `json:"iface"`
}

type Port struct {
	HostIP    string `json:"host_ip"`
	Published int    `json:"published"`
	Target    int    `json:"target"`
	Protocol  string `json:"protocol"`
}

type Health struct {
	Test          []string `json:"test"`
	Interval      float64  `json:"interval"`
	Timeout       float64  `json:"timeout"`
	StartPeriod   float64  `json:"start_period"`
	StartInterval float64  `json:"start_interval"`
	Retries       int      `json:"retries"`
}

type Dep struct {
	Condition string `json:"condition"`
	Required  bool   `json:"required"`
}

type Device struct {
	Host      string `json:"host"`
	Container string `json:"container"`
	Perms     string `json:"perms"`
}

type Service struct {
	Name          string               `json:"name"`
	ContainerName string               `json:"container_name"`
	ID            string               `json:"id"`
	Image         string               `json:"image"`
	ImageRef      string               `json:"image_ref"`
	Hostname      string               `json:"hostname"`
	Domainname    string               `json:"domainname"`
	Entrypoint    []string             `json:"entrypoint"`
	Cmd           []string             `json:"cmd"`
	Argv          []string             `json:"argv"`
	Env           []string             `json:"env"`
	User          string               `json:"user"`
	WorkingDir    string               `json:"working_dir"`
	GroupAdd      []string             `json:"group_add"`
	Mounts        []Mount              `json:"mounts"`
	NetworkMode   string               `json:"network_mode"`
	Networks      []NetAttach          `json:"networks"`
	Ports         []Port               `json:"ports"`
	DNS           []string             `json:"dns"`
	DNSSearch     []string             `json:"dns_search"`
	DNSOpt        []string             `json:"dns_opt"`
	ExtraHosts    []string             `json:"extra_hosts"`
	CapAdd        []string             `json:"cap_add"`
	CapDrop       []string             `json:"cap_drop"`
	Privileged    bool                 `json:"privileged"`
	SecurityOpt   []string             `json:"security_opt"`
	Sysctls       map[string]string    `json:"sysctls"`
	Ulimits       map[string][2]int64  `json:"ulimits"`
	ShmSize       int64                `json:"shm_size"`
	MemLimit      int64                `json:"mem_limit"`
	Cpus          float64              `json:"cpus"`
	PidsLimit     int64                `json:"pids_limit"`
	Restart       string               `json:"restart"`
	StopSignal    string               `json:"stop_signal"`
	StopGrace     float64              `json:"stop_grace_period"`
	Healthcheck   *Health              `json:"healthcheck"`
	DependsOn     map[string]Dep       `json:"depends_on"`
	Labels        map[string]string    `json:"labels"`
	Tty           bool                 `json:"tty"`
	StdinOpen     bool                 `json:"stdin_open"`
	ReadOnly      bool                 `json:"read_only"`
	Devices       []Device             `json:"devices"`
	Expose        []string             `json:"expose"`
}

// ---------------------------------------------------------------------------
// Per-container runtime config (written by the deployer, read by lucy-init)
// ---------------------------------------------------------------------------

type RunConfig struct {
	Project     string              `json:"project"`
	Name        string              `json:"name"`
	Service     string              `json:"service"`
	ID          string              `json:"id"`
	Hostname    string              `json:"hostname"`
	Domainname  string              `json:"domainname"`
	Argv        []string            `json:"argv"`
	Env         []string            `json:"env"`
	User        string              `json:"user"`
	WorkingDir  string              `json:"working_dir"`
	GroupAdd    []string            `json:"group_add"`
	Caps        []string            `json:"caps"`
	Privileged  bool                `json:"privileged"`
	NoNewPrivs  bool                `json:"no_new_privs"`
	Tty         bool                `json:"tty"`
	Stdin       bool                `json:"stdin"`
	Restart     string              `json:"restart"`
	StopSignal  string              `json:"stop_signal"`
	StopTimeout float64             `json:"stop_timeout"`
	Rlimits     map[string][2]int64 `json:"rlimits"`
	Sysctls     map[string]string   `json:"sysctls"`
	Net         RunNet              `json:"net"`
	Hosts       []HostEntry         `json:"hosts"`
	Resolv      Resolv              `json:"resolv"`
	DNS         *DNSConfig          `json:"dns"`
	Health      *Health             `json:"health"`
	Symlinks    [][2]string         `json:"symlinks"`
	Prestart    []string            `json:"prestart"`
	Deps        []RunDep            `json:"deps"`
	Idle        bool                `json:"idle"`
	MkDirs      []string            `json:"mkdirs"`
	LogMax      int64               `json:"log_max"`
	// UTS: "own" = container has its own UTS namespace (set hostname in init),
	// "helper" = every process gets a private UTS namespace (native backend),
	// "" = leave the hostname alone (host networking)
	UTS string `json:"uts"`
}

type RunNet struct {
	// managed: configure interfaces listed in Ifaces
	// netns:   join the network namespace bind-mounted at NetnsPath
	// host:    container already shares the host/router netns (lxc backend)
	// none:    loopback only
	Mode      string     `json:"mode"`
	Ifaces    []RunIface `json:"ifaces"`
	Gateway4  string     `json:"gateway4"`
	Gateway6  string     `json:"gateway6"`
	NetnsPath string     `json:"netns_path"`
}

type RunIface struct {
	Name  string   `json:"name"`
	MAC   string   `json:"mac"`
	Addrs []string `json:"addrs"`
	MTU   int      `json:"mtu"`
	DHCP  bool     `json:"dhcp"`
}

type HostEntry struct {
	IP    string   `json:"ip"`
	Names []string `json:"names"`
}

type Resolv struct {
	Nameservers []string `json:"nameservers"`
	Search      []string `json:"search"`
	Options     []string `json:"options"`
}

type DNSConfig struct {
	Listen   string              `json:"listen"`
	Records  map[string][]string `json:"records"`
	Upstream []string            `json:"upstream"`
	Search   []string            `json:"search"`
}

type RunDep struct {
	Name      string `json:"name"`
	Condition string `json:"condition"`
	Required  bool   `json:"required"`
}

// State written by lucy-init into /.lucy/svc/state.json
type RunState struct {
	Status       string       `json:"status"`
	Pid          int          `json:"pid"`
	StartedAt    string       `json:"started_at"`
	FinishedAt   string       `json:"finished_at"`
	ExitCode     int          `json:"exit_code"`
	RestartCount int          `json:"restart_count"`
	Health       *HealthState `json:"health,omitempty"`
	BootID       string       `json:"boot_id"`
	Error        string       `json:"error"`
}

type HealthState struct {
	Status        string      `json:"Status"`
	FailingStreak int         `json:"FailingStreak"`
	Log           []HealthLog `json:"Log"`
}

type HealthLog struct {
	Start    string `json:"Start"`
	End      string `json:"End"`
	ExitCode int    `json:"ExitCode"`
	Output   string `json:"Output"`
}

// Deployment state on the target host (/var/lib/lucy/<project>/deploy.json)
type DeployState struct {
	Project    string                `json:"project"`
	Backend    string                `json:"backend"`
	Root       string                `json:"root"`
	Router     *DeployCT             `json:"router,omitempty"`
	Single     *DeployCT             `json:"single,omitempty"`
	Containers map[string]*DeployCT  `json:"containers"`
	LanIP      string                `json:"lan_ip"`
	Upstream   []string              `json:"upstream"`
	Search     []string              `json:"search"`
	Options    DeployOptions         `json:"options"`
}

type DeployCT struct {
	Service string `json:"service"`
	LXCName string `json:"lxc_name"`
	VMID    int    `json:"vmid"`
}

type DeployOptions struct {
	Backend   string `json:"backend"`
	VMIDBase  int    `json:"vmid_base"`
	Storage   string `json:"storage"`
	LanBridge string `json:"lan_bridge"`
	LanIP     string `json:"lan_ip"`
	LanGW     string `json:"lan_gw"`
	Memory    int    `json:"memory"`
	Swap      int    `json:"swap"`
	NoStart   bool   `json:"no_start"`
	Replace   bool   `json:"replace"`
	Prefix    string `json:"prefix"`
	Mode      string `json:"mode"`
	Inner     string `json:"inner_backend"`
	Cores     int    `json:"cores"`
	DiskGB    int    `json:"disk_gb"`
}
