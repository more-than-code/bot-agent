// Package protocol is the phase-1 agent wire model from
// docs/contracts/agent-protocol-v1.md. The server is the other side of the
// same document; do not add fields that the contract does not list.
package protocol

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
	"time"

	"github.com/more-than-code/bot-agent/internal/agent/agentupgrade"
	"github.com/more-than-code/bot-agent/internal/agent/hostfiles"
)

const (
	Version      = 1
	AgentVersion = "0.2.32"
	MaxFrame     = 1 << 20
	MaxSamples   = 5000
	CmdlineMax   = 1024
)

// NamePattern is the discovered-service name constraint.
var NamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

// WholeDisk matches the diskio name allowlist (whole disks, not partitions).
// ploopN is an OpenVZ container's disk (v1.40); see PloopDisk.
var WholeDisk = regexp.MustCompile(`^(?:mmcblk\d+|nvme\d+n\d+|sd[a-z]+|vd[a-z]+|ploop\d+)$`)

// PloopDisk reports a diskio sample of an OpenVZ disk. A server before v1.40
// refuses the whole batch over one, so it is sent only after hello_ok.ploop_disks.
func PloopDisk(m string, tags map[string]string) bool {
	return m == "diskio" && strings.HasPrefix(tags["name"], "ploop")
}

// Capabilities is the phase-1 hello set. metrics covers host_snapshot;
// probe covers probe_health. "programs" is added by the daemon only when
// the host policy is valid and enabled.
func Capabilities() []string {
	return []string{"metrics", "probe"}
}

// FormatTime renders a contract timestamp.
func FormatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

// ParseTime accepts RFC3339 with or without a fractional second.
func ParseTime(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, s)
}

// Marshal encodes a frame without HTML escaping and without the trailing
// newline encoding/json.Encoder adds.
func Marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// Envelope is the common prefix of every frame.
type Envelope struct {
	V    int    `json:"v"`
	Type string `json:"type"`
}

// Discovered is one listening service.
// User is the socket owner's name, or the numeric uid when passwd has no
// entry. It is null when the uid column is not a number.
type Discovered struct {
	Name          string  `json:"name"`
	Kind          string  `json:"kind"`
	Ports         []int   `json:"ports"`
	SystemdUnit   *string `json:"systemd_unit"`
	SystemdScope  *string `json:"systemd_scope"`
	ContainerName *string `json:"container_name"`
	ProcessName   *string `json:"process_name"`
	PID           *int    `json:"pid"`
	User          *string `json:"user"`
	// ImageDigest is set for an owned container and null for every other row.
	// It is always sent so a container row can carry JSON null.
	ImageDigest *string `json:"image_digest"`
	// Owner is null when the row has no owner. Other containers send JSON null.
	Owner *Owner `json:"owner"`
}

// Owner marks a service started by the root helper. Old servers ignore it.
// Kind "edge" (agent-protocol v1.15 item 5) has an empty Project and Entry:
// the edge belongs to the host, not to a project.
type Owner struct {
	Kind    string `json:"kind"`
	Project string `json:"project"`
	Entry   string `json:"entry"`
}

