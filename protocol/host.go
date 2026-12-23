package protocol

// ObservedInt preserves both a successfully read integer and a read failure.
// A missing host knob is not the same fact as a present knob set to zero.
type ObservedInt struct {
	Value     *int64 `json:"value"`
	ReadError string `json:"read_error"`
}

// ObservedString preserves raw text from a host pseudo-file.
type ObservedString struct {
	Value     *string `json:"value"`
	ReadError string  `json:"read_error"`
}

type RuntimeFacts struct {
	OS            string `json:"os"`
	Arch          string `json:"arch"`
	KernelRelease string `json:"kernel_release"`
}

type CapabilityFacts struct {
	Inheritable string `json:"inheritable"`
	Permitted   string `json:"permitted"`
	Effective   string `json:"effective"`
	Bounding    string `json:"bounding"`
	Ambient     string `json:"ambient"`
}

type ProcessFacts struct {
	EUID            int             `json:"euid"`
	EGID            int             `json:"egid"`
	Capabilities    CapabilityFacts `json:"capabilities"`
	NoNewPrivs      *int64          `json:"no_new_privs"`
	SeccompMode     *int64          `json:"seccomp_mode"`
	SeccompFilters  *int64          `json:"seccomp_filters"`
	StatusReadError string          `json:"status_read_error"`
}

type SecurityModuleFacts struct {
	LSMList         ObservedString `json:"lsm_list"`
	ProcessLabel    ObservedString `json:"process_label"`
	AppArmorCurrent ObservedString `json:"apparmor_current"`
}

type NamespaceLimitFacts struct {
	User                    ObservedInt `json:"max_user_namespaces"`
	Mount                   ObservedInt `json:"max_mnt_namespaces"`
	PID                     ObservedInt `json:"max_pid_namespaces"`
	IPC                     ObservedInt `json:"max_ipc_namespaces"`
	UTS                     ObservedInt `json:"max_uts_namespaces"`
	Network                 ObservedInt `json:"max_net_namespaces"`
	Cgroup                  ObservedInt `json:"max_cgroup_namespaces"`
	UnprivilegedUsernsClone ObservedInt `json:"unprivileged_userns_clone"`
}

type KernelFeatureFacts struct {
	LandlockABI            ObservedInt `json:"landlock_abi"`
	CgroupV2               bool        `json:"cgroup_v2"`
	ProcSelfStatusReadable bool        `json:"proc_self_status_readable"`
}

// PtraceFacts retain the kernel policy input needed to assess ptrace-based
// workspace views such as proot. Capability masks and seccomp remain under
// ProcessFacts because they affect more than ptrace alone.
type PtraceFacts struct {
	YamaScope ObservedInt `json:"yama_scope"`
}

// SystemFacts are raw, boot-time observations. They deliberately contain no
// missing-permission classification or remediation advice.
type SystemFacts struct {
	Runtime         RuntimeFacts        `json:"runtime"`
	Process         ProcessFacts        `json:"process"`
	SecurityModules SecurityModuleFacts `json:"security_modules"`
	NamespaceLimits NamespaceLimitFacts `json:"namespace_limits"`
	KernelFeatures  KernelFeatureFacts  `json:"kernel_features"`
	Ptrace          PtraceFacts         `json:"ptrace"`
}

// ProbeReport records one boot probe without interpreting why it passed or
// failed. ExitCode remains null when no child process reached an exit status.
type ProbeReport struct {
	ConfiguredPath string `json:"configured_path"`
	ResolvedPath   string `json:"resolved_path"`
	Exists         bool   `json:"exists"`
	Executable     bool   `json:"executable"`
	Attempted      bool   `json:"attempted"`
	ExitCode       *int   `json:"exit_code"`
	Stdout         string `json:"stdout"`
	Stderr         string `json:"stderr"`
	Error          string `json:"error"`
	DurationMS     int64  `json:"duration_ms"`
}

func (p ProbeReport) Failed() bool {
	return p.Error != "" || (p.ExitCode != nil && *p.ExitCode != 0)
}

func (p ProbeReport) Succeeded() bool {
	return p.Attempted && p.Error == "" && p.ExitCode != nil && *p.ExitCode == 0
}

type PortStatus struct {
	Owner   string `json:"owner"`
	Scope   string `json:"scope"`
	Address string `json:"address"`
	State   string `json:"state"`
}

// Host separates the immutable boot snapshot from live resource observations.
// Neither branch performs probes during a status read.
type Host struct {
	Fact   SystemFacts `json:"fact"`
	Status HostStatus  `json:"status"`
}

type HostStatus struct {
	// Ports contains Hostel-managed allocations, not every OS listener.
	Ports []PortStatus `json:"ports"`
}
