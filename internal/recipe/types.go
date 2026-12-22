package recipe

// Minimal TOML recipe structure for MVP. This matches the example in configs/examples.

type Metadata struct {
	Name        string `toml:"name"`
	Version     string `toml:"version"`
	Description string `toml:"description"`
	Publisher   string `toml:"publisher"`
	Type        string `toml:"type"`
}

type Artifact struct {
	URI     string `toml:"uri"`
	SHA256  string `toml:"sha256"`
	Unpack  bool   `toml:"unpack"`
	SigURI  string `toml:"sig_uri"`  // detached signature file
	CertURI string `toml:"cert_uri"` // optional leaf cert if not provisioned
	// Optional HTTP headers to attach when downloading this artifact/signature/cert.
	// Example:
	//   [ [artifacts] ]
	//   uri = "https://..."
	//   [artifacts.headers]
	//   Accept = "application/zip"
	Headers map[string]string `toml:"headers"`
	// Optional GitHub token to set Authorization for github.com/api.github.com downloads
	// when Authorization is not already provided via Headers.
	GithubToken string `toml:"github_token"`
	// Optional delta-download source. Absent means "always fetch the whole
	// artifact", which is what every recipe written before this field did.
	Delta *ArtifactDelta `toml:"delta"`
	// Arch limits the artifact to devices of one architecture, named as Go
	// names them (amd64, arm64, arm). Empty means every device. See arch.go.
	Arch string `toml:"arch"`
}

// ArtifactDelta opts one artifact into patch-based updates: instead of
// downloading the whole archive again, the agent patches the copy it already
// has. It is always optional and always falls back — see internal/artifact.
//
// The patch transforms the *uncompressed* archive, not the compressed one: a
// single changed byte reshuffles a gzip stream, so a delta over .tar.gz saves
// nothing (measured: 98% of the full size). Over the uncompressed tar of two
// adjacent Keystone releases the same patch is 3%.
//
// SHA256 is the digest of the uncompressed archive after patching, and it is
// the trust gate for this path. It is trustworthy for the same reason the rest
// of the recipe is: a file-loaded recipe carries a detached signature verified
// against the trust bundle before anything in it is acted on. No new signing
// machinery is needed, and no second signature has to be published.
type ArtifactDelta struct {
	// Server is the base URL of a delta server. The agent derives the patch
	// URL from the two digests it already knows:
	//
	//	{server}/delta/{sha256 of the base archive}/{SHA256}
	//
	// so no manifest, handshake or heartbeat is involved. Any server
	// implementing that route works; github.com/carlosprados/ota-updater does.
	Server string `toml:"server"`
	// SHA256 is the hex digest of the uncompressed archive the patch must
	// produce. Required: without it there is nothing to verify the patch
	// against, and an unverified patch is not a download, it is an exploit.
	SHA256 string `toml:"sha256"`
	// Format names the patch encoding. Empty means the default,
	// artifact.DeltaFormatBsdiffZstd. An unrecognised value is not an error:
	// the agent logs it and falls back to the full download, so a server that
	// moves to a new encoding degrades loudly instead of corrupting bytes.
	Format string `toml:"format"`
}

type LifecycleInstall struct {
	RequirePrivilege bool   `toml:"require_privilege"`
	Script           string `toml:"script"`
	// KeepVersions is how many earlier installed versions of this recipe the
	// agent keeps besides the running one, overriding --keep-versions for it:
	// a 300 MB build and a 1 MB script should not share one N. Nil means the
	// agent's setting; zero keeps none.
	KeepVersions *int `toml:"keep_versions"`
}

type LifecycleRunExec struct {
	Command    string            `toml:"command"`
	Args       []string          `toml:"args"`
	WorkingDir string            `toml:"working_dir"`
	Env        map[string]string `toml:"env"`
}

