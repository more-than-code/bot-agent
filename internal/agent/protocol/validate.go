package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/more-than-code/bot-agent/internal/agent/agentupgrade"
	"github.com/more-than-code/bot-agent/internal/agent/hostfiles"
	"github.com/more-than-code/bot-agent/internal/agent/privateaddr"
)

var (
	projectSlugRE   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	orgSlugRE       = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	entrySlugRE     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)
	deploybotUnitRE = regexp.MustCompile(`^deploybot-[a-z0-9-]{1,64}-[a-z0-9-]{1,48}\.service$`)
	policyHashRE    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	digestRE        = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	edgeImageRE     = regexp.MustCompile(`^[a-z0-9./-]+@sha256:[a-f0-9]{64}$`)
	uuidRE          = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// ValidateAgent reports why an agent→server frame violates the contract.
// The fake server calls this on every frame the agent sends.
func ValidateAgent(raw []byte) error {
	if len(raw) > MaxFrame {
		return fmt.Errorf("frame exceeds %d bytes", MaxFrame)
	}
	var env Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("envelope: %w", err)
	}
	if env.V != Version {
		return fmt.Errorf("v=%d", env.V)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	switch env.Type {
	case "enroll":
		var f Enroll
		if err := dec.Decode(&f); err != nil {
			return err
		}
		return checkEnroll(f)
	case "enroll_request":
		var f EnrollRequest
		if err := dec.Decode(&f); err != nil {
			return err
		}
		return checkEnrollRequest(f)
	case "hello":
		var f Hello
		if err := dec.Decode(&f); err != nil {
			return err
		}
		return checkHello(f)
	case "ping":
		var f Ping
		if err := dec.Decode(&f); err != nil {
			return err
		}
		_, err := ParseTime(f.TS)
		return err
	case "metrics":
		return checkMetrics(raw)
	case "services":
		var f Services
		if err := dec.Decode(&f); err != nil {
			return err
		}
		if err := checkActivity(f.ListenerActivity); err != nil {
			return err
		}
		return checkDiscovered(f.Services)
	case "task_reject":
		var f TaskReject
		if err := dec.Decode(&f); err != nil {
			return err
		}
		if f.TaskID == "" || !rejectCode(f.ErrorCode) {
			return fmt.Errorf("task_reject")
		}
		if f.Field != "" && (f.ErrorCode != "bad_spec" || !ValidRejectField(f.Field)) {
			return fmt.Errorf("task_reject field")
		}
		if f.Cause != "" && (f.ErrorCode != "policy_denied" || !ValidRejectCause(f.Cause)) {
			return fmt.Errorf("task_reject cause")
		}
		return nil
	case "task_result":
		return checkTaskResult(raw)
	case hostfiles.FrameStatus:
		var f HostFilesStatus
		if err := dec.Decode(&f); err != nil {
			return err
		}
		if !hostfiles.ValidStatus(hostfiles.StatusResult{Files: f.Files}) {
			return fmt.Errorf("host_files_status")
		}
		for _, x := range f.Files {
			if x.SHA256 != "" && x.Size == nil {
				return fmt.Errorf("host_files_status size")
			}
		}
		return nil
	case agentupgrade.Frame:
		var f AgentUpgradeResult
		if err := dec.Decode(&f); err != nil {
			return err
		}
		if !f.Result.Valid() {
			return fmt.Errorf("agent_upgrade_result")
		}
		return nil
	case "auto_action":
		var f AutoAction
		if err := dec.Decode(&f); err != nil {
			return err
		}
		return checkAutoAction(f)
	case "log_limit":
		var f LogLimitReport
		if err := dec.Decode(&f); err != nil {
			return err
		}
		return checkLogLimit(f)
	default:
		return fmt.Errorf("type %q", env.Type)
	}
}

// The v1.29 item 3 caps on auto_action lines; the API refuses more.
const (
	MaxAutoLines     = 50
	MaxAutoLineBytes = 2048
	MaxAutoBytes     = 16 * 1024
)

// ActionLogLimit is the v1.44 auto_action: a container was made new or removed
// to keep the log limit.
const ActionLogLimit = "log_limit"

// Reasons of a log_limit frame with result error.
const (
	// LogLimitUnhealthy: the new container did not become healthy, and the
	// original runs again.
	LogLimitUnhealthy = "unhealthy"
	// LogLimitDown: the original could not be brought back.
	LogLimitDown = "down"
	// LogLimitBusy: a task held the entry, or its job ran, for the whole hour.
	LogLimitBusy = "busy"
	// LogLimitRefused: the host's policy or the container's settings do not
	// allow it.
	LogLimitRefused = "refused"
	// LogLimitFailed: Docker or the helper did not answer as expected.
	LogLimitFailed = "failed"
)