// Programs is the hello summary of the host policy. Paths, image patterns,
// and project lists are never included. Images and Docker are sent whenever
// the policy file exists, including when they are false.
type Programs struct {
	Enabled    bool     `json:"enabled"`
	RunAs      []string `json:"run_as"`
	AllowShell bool     `json:"allow_shell"`
	PolicyHash string   `json:"policy_hash"`
	Images     bool     `json:"images"`
	Docker     bool     `json:"docker"`
	// Files is true when this agent and its helper implement v1.5 managed files.
	Files bool `json:"files"`
	// DockerHealth is true when this agent emits Docker health samples.
	// Healthcheck is true when it accepts ImageSpec healthcheck.
	// Logging is true when it caps container logs (agent-protocol v1.8).
	// HealthPolicy is true when it applies ImageSpec health_policy and
	// sends auto_action (agent-protocol v1.9).
	// These are sent whenever the programs object is sent.
	DockerHealth bool `json:"docker_health"`
	Healthcheck  bool `json:"healthcheck"`
	Logging      bool `json:"logging"`
	HealthPolicy bool `json:"health_policy"`
	// Secrets is true when program_start takes secret_keys (agent-protocol v1.11).
	Secrets bool `json:"secrets"`
	// Projects is the policy's valid project list (agent-protocol v1.12),
	// never null. Image patterns, dirs and exec_allow are never sent.
	Projects []string `json:"projects"`
	// SharedNetworks is the v1.13 list from a valid policy, in file order,
	// never null. The subnet and member slugs are sent; nothing else is.
	SharedNetworks []SharedNetwork `json:"shared_networks"`
	// EnvHash is true when it accepts task env_hash and compares the
	// container label for unchanged and the kept rollback (agent-protocol v1.14).
	EnvHash bool `json:"env_hash"`
	// Edge is the v1.15 edge summary, sent whenever the programs object
	// is sent. Older agents omit it; the server reads that as disabled.
	Edge *EdgeHello `json:"edge"`
	// HostFiles is the v1.18 list from a valid policy, in file order, never
	// null. No content and no command lines.
	HostFiles []HostFileHello `json:"host_files"`
	// AgentUpgrade is the v1.20 opt-in: true only when the policy is valid
	// and agent_upgrade = true. Older agents omit it; the server reads
	// that as false.
	AgentUpgrade bool `json:"agent_upgrade"`
	// HostNetwork is the v1.21 item 2 flag: true only when the policy is
	// valid and host_network_projects is non-empty. Sent only when true
	// (v1.21 item 7), so an older API never sees it.
	HostNetwork bool `json:"host_network,omitempty"`
	// ImageHealthcheckPolicy is the v1.28 item 3 flag: this agent accepts
	// health_policy.on_unhealthy without spec.healthcheck and fails a
	// deploy whose container has no Docker health check. This agent always
	// sets it, so omitempty only matters for zero values in tests. An API
	// before api-v1 v1.63 refuses a programs object with this key, so the
	// API is released first.
	ImageHealthcheckPolicy bool `json:"image_healthcheck_policy,omitempty"`
	// AutoActionLines is the v1.29 item 4 flag: this agent sends the
	// unhealthy container's log tail on auto_action when
	// config.auto_action_lines is set. This agent always sets it. An API
	// before api-v1 v1.68 refuses a programs object with this key, so the
	// API is released first.
	AutoActionLines bool `json:"auto_action_lines,omitempty"`
	// RemovePrev is the v1.35 flag: this agent's container_remove also
	// removes the entry's kept -prev container. This agent always sets it.
	RemovePrev bool `json:"remove_prev,omitempty"`
	// ListenerActivity is the v1.37 flag: this agent sends
	// listener_activity in every services frame. This agent always sets it.
	ListenerActivity bool `json:"listener_activity,omitempty"`
	// EdgeLogs is the v1.43 flag: this agent runs edge_logs, and its edge's
	// lines leave the visitor out (v1.42). This agent always sets it. It is
	// not inside Edge: an API that does not know a key drops it at the top
	// level (v1.31) but refuses the whole programs object for a nested one.
	EdgeLogs bool `json:"edge_logs,omitempty"`
	// LogLimits is the v1.44 flag: this agent keeps config.log_limits and
	// sends log_limit frames. This agent always sets it.
	LogLimits bool `json:"log_limits,omitempty"`
	// ImageCleanup is the v1.38 opt-in: true only when images are on and
	// image_cleanup = true. It is always sent, false included, so the server
	// can tell a host with the switch off from an agent without the tasks.
	ImageCleanup bool `json:"image_cleanup"`
	// ConsolePolicy is the v1.22 opt-in: true only when the policy is valid
	// and console_policy = true. Sent only when true, so an older API never
	// sees it.
	ConsolePolicy bool `json:"console_policy,omitempty"`
	// ImagePatterns is the policy's images list, sent only when
	// ConsolePolicy is true: the host's root agreed to show it to org
	// owners and admins. Otherwise image patterns are never sent.
	ImagePatterns []string `json:"image_patterns,omitempty"`
	// PrivatePorts is the v1.34 private network summary, sent whenever the
	// policy is valid. Older agents omit it; the server reads that as no
	// support for private ports.
	PrivatePorts *PrivatePorts `json:"private_ports,omitempty"`
}