// ContainerConfig holds container-specific configuration.
type ContainerConfig struct {
	Image       string `toml:"image"`        // Container image (e.g., "docker.io/library/nginx:latest")
	Runtime     string `toml:"runtime"`      // "auto"(default), "containerd", "cli", "nerdctl", "docker", "podman"
	PullPolicy  string `toml:"pull_policy"`  // "always", "never", "if-not-present"
	NetworkMode string `toml:"network_mode"` // "host", "bridge", "none", or a user-defined network name (CLI runtimes only)
	// NetworkAliases are extra DNS names the container answers to on a
	// user-defined network, so sibling components can reach it by name. When
	// empty the component name is used, which is what a compose service name
	// does. Only the CLI runtimes implement it; declaring aliases on a
	// containerd component is refused rather than silently dropped.
	NetworkAliases []string           `toml:"network_aliases"`
	User           string             `toml:"user"`       // User to run as (e.g., "1000:1000")
	Privileged     bool               `toml:"privileged"` // Run in privileged mode
	Hostname       string             `toml:"hostname"`   // Container hostname
	Mounts         []ContainerMount   `toml:"mounts"`     // Volume mounts
	Ports          []ContainerPort    `toml:"ports"`      // Port mappings
	Resources      ContainerResources `toml:"resources"`  // Container resource limits
	Env            map[string]string  `toml:"env"`        // Environment variables
	Labels         map[string]string  `toml:"labels"`     // Container labels
}

// ContainerMount represents a volume mount for containers.
type ContainerMount struct {
	Source   string `toml:"source"`    // Host path or volume name
	Target   string `toml:"target"`    // Container path
	Type     string `toml:"type"`      // "bind", "volume", "tmpfs" (default: "bind")
	ReadOnly bool   `toml:"read_only"` // Mount as read-only
}

// ContainerPort represents a port mapping for containers.
type ContainerPort struct {
	HostIP        string `toml:"host_ip"`        // Host IP to bind (default: "0.0.0.0")
	HostPort      int    `toml:"host_port"`      // Host port
	ContainerPort int    `toml:"container_port"` // Container port
	Protocol      string `toml:"protocol"`       // "tcp", "udp" (default: "tcp")
}

// ContainerResources specifies resource limits for containers.
type ContainerResources struct {
	MemoryMB   int64 `toml:"memory_mb"`   // Memory limit in MB
	CPUShares  int64 `toml:"cpu_shares"`  // CPU shares (relative weight)
	CPUQuota   int64 `toml:"cpu_quota"`   // CPU quota in microseconds
	CPUPeriod  int64 `toml:"cpu_period"`  // CPU period in microseconds
	MemorySwap int64 `toml:"memory_swap"` // Memory+Swap limit in MB (-1 for unlimited)
	PidsLimit  int64 `toml:"pids_limit"`  // Max number of PIDs
}

// SecurityConfig restricts the privileges of a process component. It is the
// process-runner counterpart of a systemd unit's User=, NoNewPrivileges= and
// AmbientCapabilities=, and it applies only to `type = "process"`; containers
// are confined through [lifecycle.run.container] instead.
//
// Everything declared here is enforced or the component refuses to start: a
// restriction that cannot be applied is an error, never a silent no-op.
//
// One narrowing of that rule, stated here because a rule with an undocumented
// exception is worth less than one with a documented one. Capabilities are
// applied in two steps: the declared set is written to the process (permitted,
// effective, inheritable) and verified, and the bounding set is narrowed to
// match. The first always happens or the component does not start. The second
// needs CAP_SETPCAP, and when that is missing AND no_new_privileges is declared,
// the agent logs it and continues — because the bounding set only limits what a
// process could GAIN through execve, which is exactly what no_new_privileges
// forbids. Without no_new_privileges the same situation is an error, since then
// nothing closes that route.
type SecurityConfig struct {
	// User to run the process as: "user", "uid", "user:group" or "uid:gid".
	// Empty means the agent's own user, which is usually root.
	User string `toml:"user"`
	// NoNewPrivileges forbids gaining privileges through execve, for this
	// process and everything it starts. Irreversible once set.
	NoNewPrivileges bool `toml:"no_new_privileges"`
	// Capabilities is the allow-list of capabilities the process may ever hold,
	// e.g. ["CAP_NET_BIND_SERVICE"]. Declaring the key — even as an empty list,
	// which means "none at all" — drops everything else from the bounding set.
	// Omitting it leaves capabilities untouched, so nil and [] differ on
	// purpose.
	Capabilities []string `toml:"capabilities"`
}