func checkLogLimit(f LogLimitReport) error {
	if f.Project != "" && !projectSlugRE.MatchString(f.Project) {
		return fmt.Errorf("log_limit project")
	}
	if f.Days < LogDaysMin || f.Days > LogDaysMax {
		return fmt.Errorf("log_limit days")
	}
	if _, err := ParseTime(f.At); err != nil {
		return err
	}
	switch f.Result {
	case "ok":
		if f.Entry != "" || f.Reason != "" {
			return fmt.Errorf("log_limit reason")
		}
		return nil
	case "error":
	default:
		return fmt.Errorf("log_limit result")
	}
	if f.Entry != "" && (f.Project == "" || !entrySlugRE.MatchString(f.Entry)) {
		return fmt.Errorf("log_limit entry")
	}
	switch f.Reason {
	case LogLimitUnhealthy, LogLimitDown, LogLimitBusy, LogLimitRefused, LogLimitFailed:
		return nil
	default:
		return fmt.Errorf("log_limit reason")
	}
}

// checkAutoAction is agent-protocol v1.9 item 5.
func checkAutoAction(f AutoAction) error {
	if !uuidRE.MatchString(f.ID) {
		return fmt.Errorf("auto_action id")
	}
	if _, err := ParseTime(f.T); err != nil {
		return err
	}
	if !projectSlugRE.MatchString(f.Project) || !entrySlugRE.MatchString(f.Entry) || f.Container != f.Project+"-"+f.Entry {
		return fmt.Errorf("auto_action target")
	}
	switch f.Action {
	case "restart", "rollback", "gave_up", ActionLogLimit:
	default:
		return fmt.Errorf("auto_action action")
	}
	if f.Result != "ok" && f.Result != "error" {
		return fmt.Errorf("auto_action result")
	}
	if f.Reason == "" || len(f.Reason) > 200 || !utf8.ValidString(f.Reason) {
		return fmt.Errorf("auto_action reason")
	}
	if f.Digest != nil && !digestRE.MatchString(*f.Digest) {
		return fmt.Errorf("auto_action digest")
	}
	if f.Since != "" {
		if _, err := ParseTime(f.Since); err != nil {
			return err
		}
	}
	if len(f.Lines) > MaxAutoLines {
		return fmt.Errorf("auto_action lines")
	}
	for _, line := range f.Lines {
		if len(line) > MaxAutoLineBytes || !utf8.ValidString(line) {
			return fmt.Errorf("auto_action lines")
		}
	}
	return nil
}

func checkEnroll(f Enroll) error {
	if f.JoinToken == "" || f.AgentVersion == "" || f.OS == "" || f.Arch == "" {
		return fmt.Errorf("enroll fields")
	}
	if !hostnameOK(f.Hostname) {
		return fmt.Errorf("hostname %q", f.Hostname)
	}
	return nil
}

func checkEnrollRequest(f EnrollRequest) error {
	if !RequestSecretOK(f.RequestSecret) || f.AgentVersion == "" || f.OS == "" || f.Arch == "" {
		return fmt.Errorf("enroll_request fields")
	}
	if !hostnameOK(f.Hostname) {
		return fmt.Errorf("hostname %q", f.Hostname)
	}
	return nil
}

// RequestSecretOK is the v1.30 request secret: 32 random bytes as 43
// characters of unpadded base64url.
func RequestSecretOK(s string) bool {
	if len(s) != 43 {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' && r != '_' {
			return false
		}
	}
	return true
}

// CheckEnrollPending checks a server's enroll_pending before the agent
// writes its link to the state file and the log, which install.sh prints:
// a code of the XXXX-XXXX form, an http(s) link of printable ASCII without
// spaces or quotes, an RFC 3339 expiry and an interval of 1 to 60 seconds.
func CheckEnrollPending(f EnrollPending) error {
	if len(f.UserCode) != 9 || f.UserCode[4] != '-' {
		return fmt.Errorf("user_code")
	}
	for i, r := range f.UserCode {
		if i != 4 && (r < 'A' || r > 'Z') {
			return fmt.Errorf("user_code")
		}
	}
	for _, u := range []string{f.VerificationURI, f.VerificationURIComplete} {
		if !linkOK(u) {
			return fmt.Errorf("verification_uri")
		}
	}
	if _, err := ParseTime(f.ExpiresAt); err != nil {
		return fmt.Errorf("expires_at")
	}
	if f.Interval < 1 || f.Interval > 60 {
		return fmt.Errorf("interval")
	}
	return nil
}

func linkOK(s string) bool {
	if len(s) > 512 || !(strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://")) {
		return false
	}
	for _, r := range s {
		if r <= 0x20 || r >= 0x7f || r == '"' || r == '\'' || r == '\\' || r == '`' || r == '<' || r == '>' {
			return false
		}
	}
	return true
}