// PrivatePorts is hello.programs.private_ports (agent-protocol v1.34).
// Interface is the policy's private_interface, "" when the key is off.
// Address is that interface's private IPv4 address when the agent
// connected, "" when it had none.
type PrivatePorts struct {
	Interface string `json:"interface"`
	Address   string `json:"address"`
}

// HostFileHello is one hello.programs.host_files item (agent-protocol
// v1.18 item 3).
type HostFileHello struct {
	Name   string `json:"name"`
	Path   string `json:"path"`
	Secret bool   `json:"secret"`
	Unit   string `json:"unit"`
	Health bool   `json:"health"`
}

// HostFilesStatus is the v1.18 host_files_status frame (item 5).
type HostFilesStatus struct {
	V     int                    `json:"v"`
	Type  string                 `json:"type"`
	Files []hostfiles.FileStatus `json:"files"`
}

// EdgeHello is hello.programs.edge (agent-protocol v1.15 item 2). Enabled
// mirrors the policy key; Image is the Caddy image pinned in this release.
type EdgeHello struct {
	Enabled bool   `json:"enabled"`
	Image   string `json:"image"`
}

// SharedNetwork is one hello.programs.shared_networks item (agent-protocol
// v1.13 item 2). Projects is never null.
type SharedNetwork struct {
	Name     string   `json:"name"`
	Subnet   string   `json:"subnet"`
	Projects []string `json:"projects"`
}

// Hello bounds on shared networks, the same as the policy's.
const (
	MaxHelloSharedNetworks = 8
	MaxHelloNetworkMembers = 32
)

// MaxHelloProjects is the v1.12 cap on hello.programs.projects. The policy
// loader refuses a longer list, so a valid hello never reaches it.
const MaxHelloProjects = 32

// NormalizePorts makes a nil port list encode as [] rather than null.
func (d Discovered) NormalizePorts() Discovered {
	if d.Ports == nil {
		d.Ports = []int{}
	}
	return d
}

// Sample is one metrics point. Tags are strings. Field values keep their
// concrete Go types so integers do not become floats.
type Sample struct {
	M    string            `json:"m"`
	T    string            `json:"t"`
	Tags map[string]string `json:"tags"`
	F    map[string]any    `json:"f"`
}

// NewSample builds a sample with an empty tag map when tags is nil.
func NewSample(m string, at time.Time, tags map[string]string, fields map[string]any) Sample {
	if tags == nil {
		tags = map[string]string{}
	}
	if fields == nil {
		fields = map[string]any{}
	}
	return Sample{M: m, T: FormatTime(at), Tags: tags, F: fields}
}

// HealthCheck is one entry of hello_ok.config.health_checks.
type HealthCheck struct {
	ID              string `json:"id"`
	Service         string `json:"service"`
	Protocol        string `json:"protocol"`
	Port            int    `json:"port"`
	Path            string `json:"path"`
	IntervalSec     int    `json:"interval_sec"`
	ExpectStatusMin int    `json:"expect_status_min"`
	ExpectStatusMax int    `json:"expect_status_max"`
}

// Config is hello_ok.config and config_update.config.
type Config struct {
	MetricsIntervalSec int           `json:"metrics_interval_sec"`
	ProcessIntervalSec int           `json:"process_interval_sec"`
	HealthChecks       []HealthCheck `json:"health_checks"`
	// DockerHealth gates Docker health samples. Absent is false.
	DockerHealth bool `json:"docker_health"`
	// AutoActionLines lets auto_action carry lines (v1.29 item 4). The
	// server sends it only to a host that advertised it. Absent is false.
	AutoActionLines bool `json:"auto_action_lines,omitempty"`
	// LogLimits is the age limits of the logs on this host (v1.44). The
	// server sends it only to a host that advertised it. Absent is no limit.
	LogLimits *LogLimits `json:"log_limits,omitempty"`
}