type LifecycleRun struct {
	Type          string            `toml:"type"` // "process" (default) or "container"
	Exec          LifecycleRunExec  `toml:"exec"`
	Container     ContainerConfig   `toml:"container"`
	Security      SecurityConfig    `toml:"security"`
	RestartPolicy string            `toml:"restart_policy"`
	MaxRetries    int               `toml:"max_retries"`
	Health        Health            `toml:"health"`
	State         LifecycleRunState `toml:"state"`
	// DeviceIdentity asks the agent for the device's enrolled identity: its
	// tenant and device id, and the paths of the credential files, in
	// KEYSTONE_DEVICE_* variables. Paths, never values: a value in the
	// environment is inherited by every child and readable in /proc. Processes
	// only, and only on an agent started with --enrol-dir.
	DeviceIdentity bool `toml:"device_identity"`
}

// LifecycleRunState declares the version of persistent state this build of the
// component requires: a schema version, a store layout, whatever the component
// cannot read across.
//
// It exists for one decision — whether a rollback is safe. Keystone's rollback
// reverts binaries and images; it never touches what a component wrote. A
// component that migrates its data on startup and has no down-migration leaves
// the previous build facing state it cannot read, which fails in ways that look
// nothing like a failed deployment.
//
// It is DECLARED rather than observed on purpose. The build that migrates is
// the new one, and by the time a failed apply decides to roll back, the agent
// has already stopped it — there is nobody left to ask. Two recipes, on the
// other hand, are both on disk at that moment.
type LifecycleRunState struct {
	// Version is monotonic within a component: a build that can read
	// everything an older build wrote keeps the same number, and one that
	// migrates past that point raises it.
	//
	// A pointer because absent and zero are different answers. Zero is a
	// legitimate version — state before the first migration — while absent
	// means the recipe has no opinion, and treating one as the other is how a
	// guardrail starts lying.
	Version *int `toml:"version"`
}

type LifecycleShutdown struct {
	Script string `toml:"script"`
}

// LifecycleReload tells the agent how to hand a component a refreshed dataset
// without restarting it.
//
// Restarting is the thing to avoid: a discovery engine watching an industrial
// network cannot go down every night because a vulnerability feed arrived. The
// agent swaps the dataset's `current` symlink atomically and then runs this
// hook so the component reopens what it reads.
//
// Signal applies to process components only — a container reports no PID to
// signal, so those must use Script (`docker kill -s HUP …`, or an exec into the
// container). Declaring Signal on a container is rejected rather than ignored:
// a reload that silently does nothing leaves the component reading stale data
// with no indication.
type LifecycleReload struct {
	// Signal to send to the component's main process, e.g. "SIGHUP".
	Signal string `toml:"signal"`
	// Script to run instead, from the component's working directory.
	Script string `toml:"script"`
	// Grace is how long to wait for the component to report healthy after a
	// reload before the new dataset is kept. Empty means 30s.
	Grace string `toml:"grace"`
}

type Lifecycle struct {
	Install  LifecycleInstall  `toml:"install"`
	Run      LifecycleRun      `toml:"run"`
	Reload   LifecycleReload   `toml:"reload"`
	Shutdown LifecycleShutdown `toml:"shutdown"`
}

// Dataset is a body of data the component reads and the agent keeps fresh: the
// IEEE OUI list, a vulnerability feed, a model file.
//
// It is deliberately not an [[artifacts]] entry. An artifact is immutable and
// identified by a digest declared in the recipe, which is right for code and
// impossible for data published every night — the recipe would need re-signing
// daily, and reconcile would answer a changed recipe by restarting the
// component. A dataset's current version is instead discovered from a signed
// manifest, and the recipe only says where to look and how often.
//
// Datasets also live in their own tree (runtime/datasets), which is what keeps
// the artifact cache's LRU from deleting the version a rollback needs.
type Dataset struct {
	// Name identifies the dataset to the component. The agent exports its path
	// as KEYSTONE_DATASET_<NAME>, upper-cased with dashes and dots as
	// underscores.
	Name string `toml:"name"`
	// Manifest is the URL of the signed manifest naming the current version.
	Manifest string `toml:"manifest"`
	// SigURI overrides where the manifest's detached signature lives. Empty
	// means "<manifest>.sig".
	SigURI string `toml:"sig_uri"`
	// CertURI is the signing certificate, when it is not provisioned on the
	// device as KEYSTONE_LEAF_CERT.
	CertURI string `toml:"cert_uri"`
	// Refresh is how often to look for a new version, as a duration. A duration
	// and not a cron expression on purpose: it is monotonic, so it survives a
	// device whose clock jumps by decades when NTP first syncs, and it needs no
	// timezone, no DST rule and no catch-up policy. Empty means 24h.
	Refresh string `toml:"refresh"`
	// MaxAge is how old the data may get before the agent reports it stale.
	// Empty means three times Refresh. A scanner working from a feed nobody has
	// been able to update in six weeks is worse than one that is down, because
	// it still answers.
	MaxAge string `toml:"max_age"`
	// Keep is how many versions to retain on disk. Below 2 there is nothing to
	// roll back to and no base for a delta. Zero means 2.
	Keep int `toml:"keep"`
	// Required fails the component's install when the dataset cannot be
	// fetched at all. Default true: a discovery product with no OUI list is not
	// degraded, it is wrong.
	Required *bool `toml:"required"`
	// Headers and GithubToken mirror [[artifacts]], for a hub behind auth.
	Headers     map[string]string `toml:"headers"`
	GithubToken string            `toml:"github_token"`
}