func hostnameOK(s string) bool {
	if len(s) < 1 || len(s) > 63 {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
}

func checkHello(f Hello) error {
	if f.HostID == "" || f.CredentialID == "" || f.AgentVersion == "" || f.OS == "" || f.Arch == "" {
		return fmt.Errorf("hello fields")
	}
	if err := checkCaps(f); err != nil {
		return err
	}
	if f.Programs != nil {
		if f.Programs.RunAs == nil {
			return fmt.Errorf("run_as")
		}
		if f.Programs.PolicyHash != "" && !policyHashRE.MatchString(f.Programs.PolicyHash) {
			return fmt.Errorf("policy_hash")
		}
		if f.Programs.Enabled && f.Programs.PolicyHash == "" {
			return fmt.Errorf("policy_hash")
		}
		if len(f.Programs.Projects) > MaxHelloProjects {
			return fmt.Errorf("projects")
		}
		if err := checkSharedNetworks(f.Programs.SharedNetworks); err != nil {
			return err
		}
		if e := f.Programs.Edge; e != nil && !edgeImageRE.MatchString(e.Image) {
			return fmt.Errorf("edge image")
		}
		if err := checkHostFiles(f.Programs.HostFiles); err != nil {
			return err
		}
		if p := f.Programs.PrivatePorts; p != nil && !validPrivatePorts(*p) {
			return fmt.Errorf("private_ports")
		}
	}
	if f.LastUpgrade != nil && !f.LastUpgrade.Valid() {
		return fmt.Errorf("last_upgrade")
	}
	return checkDiscovered(f.Services)
}

// validPrivatePorts is the v1.34 shape: an address only with an interface.
func validPrivatePorts(p PrivatePorts) bool {
	if p.Interface == "" {
		return p.Address == ""
	}
	return privateaddr.ValidInterface(p.Interface) && (p.Address == "" || privateaddr.ValidAddress(p.Address))
}

// checkHostFiles bounds the v1.18 list. A nil list is allowed so an older
// shape still validates; the daemon always sends [].
func checkHostFiles(list []HostFileHello) error {
	if len(list) > hostfiles.MaxFiles {
		return fmt.Errorf("host_files")
	}
	for _, f := range list {
		if !hostfiles.ValidName(f.Name) || !hostfiles.ValidUnit(f.Unit) {
			return fmt.Errorf("host_files")
		}
		if _, _, ok := hostfiles.ValidPath(f.Path); !ok {
			return fmt.Errorf("host_files path")
		}
	}
	return nil
}

// checkSharedNetworks bounds the v1.13 list. A nil list is allowed so an
// older shape still validates; the daemon always sends [].
func checkSharedNetworks(list []SharedNetwork) error {
	if len(list) > MaxHelloSharedNetworks {
		return fmt.Errorf("shared_networks")
	}
	members := 0
	for _, n := range list {
		if n.Name == "" || n.Subnet == "" || n.Projects == nil {
			return fmt.Errorf("shared_networks")
		}
		members += len(n.Projects)
	}
	if members > MaxHelloNetworkMembers {
		return fmt.Errorf("shared_networks")
	}
	return nil
}

func checkCaps(f Hello) error {
	caps := f.Capabilities
	base := len(caps) == 2 && caps[0] == "metrics" && caps[1] == "probe"
	with := len(caps) == 3 && caps[0] == "metrics" && caps[1] == "probe" && caps[2] == "programs"
	if !base && !with {
		return fmt.Errorf("capabilities %v", caps)
	}
	if with && (f.Programs == nil || !f.Programs.Enabled) {
		return fmt.Errorf("programs capability")
	}
	if f.Programs != nil && f.Programs.Enabled && !with {
		return fmt.Errorf("programs enabled")
	}
	return nil
}

func checkActivity(list []ListenerActivity) error {
	last := 0
	for _, a := range list {
		if a.Port <= last || a.Port > 65535 {
			return fmt.Errorf("activity port %d", a.Port)
		}
		last = a.Port
		looked := a.Local != nil && a.Private != nil && a.Public != nil
		none := a.Local == nil && a.Private == nil && a.Public == nil
		if a.Measured && (!looked || a.Reason != "" || a.ListensOn == "") || !a.Measured && (!none || a.Reason != ReasonContainerNetwork) {
			return fmt.Errorf("activity of port %d", a.Port)
		}
		if a.ListensOn != "" && a.ListensOn != "loopback" && a.ListensOn != "all" {
			return fmt.Errorf("listens_on %q", a.ListensOn)
		}
	}
	return nil
}

func checkDiscovered(list []Discovered) error {
	seen := map[string]bool{}
	for _, d := range list {
		if !NamePattern.MatchString(d.Name) {
			return fmt.Errorf("name %q", d.Name)
		}
		if seen[d.Name] {
			return fmt.Errorf("duplicate name %q", d.Name)
		}
		seen[d.Name] = true
		if d.Ports == nil {
			return fmt.Errorf("ports null")
		}
		for _, p := range d.Ports {
			if p < 1 || p > 65535 {
				return fmt.Errorf("port %d", p)
			}
		}
		switch d.Kind {
		case "container":
			if err := checkContainer(d); err != nil {
				return err
			}
		case "systemd":
			if err := checkPlain(d); err != nil {
				return err
			}
			if d.SystemdUnit == nil || *d.SystemdUnit == "" {
				return fmt.Errorf("systemd unit")
			}
			if d.SystemdScope == nil || (*d.SystemdScope != "system" && *d.SystemdScope != "user") {
				return fmt.Errorf("systemd scope")
			}
		case "process":
			if err := checkPlain(d); err != nil {
				return err
			}
			if d.SystemdUnit != nil || d.SystemdScope != nil {
				return fmt.Errorf("process has unit")
			}
		default:
			return fmt.Errorf("kind %q", d.Kind)
		}
		if err := checkOwner(d); err != nil {
			return err
		}
	}
	return nil
}

func checkPlain(d Discovered) error {
	if d.ContainerName != nil {
		return fmt.Errorf("container_name set")
	}
	if d.ImageDigest != nil {
		return fmt.Errorf("image_digest set")
	}
	return nil
}

func checkContainer(d Discovered) error {
	if d.ContainerName == nil || !containerNameOK(*d.ContainerName) {
		return fmt.Errorf("container_name")
	}
	if d.SystemdUnit != nil || d.SystemdScope != nil || d.PID != nil || d.ProcessName != nil {
		return fmt.Errorf("container process")
	}
	if d.ImageDigest != nil && !digestRE.MatchString(*d.ImageDigest) {
		return fmt.Errorf("image_digest")
	}
	return nil
}

func containerNameOK(s string) bool {
	if s == "" || len(s) > 255 || strings.ContainsAny(s, "/\r\n\x00") {
		return false
	}
	return true
}

func checkOwner(d Discovered) error {
	if d.Owner == nil {
		return nil
	}
	switch d.Owner.Kind {
	case "program":
		return checkProgramOwner(d)
	case "image":
		return checkImageOwner(d)
	case "edge":
		return checkEdgeOwner(d)
	default:
		return fmt.Errorf("owner kind")
	}
}

func checkProgramOwner(d Discovered) error {
	if !projectSlugRE.MatchString(d.Owner.Project) || !entrySlugRE.MatchString(d.Owner.Entry) {
		return fmt.Errorf("owner name")
	}
	if d.Name != d.Owner.Entry {
		return fmt.Errorf("owner entry")
	}
	want := "deploybot-" + d.Owner.Project + "-" + d.Owner.Entry + ".service"
	if d.Kind != "systemd" || d.SystemdUnit == nil || *d.SystemdUnit != want {
		return fmt.Errorf("owner unit")
	}
	if d.SystemdScope == nil || *d.SystemdScope != "system" {
		return fmt.Errorf("owner scope")
	}
	return nil
}

func checkImageOwner(d Discovered) error {
	if !projectSlugRE.MatchString(d.Owner.Project) || !validImageEntry(d.Owner.Entry) {
		return fmt.Errorf("owner name")
	}
	if d.Kind != "container" {
		return fmt.Errorf("owner kind")
	}
	if d.Name != d.Owner.Entry {
		return fmt.Errorf("owner entry")
	}
	return nil
}

// checkEdgeOwner is v1.15 item 5: the deploybot-edge container, no project.
func checkEdgeOwner(d Discovered) error {
	if d.Owner.Project != "" || d.Owner.Entry != "" {
		return fmt.Errorf("owner name")
	}
	if d.Kind != "container" || d.Name != "deploybot-edge" || d.ContainerName == nil || *d.ContainerName != "deploybot-edge" {
		return fmt.Errorf("owner edge")
	}
	return nil
}

func validImageEntry(s string) bool {
	if !entrySlugRE.MatchString(s) {
		return false
	}
	return !strings.HasSuffix(s, "-") && !strings.HasSuffix(s, "-prev") && !strings.HasSuffix(s, "-old")
}

// rejectFieldRe is the task_reject field shape (agent-protocol v1.23): up
// to three dot-separated key names.
var rejectFieldRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}(\.[a-z][a-z0-9_]{0,31}){0,2}$`)

// ValidRejectField reports a task_reject field the agent may send.
func ValidRejectField(s string) bool {
	return len(s) <= 64 && rejectFieldRe.MatchString(s)
}

func rejectCode(c string) bool {
	switch c {
	case "wrong_host", "expired", "forbidden", "bad_spec", "unknown_service", "busy", "policy_denied":
		return true
	default:
		return false
	}
}

func checkTaskResult(raw []byte) error {
	var head struct {
		V         int             `json:"v"`
		Type      string          `json:"type"`
		TaskID    string          `json:"task_id"`
		State     string          `json:"state"`
		ErrorCode *string         `json:"error_code"`
		Payload   json.RawMessage `json:"payload"`
		Late      bool            `json:"late"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&head); err != nil {
		return err
	}
	if head.TaskID == "" {
		return fmt.Errorf("task_id")
	}
	switch head.State {
	case "succeeded", "failed", "timed_out":
	default:
		return fmt.Errorf("state %q", head.State)
	}
	if head.State == "succeeded" && head.ErrorCode != nil {
		return fmt.Errorf("succeeded with error_code")
	}
	if head.State != "succeeded" && (head.ErrorCode == nil || *head.ErrorCode == "") {
		return fmt.Errorf("missing error_code")
	}
	if len(head.Payload) == 0 {
		return fmt.Errorf("payload")
	}
	return nil
}