// LogLimits is config.log_limits (agent-protocol v1.44). A project without a
// limit is not listed; Edge is null when the edge has none.
type LogLimits struct {
	Projects []ProjectLogLimit `json:"projects"`
	Edge     *LogLimit         `json:"edge"`
}

// ProjectLogLimit is one project's limit.
type ProjectLogLimit struct {
	Project string `json:"project"`
	LogLimit
}

// LogLimit is a limit in days, and the hour of the day in which the host may
// pause an app to keep it. TZ is an IANA time zone name.
type LogLimit struct {
	Days int    `json:"days"`
	Hour int    `json:"hour"`
	TZ   string `json:"tz"`
}

// Enroll is the first frame on an unauthenticated connection.
type Enroll struct {
	V            int    `json:"v"`
	Type         string `json:"type"`
	JoinToken    string `json:"join_token"`
	Hostname     string `json:"hostname"`
	AgentVersion string `json:"agent_version"`
	OS           string `json:"os"`
	Arch         string `json:"arch"`
	AlwaysOn     bool   `json:"always_on"`
}

// EnrollRequest is the first frame on an unauthenticated connection of a
// host waiting for approval in the console (v1.30). RequestSecret is the
// host's own random value; it is never logged.
type EnrollRequest struct {
	V             int    `json:"v"`
	Type          string `json:"type"`
	RequestSecret string `json:"request_secret"`
	Hostname      string `json:"hostname"`
	AgentVersion  string `json:"agent_version"`
	OS            string `json:"os"`
	Arch          string `json:"arch"`
	AlwaysOn      bool   `json:"always_on"`
}

