package edge

import "bytes"

// The edge's log keeps the fault and leaves out the visitor (agent-protocol
// v1.42, docs/spec-edge-log-fields.md). The helper adds two fixed parts to
// the config the server sent, just before Caddy sees it. Nothing from a
// request, the server or runner.toml goes into them.
//
// They depend on the lines Caddy writes. Run scripts/edgelog against a new
// Caddy version before PinnedImage moves.
const (
	// LabelLog marks a container whose whole log was written with the parts.
	// An edge container without it is made new on the next apply, which also
	// deletes its older log lines.
	LabelLog      = "dev.deploybot.edge_log"
	LabelLogValue = "1"

	// loggingPart goes right after the config's opening brace. The filter
	// encoder cannot reach a line's own message, only its fields; errorsPart
	// covers the message. http.stdlib writes crash traces as free text.
	loggingPart = `"logging":{"logs":{"default":{"exclude":["http.stdlib"],"encoder":{"format":"filter","wrap":{"format":"json"},"fields":{` +
		`"remote":{"filter":"delete"},` +
		`"remote_addr":{"filter":"delete"},` +
		`"remote_ip":{"filter":"delete"},` +
		`"remote_port":{"filter":"delete"},` +
		`"user_agent":{"filter":"delete"},` +
		`"uri":{"filter":"delete"},` +
		`"request>remote_ip":{"filter":"delete"},` +
		`"request>remote_port":{"filter":"delete"},` +
		`"request>client_ip":{"filter":"delete"},` +
		`"request>headers":{"filter":"delete"},` +
		`"request>uri":{"filter":"delete"},` +
		`"error":` + farEndFilter + `,` +
		`"msg":` + farEndFilter +
		`}}}}},`

	// farEndFilter replaces the far end of a connection to port 80 or 443 in
	// a network error's text ("read tcp <edge>:443-><visitor>:50000: ...").
	farEndFilter = `{"filter":"regexp","regexp":"(:(?:80|443)->)\\S+","value":"${1}visitor:"}`

	// errorsPart goes before each server's listen. For a 5xx it makes Caddy
	// log a fixed message with the reason in first_error.msg, where the
	// filter reaches it. The answer to the visitor stays the same.
	errorsPart = `"errors":{"routes":[{"match":[{"vars_regexp":{"{http.error.status_code}":{"pattern":"^5"}}}],"handle":[{"handler":"error"}]}]},`

	// serverListen is the text errorsPart goes in front of. In the compact
	// config the schema accepts it stands once in each server, and never
	// inside a string, where its quotes would be escaped.
	serverListen = `"listen":["` + listenHTTPS + `"]`

	// MaxApplied bounds config.json, which is the server's config (at most
	// MaxConfig) with the parts. It is a memory guard for reading the file.
	MaxApplied = 2 * MaxConfig
)

// AddLogParts is the config Caddy runs: cfg, which ParseApply accepted, with
// the two fixed parts. It refuses a cfg whose servers do not each spell their
// listen address as serverListen.
func AddLogParts(cfg []byte) ([]byte, error) {
	servers, err := countServers(cfg)
	if err != nil {
		return nil, err
	}
	if bytes.Count(cfg, []byte(serverListen)) != servers {
		return nil, bad("apps.http.servers")
	}
	if len(cfg)+len(loggingPart)+servers*len(errorsPart) > MaxApplied {
		return nil, bad("config")
	}
	return insertLogParts(cfg), nil
}

// StripLogParts gives back the bytes AddLogParts got. ok is false when b
// does not hold exactly the parts of this version.
func StripLogParts(b []byte) (cfg []byte, ok bool) {
	rest, found := bytes.CutPrefix(b, []byte("{"+loggingPart))
	if !found {
		return nil, false
	}
	cfg = append([]byte("{"), bytes.ReplaceAll(rest, []byte(errorsPart+serverListen), []byte(serverListen))...)
	if !bytes.Equal(insertLogParts(cfg), b) {
		return nil, false
	}
	return cfg, true
}

func insertLogParts(cfg []byte) []byte {
	out := append([]byte("{"+loggingPart), cfg[1:]...)
	return bytes.ReplaceAll(out, []byte(serverListen), []byte(errorsPart+serverListen))
}

// countServers is the number of servers in a config of the accepted shape.
func countServers(cfg []byte) (int, error) {
	root, err := parseTree(cfg)
	if err != nil {
		return 0, err
	}
	servers := root.child("apps").child("http").child("servers")
	if servers == nil {
		return 0, nil
	}
	return len(servers.keys), nil
}

// child is the value of key in an object, or nil.
func (n *node) child(key string) *node {
	if n == nil {
		return nil
	}
	for i, k := range n.keys {
		if k == key {
			return n.vals[i]
		}
	}
	return nil
}