// ValidateSnapshot checks a host_snapshot payload.
func ValidateSnapshot(raw []byte) error {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	need := []string{"sampled_at", "cpu_percent", "mem", "disks", "load", "temp_celsius", "uptime_sec", "top"}
	if len(m) != len(need) {
		return fmt.Errorf("snapshot keys %d", len(m))
	}
	for _, k := range need {
		if _, ok := m[k]; !ok {
			return fmt.Errorf("snapshot missing %s", k)
		}
	}
	if _, err := ParseTime(unquote(m["sampled_at"])); err != nil {
		return fmt.Errorf("sampled_at: %w", err)
	}
	if err := wantNumber(m["cpu_percent"]); err != nil {
		return fmt.Errorf("cpu_percent: %w", err)
	}
	if err := wantNumber(m["uptime_sec"]); err != nil {
		return fmt.Errorf("uptime_sec: %w", err)
	}
	if err := wantNumberOrNull(m["temp_celsius"]); err != nil {
		return fmt.Errorf("temp_celsius: %w", err)
	}
	var mem map[string]json.RawMessage
	if err := json.Unmarshal(m["mem"], &mem); err != nil {
		return err
	}
	for _, k := range []string{"total", "used", "available", "used_percent"} {
		if _, ok := mem[k]; !ok {
			return fmt.Errorf("mem.%s", k)
		}
	}
	var load []json.RawMessage
	if err := json.Unmarshal(m["load"], &load); err != nil || len(load) != 3 {
		return fmt.Errorf("load")
	}
	var top []map[string]json.RawMessage
	if err := json.Unmarshal(m["top"], &top); err != nil {
		return err
	}
	if len(top) > 20 {
		return fmt.Errorf("top %d", len(top))
	}
	for _, row := range top {
		for _, k := range []string{"pid", "process_name", "user", "cmdline", "cpu_usage", "memory_rss"} {
			if _, ok := row[k]; !ok {
				return fmt.Errorf("top missing %s", k)
			}
		}
	}
	return nil
}