// EnrollPending answers an enroll_request that is not approved yet (v1.30).
// The server then closes the socket; the agent asks again after Interval
// seconds with the same secret.
type EnrollPending struct {
	V                       int    `json:"v"`
	Type                    string `json:"type"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresAt               string `json:"expires_at"`
	Interval                int    `json:"interval"`
}

// Hello is the first frame on a Bearer connection.
type Hello struct {
	V            int          `json:"v"`
	Type         string       `json:"type"`
	HostID       string       `json:"host_id"`
	CredentialID string       `json:"credential_id"`
	AgentVersion string       `json:"agent_version"`
	OS           string       `json:"os"`
	Arch         string       `json:"arch"`
	Capabilities []string     `json:"capabilities"`
	Programs     *Programs    `json:"programs,omitempty"`
	Services     []Discovered `json:"services"`
	// ServicesComplete is false when the first discovery did not finish.
	// It is always sent. Older agents omit it, and the server reads that as true.
	ServicesComplete bool `json:"services_complete"`
	// LastUpgrade is the helper's last upgrade result (agent-protocol
	// v1.20 item 2), or null. It is always sent.
	LastUpgrade *agentupgrade.Result `json:"last_upgrade"`
	// Specs is what the host is made of (v1.39). It is always sent.
	Specs *HostSpecs `json:"specs"`
}

// MaxSpecText is the longest text of HostSpecs, in characters.
const MaxSpecText = 128

// HostSpecs is hello.specs (agent-protocol v1.39). A nil field is one the
// host could not tell.
type HostSpecs struct {
	Machine  *string `json:"machine"`
	CPUModel *string `json:"cpu_model"`
	CPUs     *int    `json:"cpus"`
	CPUMHz   *int    `json:"cpu_mhz"`
	// MemoryBytes is MemTotal, what the memory percentage is measured
	// against.
	MemoryBytes *int64  `json:"memory_bytes"`
	OSName      *string `json:"os_name"`
	Kernel      *string `json:"kernel"`
	// Provider is one of the Provider values (v1.41), nil when the host
	// cannot tell. Region is that provider's own code for the place.
	Provider *string `json:"provider"`
	Region   *string `json:"region"`
}

// The values of HostSpecs.Provider. ProviderOther is a machine that names its
// hardware and is at none of the others.
const (
	ProviderAWS     = "aws"
	ProviderGCP     = "gcp"
	ProviderAzure   = "azure"
	ProviderAlibaba = "alibaba"
	ProviderOther   = "other"
)

// AgentUpgradeResult is the v1.20 agent_upgrade_result frame (item 3).
type AgentUpgradeResult struct {
	V      int                 `json:"v"`
	Type   string              `json:"type"`
	Result agentupgrade.Result `json:"result"`
}

// Services is the discovered set. It is sent after every complete discovery
// pass, once a minute (v1.37).
type Services struct {
	V                int                `json:"v"`
	Type             string             `json:"type"`
	Services         []Discovered       `json:"services"`
	ListenerActivity []ListenerActivity `json:"listener_activity,omitempty"`
}

// ReasonContainerNetwork says a port is not measured because Docker forwards
// its traffic without a socket on the host.
const ReasonContainerNetwork = "container_network"

// ListenerActivity is one listening port at one discovery pass (v1.37). Local,
// Private and Public say whether a connection from there was open; they are
// absent when the port is not measured. ListensOn is loopback or all, absent
// for a published port the host has no listener for.
type ListenerActivity struct {
	Port      int    `json:"port"`
	ListensOn string `json:"listens_on,omitempty"`
	Measured  bool   `json:"measured"`
	Reason    string `json:"reason,omitempty"`
	Local     *bool  `json:"local,omitempty"`
	Private   *bool  `json:"private,omitempty"`
	Public    *bool  `json:"public,omitempty"`
}

// Ping is the application heartbeat.
type Ping struct {
	V    int    `json:"v"`
	Type string `json:"type"`
	TS   string `json:"ts"`
}

// Metrics is one ingest batch.
type Metrics struct {
	V       int      `json:"v"`
	Type    string   `json:"type"`
	BatchID string   `json:"batch_id"`
	Samples []Sample `json:"samples"`
}

// TaskReject is the agent's refusal to run a task.
type TaskReject struct {
	V         int    `json:"v"`
	Type      string `json:"type"`
	TaskID    string `json:"task_id"`
	ErrorCode string `json:"error_code"`
	// Field is the key that failed an image task's bad_spec check
	// (agent-protocol v1.23): a key name such as "env" or
	// "spec.secret_env", never a value. Omitted when there is none.
	Field string `json:"field,omitempty"`
	// Cause is why an image task was refused with policy_denied
	// (agent-protocol v1.33): one of the RejectCause values, never a value
	// from the task or the policy. Omitted when there is none.
	Cause string `json:"cause,omitempty"`
}

// The task_reject causes of policy_denied (agent-protocol v1.33).
const (
	CauseImagesOff     = "images_off"
	CauseProject       = "project"
	CauseImage         = "image"
	CauseDigest        = "digest"
	CauseSharedNetwork = "shared_network"
	CauseHostNetwork   = "host_network"
	// CausePrivatePort is agent-protocol v1.34.
	CausePrivatePort = "private_port"
	// CauseImageCleanupOff is agent-protocol v1.38: a remove of unused
	// images on a host without image_cleanup = true.
	CauseImageCleanupOff = "image_cleanup_off"
)

// ValidRejectCause reports a task_reject cause the agent may send.
func ValidRejectCause(s string) bool {
	switch s {
	case CauseImagesOff, CauseProject, CauseImage, CauseDigest, CauseSharedNetwork, CauseHostNetwork, CausePrivatePort, CauseImageCleanupOff:
		return true
	}
	return false
}

// TaskResult is resent until task_ack. ErrorCode is null on success.
type TaskResult struct {
	V         int            `json:"v"`
	Type      string         `json:"type"`
	TaskID    string         `json:"task_id"`
	State     string         `json:"state"`
	ErrorCode *string        `json:"error_code"`
	Payload   map[string]any `json:"payload"`
	// Late is agent-protocol v1.21 item 5: a stored result resent after a
	// hello for a task started on an earlier connection. Omitted otherwise.
	Late bool `json:"late,omitempty"`
}

// TaskResultAck is the v1.21 server frame that deletes a stored result.
type TaskResultAck struct {
	V      int    `json:"v"`
	Type   string `json:"type"`
	TaskID string `json:"task_id"`
}

// Task is a server-assigned phase-1 task. Spec stays raw so extra keys can
// be rejected before any work runs.
type Task struct {
	V          int             `json:"v"`
	Type       string          `json:"type"`
	TaskID     string          `json:"task_id"`
	HostID     string          `json:"host_id"`
	Kind       string          `json:"kind"`
	Service    *string         `json:"service"`
	ExpiresAt  string          `json:"expires_at"`
	TimeoutSec int             `json:"timeout_sec"`
	Spec       json.RawMessage `json:"spec"`
}

// HelloOK is the server's acceptance of hello.
type HelloOK struct {
	V            int    `json:"v"`
	Type         string `json:"type"`
	HostID       string `json:"host_id"`
	HeartbeatSec int    `json:"heartbeat_sec"`
	ServerTime   string `json:"server_time"`
	Config       Config `json:"config"`
	// Org is the slug of the org that owns the host (v1.32). Older
	// servers omit it.
	Org string `json:"org,omitempty"`
	// PloopDisks says that the server takes diskio samples named ploopN
	// (v1.40). Older servers omit it.
	PloopDisks bool `json:"ploop_disks,omitempty"`
}

// ServerError is error_code unauthenticated or forbidden. Message is never logged.
type ServerError struct {
	V         int    `json:"v"`
	Type      string `json:"type"`
	ErrorCode string `json:"error_code"`
	Message   string `json:"message"`
}

// MetricsAck acknowledges a committed batch.
type MetricsAck struct {
	V       int    `json:"v"`
	Type    string `json:"type"`
	BatchID string `json:"batch_id"`
}

// TaskAck stops resending a task_result.
type TaskAck struct {
	V      int    `json:"v"`
	Type   string `json:"type"`
	TaskID string `json:"task_id"`
}

// AutoAction is one supervisor action or gave_up (agent-protocol v1.9
// item 5). Digest is the image of the container running after the action,
// or null.
type AutoAction struct {
	V         int     `json:"v"`
	Type      string  `json:"type"`
	ID        string  `json:"id"`
	T         string  `json:"t"`
	Project   string  `json:"project"`
	Entry     string  `json:"entry"`
	Container string  `json:"container"`
	Action    string  `json:"action"`
	Reason    string  `json:"reason"`
	Result    string  `json:"result"`
	Digest    *string `json:"digest"`
	// Lines is the v1.29 log tail of the container the agent acted on, read
	// before the action: at most 50 lines, each at most 2048 bytes, sent
	// only while config.auto_action_lines is set.
	Lines []string `json:"lines,omitempty"`
	// Since is the time of the oldest of Lines (v1.44), so the server deletes
	// them by their own age. Sent only while the config has log_limits.
	Since string `json:"since,omitempty"`
}

// AutoActionAck stops resending an auto_action.
type AutoActionAck struct {
	V    int    `json:"v"`
	Type string `json:"type"`
	ID   string `json:"id"`
}

// LogLimitReport is the log_limit frame (agent-protocol v1.44): the last daily
// check of a project's containers, or of the edge when Project is "". The
// latest one of each is sent after a check and on every connection; there is
// no ack. Days is the limit the check used.
type LogLimitReport struct {
	V       int    `json:"v"`
	Type    string `json:"type"`
	Project string `json:"project"`
	Days    int    `json:"days"`
	At      string `json:"at"`
	Result  string `json:"result"`
	// Entry and Reason name the first container the limit could not be kept
	// for; both are "" when Result is ok. Entry is "" for the edge.
	Entry  string `json:"entry"`
	Reason string `json:"reason"`
}

// ConfigUpdate replaces the running config.
type ConfigUpdate struct {
	V      int    `json:"v"`
	Type   string `json:"type"`
	Config Config `json:"config"`
}

// Pong answers ping. The agent does not depend on its body.
type Pong struct {
	V    int    `json:"v"`
	Type string `json:"type"`
	TS   string `json:"ts"`
}

// Str returns a pointer to s for nullable JSON strings.
func Str(s string) *string { return &s }

// Int returns a pointer to n for nullable JSON integers.
func Int(n int) *int { return &n }