type ConfigDefaults struct {
	// store generically in MVP
}

type Recipe struct {
	Metadata     Metadata     `toml:"metadata"`
	Artifacts    []Artifact   `toml:"artifacts"`
	Datasets     []Dataset    `toml:"datasets"`
	Lifecycle    Lifecycle    `toml:"lifecycle"`
	Resources    Resources    `toml:"resources"`
	Dependencies []Dependency `toml:"dependencies"`

	// UnknownFields lists the keys the file carried that this struct does not
	// declare, each as `"lifecycle.run.restart_polciy" (line 6)`. Loading does
	// not fail on them — an agent older than a field must still run the recipe,
	// which is what lets a new field reach a mixed-version fleet. A dry run
	// turns this list into an error and the agent logs it, so a typo is loud
	// where it is cheap to fix and visible where it is not.
	//
	// Not a TOML field: it is derived from the parse, and a recipe that tried to
	// set it would be reporting on itself.
	UnknownFields []string `toml:"-"`
}

// Health probe definition
type Health struct {
	Check string `toml:"check"` // http://..., tcp://..., cmd:...
	// Exec probes by running an argv directly, with no shell between the
	// agent and the command: the only form that works in an image built
	// FROM scratch, where "cmd:" cannot find /bin/sh. Mutually exclusive
	// with Check.
	Exec             []string `toml:"exec"`
	Interval         string   `toml:"interval"` // e.g., "10s"
	Timeout          string   `toml:"timeout"`
	FailureThreshold int      `toml:"failure_threshold"`
	// StableFor is how long a component started by an apply must stay up and
	// healthy after it first reports ready before the apply counts as a
	// success, e.g. "60s". Readiness alone is the first healthy probe: a
	// build that passes it and breaks a minute later would otherwise be kept,
	// with only its restart policy left to act. Empty means no observation,
	// which is how applies behaved before this field existed. It needs no
	// health check: without one, staying up is all that is observed.
	StableFor string `toml:"stable_for"`
}

// Resources holds limits applied to every component type.
//
// Only open_files is enforced (RLIMIT_NOFILE). memory_limit and cpu_quota are
// still parsed so that a recipe using them is refused by name when it is
// applied, rather than rejected as an unknown key or, as it used to be,
// accepted and ignored. Container limits live in
// [lifecycle.run.container.resources].
type Resources struct {
	OpenFiles   uint64 `toml:"open_files"`
	MemoryLimit string `toml:"memory_limit"`
	CPUQuota    int64  `toml:"cpu_quota"`
}

// Dependency models recipe-level dependencies referencing other components by name.
//
// Type controls two independent semantics of the dependency:
//
//   - hard      (default): dependency must be present in the plan AND the
//     dependent is restarted whenever the dependency is restarted.
//   - soft               : dependency is optional in the plan AND the
//     dependent is restarted whenever the dependency is restarted.
//   - ordering           : dependency must be present in the plan but the
//     dependent is NOT restarted when the dependency is restarted; it only
//     governs start/stop ordering.
//
// An empty value is treated as "hard" for backward compatibility.
type Dependency struct {
	Name    string `toml:"name"`
	Version string `toml:"version"`
	Type    string `toml:"type"` // hard|soft|ordering (default hard)
}