// ValidateProbeResult checks a probe_health payload.
func ValidateProbeResult(raw []byte) error {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	need := []string{"service", "protocol", "port", "path", "result", "http_status", "latency_ms", "checked_at"}
	if len(m) != len(need) {
		return fmt.Errorf("probe keys %d", len(m))
	}
	for _, k := range need {
		if _, ok := m[k]; !ok {
			return fmt.Errorf("probe missing %s", k)
		}
	}
	switch unquote(m["result"]) {
	case "success", "status_mismatch", "timeout", "connection_refused", "error":
	default:
		return fmt.Errorf("result")
	}
	switch unquote(m["protocol"]) {
	case "http", "tcp":
	default:
		return fmt.Errorf("protocol")
	}
	if _, err := ParseTime(unquote(m["checked_at"])); err != nil {
		return err
	}
	if err := wantNumberOrNull(m["http_status"]); err != nil {
		return err
	}
	return wantNumber(m["latency_ms"])
}

// ValidateProgramStatus checks a succeeded program_start/stop/restart/status payload.
func ValidateProgramStatus(raw []byte) error {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	need := []string{"unit", "active_state", "sub_state", "main_pid", "started_at", "ports"}
	if len(m) != len(need) {
		return fmt.Errorf("status keys %d", len(m))
	}
	for _, k := range need {
		if _, ok := m[k]; !ok {
			return fmt.Errorf("status missing %s", k)
		}
	}
	if !deploybotUnitRE.MatchString(unquote(m["unit"])) {
		return fmt.Errorf("unit")
	}
	if unquote(m["active_state"]) == "" || unquote(m["sub_state"]) == "" {
		return fmt.Errorf("state")
	}
	if err := wantIntOrNull(m["main_pid"]); err != nil {
		return fmt.Errorf("main_pid: %w", err)
	}
	if err := wantStringOrNull(m["started_at"]); err != nil {
		return fmt.Errorf("started_at: %w", err)
	}
	if !bytes.Equal(bytes.TrimSpace(m["started_at"]), []byte("null")) {
		if _, err := ParseTime(unquote(m["started_at"])); err != nil {
			return fmt.Errorf("started_at: %w", err)
		}
	}
	var ports []int
	if err := json.Unmarshal(m["ports"], &ports); err != nil {
		return fmt.Errorf("ports")
	}
	for _, p := range ports {
		if p < 1 || p > 65535 {
			return fmt.Errorf("port %d", p)
		}
	}
	return nil
}

// ValidateProgramLogs checks a succeeded program_logs payload.
func ValidateProgramLogs(raw []byte) error {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	need := []string{"unit", "lines", "truncated"}
	if len(m) != len(need) {
		return fmt.Errorf("logs keys %d", len(m))
	}
	for _, k := range need {
		if _, ok := m[k]; !ok {
			return fmt.Errorf("logs missing %s", k)
		}
	}
	if !deploybotUnitRE.MatchString(unquote(m["unit"])) {
		return fmt.Errorf("unit")
	}
	var lines []string
	if err := json.Unmarshal(m["lines"], &lines); err != nil {
		return fmt.Errorf("lines")
	}
	total := 0
	for _, line := range lines {
		if utf8.RuneCountInString(line) > 2048 {
			return fmt.Errorf("line length")
		}
		total += len(line)
	}
	if total > 64*1024 {
		return fmt.Errorf("log bytes")
	}
	return wantBool(m["truncated"])
}

// ValidateImageDeploy checks a deploy or rollback payload.
func ValidateImageDeploy(raw []byte) error {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	need := []string{"outcome", "digest", "exit_code", "status", "lines"}
	// v1.19: reason is optional, one line of at most 512 bytes, and only on
	// an outcome other than succeeded or unchanged.
	extra := 0
	if raw, ok := m["reason"]; ok {
		extra = 1
		var why string
		if err := json.Unmarshal(raw, &why); err != nil || why == "" || len(why) > 512 || !utf8.ValidString(why) {
			return fmt.Errorf("reason")
		}
		for _, r := range why {
			if r < 0x20 || r == 0x7f {
				return fmt.Errorf("reason")
			}
		}
		if o := unquote(m["outcome"]); o == "succeeded" || o == "unchanged" {
			return fmt.Errorf("reason on %s", o)
		}
	}
	if len(m) != len(need)+extra {
		return fmt.Errorf("deploy keys %d", len(m))
	}
	for _, k := range need {
		if _, ok := m[k]; !ok {
			return fmt.Errorf("deploy missing %s", k)
		}
	}
	switch unquote(m["outcome"]) {
	case "succeeded", "unchanged", "failed", "timeout", "rolled_back", "rollback_failed", "image_unavailable", "forbidden_spec", "conflict":
	default:
		return fmt.Errorf("outcome")
	}
	if err := wantDigestOrNull(m["digest"]); err != nil {
		return fmt.Errorf("digest: %w", err)
	}
	if err := wantIntOrNull(m["exit_code"]); err != nil {
		return fmt.Errorf("exit_code: %w", err)
	}
	if err := validateImageStatus(m["status"]); err != nil {
		return err
	}
	return validateLogLines(m["lines"])
}

// ValidateImageStatus checks a start, stop, restart, status, or remove payload.
func ValidateImageStatus(raw []byte) error {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	if len(m) != 1 {
		return fmt.Errorf("status keys %d", len(m))
	}
	rawStatus, ok := m["status"]
	if !ok {
		return fmt.Errorf("status missing")
	}
	return validateImageStatus(rawStatus)
}

// ValidateImageLogs checks an image_logs payload.
func ValidateImageLogs(raw []byte) error {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	need := []string{"container", "lines", "truncated"}
	if len(m) != len(need) {
		return fmt.Errorf("logs keys %d", len(m))
	}
	for _, k := range need {
		if _, ok := m[k]; !ok {
			return fmt.Errorf("logs missing %s", k)
		}
	}
	if err := wantString(m["container"]); err != nil {
		return fmt.Errorf("container")
	}
	if len(unquote(m["container"])) > 255 {
		return fmt.Errorf("container")
	}
	if err := validateLogLines(m["lines"]); err != nil {
		return err
	}
	return wantBool(m["truncated"])
}

func validateImageStatus(raw json.RawMessage) error {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	need := []string{"container", "state", "exit_code", "restart_count", "started_at", "finished_at", "digest", "ports"}
	if len(m) != len(need) {
		return fmt.Errorf("image status keys %d", len(m))
	}
	for _, k := range need {
		if _, ok := m[k]; !ok {
			return fmt.Errorf("image status missing %s", k)
		}
	}
	if err := wantStringOrNull(m["container"]); err != nil {
		return fmt.Errorf("container: %w", err)
	}
	if !bytes.Equal(bytes.TrimSpace(m["container"]), []byte("null")) && !containerNameOK(unquote(m["container"])) {
		return fmt.Errorf("container")
	}
	switch unquote(m["state"]) {
	case "running", "exited", "created", "paused", "restarting", "dead", "missing":
	default:
		return fmt.Errorf("state")
	}
	if err := wantIntOrNull(m["exit_code"]); err != nil {
		return fmt.Errorf("exit_code: %w", err)
	}
	if err := wantInt(m["restart_count"]); err != nil {
		return fmt.Errorf("restart_count: %w", err)
	}
	if err := wantStringOrNull(m["started_at"]); err != nil {
		return fmt.Errorf("started_at: %w", err)
	}
	if err := wantStringOrNull(m["finished_at"]); err != nil {
		return fmt.Errorf("finished_at: %w", err)
	}
	if err := wantDigestOrNull(m["digest"]); err != nil {
		return fmt.Errorf("digest: %w", err)
	}
	var ports []int
	if err := json.Unmarshal(m["ports"], &ports); err != nil {
		return fmt.Errorf("ports")
	}
	for _, p := range ports {
		if p < 1 || p > 65535 {
			return fmt.Errorf("port %d", p)
		}
	}
	return nil
}

func validateLogLines(raw json.RawMessage) error {
	var lines []string
	if err := json.Unmarshal(raw, &lines); err != nil {
		return fmt.Errorf("lines")
	}
	total := 0
	for _, line := range lines {
		if utf8.RuneCountInString(line) > 2048 {
			return fmt.Errorf("line length")
		}
		total += len(line)
	}
	if total > 64*1024 {
		return fmt.Errorf("log bytes")
	}
	return nil
}

func wantDigestOrNull(raw json.RawMessage) error {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil
	}
	if err := wantString(raw); err != nil {
		return err
	}
	if !digestRE.MatchString(unquote(raw)) {
		return fmt.Errorf("digest")
	}
	return nil
}

func wantStringOrNull(raw json.RawMessage) error {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil
	}
	return wantString(raw)
}

func wantIntOrNull(raw json.RawMessage) error {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil
	}
	return wantInt(raw)
}

func wantBool(raw json.RawMessage) error {
	switch string(bytes.TrimSpace(raw)) {
	case "true", "false":
		return nil
	default:
		return fmt.Errorf("not a bool")
	}
}

func unquote(raw json.RawMessage) string {
	var s string
	_ = json.Unmarshal(raw, &s)
	return s
}

func wantNumber(raw json.RawMessage) error {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] == '"' || bytes.Equal(raw, []byte("null")) {
		return fmt.Errorf("not a number")
	}
	var n json.Number
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&n); err != nil {
		return err
	}
	return nil
}

func wantNumberOrNull(raw json.RawMessage) error {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil
	}
	return wantNumber(raw)
}

type fieldKind int

const (
	kindFloat fieldKind = iota
	kindInt
	kindString
	kindNullInt
	kindNullFloat
)

var measurementFields = map[string]map[string]fieldKind{
	"cpu": {
		"usage_user": kindFloat, "usage_system": kindFloat,
		"usage_idle": kindFloat, "usage_iowait": kindFloat,
	},
	"mem": {
		"total": kindInt, "available": kindInt, "used": kindInt, "used_percent": kindFloat,
	},
	"disk": {
		"total": kindInt, "used": kindInt, "free": kindInt, "used_percent": kindFloat,
	},
	"diskio": {"read_bytes": kindInt, "write_bytes": kindInt},
	"net":    {"bytes_recv": kindInt, "bytes_sent": kindInt},
	"system": {
		"load1": kindFloat, "load5": kindFloat, "load15": kindFloat,
		"uptime": kindInt, "n_cpus": kindInt,
	},
	"temp":    {"celsius": kindFloat},
	"process": {"cpu_usage": kindFloat, "memory_rss": kindInt, "memory_usage": kindFloat, "num_threads": kindInt, "started_at": kindString},
	"health":  {"result": kindString, "http_status": kindNullInt, "latency_ms": kindNullFloat},
}

var requiredFields = map[string][]string{
	"cpu":     {"usage_user", "usage_system", "usage_idle", "usage_iowait"},
	"mem":     {"total", "available", "used", "used_percent"},
	"disk":    {"total", "used", "free", "used_percent"},
	"diskio":  {"read_bytes", "write_bytes"},
	"net":     {"bytes_recv", "bytes_sent"},
	"system":  {"load1", "load5", "load15", "uptime", "n_cpus"},
	"temp":    {"celsius"},
	"process": {"memory_rss", "memory_usage", "num_threads", "started_at"},
	"health":  {"result", "http_status", "latency_ms"},
}

var measurementTags = map[string]map[string]bool{
	"cpu":     {"cpu": true},
	"mem":     {},
	"disk":    {"path": true, "fstype": true},
	"diskio":  {"name": true},
	"net":     {"interface": true},
	"system":  {},
	"temp":    {"sensor": true},
	"process": {"pid": true, "process_name": true, "user": true, "cmdline": true, "service": false},
	// check_id and port are required for http and tcp and forbidden for docker.
	// checkHealth applies that split. service and protocol are always required.
	"health": {"service": true, "check_id": false, "protocol": true, "port": false},
}

func checkMetrics(raw []byte) error {
	var head struct {
		V       int    `json:"v"`
		Type    string `json:"type"`
		BatchID string `json:"batch_id"`
		Samples []struct {
			M    string                     `json:"m"`
			T    string                     `json:"t"`
			Tags map[string]json.RawMessage `json:"tags"`
			F    map[string]json.RawMessage `json:"f"`
		} `json:"samples"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&head); err != nil {
		return err
	}
	if _, err := parseUUID(head.BatchID); err != nil {
		return fmt.Errorf("batch_id: %w", err)
	}
	if len(head.Samples) > MaxSamples {
		return fmt.Errorf("samples %d", len(head.Samples))
	}
	for i, s := range head.Samples {
		if err := checkSample(s.M, s.T, s.Tags, s.F); err != nil {
			return fmt.Errorf("sample %d: %w", i, err)
		}
	}
	return nil
}

func checkSample(m, ts string, tags, fields map[string]json.RawMessage) error {
	allowF, ok := measurementFields[m]
	if !ok {
		return fmt.Errorf("m %q", m)
	}
	if _, err := ParseTime(ts); err != nil {
		return fmt.Errorf("t: %w", err)
	}
	allowT, ok := measurementTags[m]
	if !ok {
		return fmt.Errorf("tags for %s", m)
	}
	if tags == nil {
		return fmt.Errorf("tags null")
	}
	for k := range tags {
		opt, known := allowT[k]
		if !known && !opt {
			return fmt.Errorf("tag %s", k)
		}
		if _, known := allowT[k]; !known {
			return fmt.Errorf("tag %s", k)
		}
		if err := wantString(tags[k]); err != nil {
			return fmt.Errorf("tag %s: %w", k, err)
		}
	}
	for k, req := range allowT {
		if req {
			if _, ok := tags[k]; !ok {
				return fmt.Errorf("missing tag %s", k)
			}
		}
	}
	if err := checkTagValues(m, tags); err != nil {
		return err
	}
	for k, raw := range fields {
		kind, ok := allowF[k]
		if !ok {
			return fmt.Errorf("field %s", k)
		}
		if err := checkFieldType(kind, raw); err != nil {
			return fmt.Errorf("field %s: %w", k, err)
		}
	}
	for _, k := range requiredFields[m] {
		if _, ok := fields[k]; !ok {
			return fmt.Errorf("missing field %s", k)
		}
	}
	if m == "health" {
		if err := checkHealth(tags, fields); err != nil {
			return err
		}
	}
	if m == "process" {
		if utf8.RuneCountInString(unquote(tags["cmdline"])) > CmdlineMax {
			return fmt.Errorf("cmdline length")
		}
		if s, ok := fields["started_at"]; ok {
			if _, err := ParseTime(unquote(s)); err != nil {
				return fmt.Errorf("started_at: %w", err)
			}
		}
	}
	return nil
}

func checkTagValues(m string, tags map[string]json.RawMessage) error {
	switch m {
	case "cpu":
		if unquote(tags["cpu"]) != "cpu-total" {
			return fmt.Errorf("cpu tag")
		}
	case "diskio":
		if !WholeDisk.MatchString(unquote(tags["name"])) {
			return fmt.Errorf("diskio name")
		}
	case "net":
		iface := unquote(tags["interface"])
		if iface == "" || iface == "lo" {
			return fmt.Errorf("interface %q", iface)
		}
	}
	return nil
}

func checkHealth(tags, fields map[string]json.RawMessage) error {
	switch unquote(tags["protocol"]) {
	case "http", "tcp":
		if _, ok := tags["check_id"]; !ok {
			return fmt.Errorf("missing tag check_id")
		}
		rawPort, ok := tags["port"]
		if !ok {
			return fmt.Errorf("missing tag port")
		}
		n, err := strconv.Atoi(unquote(rawPort))
		if err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("port")
		}
		if isNull(fields["latency_ms"]) {
			return fmt.Errorf("latency_ms")
		}
		switch unquote(fields["result"]) {
		case "success", "status_mismatch", "timeout", "connection_refused", "error":
		default:
			return fmt.Errorf("health result")
		}
	case "docker":
		if _, ok := tags["check_id"]; ok {
			return fmt.Errorf("tag check_id")
		}
		if _, ok := tags["port"]; ok {
			return fmt.Errorf("tag port")
		}
		if !isNull(fields["http_status"]) || !isNull(fields["latency_ms"]) {
			return fmt.Errorf("docker health fields")
		}
		switch unquote(fields["result"]) {
		case "success", "unhealthy":
		default:
			return fmt.Errorf("health result")
		}
	default:
		return fmt.Errorf("protocol")
	}
	return nil
}

func isNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func wantString(raw json.RawMessage) error {
	raw = bytes.TrimSpace(raw)
	if len(raw) < 2 || raw[0] != '"' {
		return fmt.Errorf("not a string")
	}
	return nil
}

func checkFieldType(kind fieldKind, raw json.RawMessage) error {
	raw = bytes.TrimSpace(raw)
	switch kind {
	case kindFloat:
		return wantNumber(raw)
	case kindInt:
		return wantInt(raw)
	case kindString:
		return wantString(raw)
	case kindNullInt:
		if bytes.Equal(raw, []byte("null")) {
			return nil
		}
		return wantInt(raw)
	case kindNullFloat:
		return wantNumberOrNull(raw)
	default:
		return fmt.Errorf("kind")
	}
}

func wantInt(raw json.RawMessage) error {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] == '"' || bytes.ContainsAny(raw, ".eE") {
		return fmt.Errorf("not an int")
	}
	var n json.Number
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&n); err != nil {
		return err
	}
	if _, err := n.Int64(); err != nil {
		return err
	}
	return nil
}

// parseUUID checks the canonical 8-4-4-4-12 hex form without pulling uuid
// into every caller of the validator. The agent itself uses google/uuid.
func parseUUID(s string) (string, error) {
	if len(s) != 36 {
		return "", fmt.Errorf("len")
	}
	for i, r := range s {
		switch i {
		case 8, 13, 18, 23:
			if r != '-' {
				return "", fmt.Errorf("dash")
			}
		default:
			if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
				return "", fmt.Errorf("hex")
			}
		}
	}
	return strings.ToLower(s), nil
}

// ValidOrgSlug reports whether s is an org slug as hello_ok.org carries it
// (v1.32): the api-v1 org slug grammar, safe to log and print unquoted.
func ValidOrgSlug(s string) bool { return orgSlugRE.MatchString(s) }
