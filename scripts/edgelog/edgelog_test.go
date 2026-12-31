// Package edgelog runs the Caddy version of the pinned edge image with the
// two parts the helper adds to its config (internal/agent/edge/logparts.go)
// and checks that no log line names a visitor. It is a module of its own, so
// Caddy and quic-go never become dependencies of the agent or the helper.
//
//	cd scripts/edgelog && go test -count=1 ./...
//
// It takes ports 80 and 443 on the machine, so run it as root or in a
// container. go test ./... from the repo root does not run it.
//
// Run it before the edge's image moves (PinnedImage and PinnedCaddy in
// internal/agent/edge/edge.go) and before a change to the two parts. For a new
// image, first set this module's Caddy to the image's version:
//
//	go get github.com/caddyserver/caddy/v2@vX.Y.Z && go mod tidy
//
// TestEdgeLogTestUsesPinnedCaddy in the change gates fails while the two
// differ. Paste the result into the pull request.
package edgelog

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/more-than-code/bot-agent/internal/agent/edge"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
)

const (
	visitorIP = "127.0.0.77" // the address the test's requests come from
	hostDown  = "down.example.com"
	hostCut   = "cut.example.com"
)

// secrets are the visitor's values no line may hold. Every request sends all
// of them.
var secrets = map[string]string{
	"address":      visitorIP,
	"header value": "203.0.113.9",
	"user agent":   "VisitorUA",
	"cookie":       "cookiesecret",
	"path":         "pathsecret",
	"query":        "querysecret",
}

// leftOut are the keys no line may have, at any depth.
var leftOut = []string{"remote", "remote_addr", "remote_ip", "remote_port", "client_ip", "user_agent", "headers", "uri"}

func TestEdgeLogHasNoVisitor(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "caddy")
	if out, err := exec.Command("go", "build", "-o", bin, "github.com/caddyserver/caddy/v2/cmd/caddy").CombinedOutput(); err != nil {
		t.Fatalf("build caddy: %v\n%s", err, out)
	}
	down, cut := closedPort(t), startApp(t)
	bare := serverConfig(t, down, cut)
	parts, err := edge.AddLogParts(bare)
	if err != nil {
		t.Fatal(err)
	}

	// Without the parts the visitor is in the log: the requests below do
	// reach the lines this test is about.
	t.Run("without the parts", func(t *testing.T) {
		c := startCaddy(t, bin, bare)
		visit(t)
		log := c.stop(t)
		for what, secret := range secrets {
			if what != "cookie" && !strings.Contains(log, secret) { // Caddy hides cookies itself
				t.Errorf("the %s is in no line, so this test proves nothing about it", what)
			}
		}
	})
	t.Run("started with the parts", func(t *testing.T) {
		c := startCaddy(t, bin, parts)
		visit(t)
		check(t, c.stop(t))
	})
	t.Run("parts loaded into a running edge", func(t *testing.T) {
		c := startCaddy(t, bin, bare)
		c.load(t, parts)
		before := len(c.log(t)) // the load itself is still written by the old logger
		visit(t)
		check(t, c.stop(t)[before:])
	})
}

// check reads the log of one round of visit.
func check(t *testing.T, log string) {
	t.Helper()
	for what, secret := range secrets {
		if i := strings.Index(log, secret); i >= 0 {
			from := strings.LastIndex(log[:i], "\n") + 1
			line, _, _ := strings.Cut(log[from:], "\n")
			t.Errorf("the visitor's %s is in the log: %s", what, line)
		}
	}
	protos, hosts := map[string]bool{}, map[string]bool{}
	refused, farEnd := false, false
	for line := range strings.Lines(log) {
		var v map[string]any
		if err := json.Unmarshal([]byte(line), &v); err != nil {
			t.Errorf("not a JSON line: %s", line)
			continue
		}
		if key := findKey(v, leftOut); key != "" {
			t.Errorf("field %q in the log: %s", key, line)
		}
		if v["logger"] != "http.log.error" {
			continue
		}
		req, _ := v["request"].(map[string]any)
		proto, _ := req["proto"].(string)
		host, _ := req["host"].(string)
		protos[proto], hosts[host] = true, true
		first, _ := v["first_error"].(map[string]any)
		reason, _ := first["msg"].(string)
		if reason == "" || first["status"] == nil || v["ts"] == nil {
			t.Errorf("no time, status or reason: %s", line)
		}
		refused = refused || strings.Contains(reason, "connection refused")
		farEnd = farEnd || strings.Contains(reason, "->visitor:")
	}
	for _, p := range []string{"HTTP/1.1", "HTTP/2.0", "HTTP/3.0"} {
		if !protos[p] {
			t.Errorf("no error line for %s", p)
		}
	}
	if !hosts[hostDown] || !hosts[hostCut] {
		t.Errorf("apps in the log: %v", hosts)
	}
	if !refused || !farEnd {
		t.Errorf("reasons: connection refused %v, a visitor's connection %v", refused, farEnd)
	}
}

func findKey(v any, keys []string) string {
	switch v := v.(type) {
	case map[string]any:
		for k, sub := range v {
			if slices.Contains(keys, strings.ToLower(k)) {
				return k
			}
			if got := findKey(sub, keys); got != "" {
				return got
			}
		}
	case []any:
		for _, sub := range v {
			if got := findKey(sub, keys); got != "" {
				return got
			}
		}
	}
	return ""
}

// serverConfig is a config as the API sends it, checked by the helper's own
// allowlist: one app that is down and one that breaks its answers.
func serverConfig(t *testing.T, down, cut int) []byte {
	t.Helper()
	route := func(host string, port int) string {
		return fmt.Sprintf(`{"match":[{"host":[%q]}],"handle":[{"handler":"subroute","routes":[`+
			`{"handle":[{"handler":"encode","encodings":{"gzip":{},"zstd":{}},"prefer":["zstd","gzip"]}]},`+
			`{"handle":[{"handler":"reverse_proxy","upstreams":[{"dial":"127.0.0.1:%d"}],"stream_close_delay":"1h"}]}]}]}`, host, port)
	}
	cfg := `{"admin":{"listen":"unix//run/edge/admin.sock"},"apps":{"http":{"servers":{"edge":{"listen":[":443"],"routes":[` +
		route(hostDown, down) + `,` + route(hostCut, cut) + `]}}},"tls":{"automation":{"policies":[{"subjects":["` +
		hostDown + `","` + hostCut + `"],"issuers":[{"module":"internal"}]}]}}}}`
	if _, err := edge.ParseApply([]byte(`{"config":` + cfg + `,"config_hash":"` + edge.HashConfig([]byte(cfg)) + `"}`)); err != nil {
		t.Fatal(err)
	}
	return []byte(cfg)
}

type caddy struct {
	cmd  *exec.Cmd
	dir  string
	sock string
}

// startCaddy runs cfg with the few paths a container would give it: the admin
// socket and the certificate store go into a directory of the test.
func startCaddy(t *testing.T, bin string, cfg []byte) *caddy {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "edgelog") // a socket path has to be short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	c := &caddy{dir: dir, sock: filepath.Join(dir, "admin.sock")}
	file := filepath.Join(dir, "config.json")
	if err := os.WriteFile(file, c.local(t, cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	// O_APPEND, so that the log keeps its place for more than one reader.
	out, err := os.OpenFile(filepath.Join(dir, "log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	c.cmd = exec.Command(bin, "run", "--config", file)
	c.cmd.Stderr = out
	c.cmd.Env = append(os.Environ(), "HOME="+dir, "XDG_DATA_HOME="+dir, "XDG_CONFIG_HOME="+dir)
	if err := c.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.cmd.Process.Kill() })
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if s, err := dialTLS(hostDown); err == nil {
			s.Close()
			if s, err := dialTLS(hostCut); err == nil {
				s.Close()
				return c
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("caddy does not answer on port 443:\n%s", c.log(t))
		}
	}
}

func (c *caddy) local(t *testing.T, cfg []byte) []byte {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal(cfg, &v); err != nil {
		t.Fatal(err)
	}
	v["admin"] = map[string]any{"listen": "unix/" + c.sock}
	v["storage"] = map[string]any{"module": "file_system", "root": filepath.Join(c.dir, "data")}
	v["apps"].(map[string]any)["pki"] = map[string]any{"certificate_authorities": map[string]any{"local": map[string]any{"install_trust": false}}}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (c *caddy) load(t *testing.T, cfg []byte) {
	t.Helper()
	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", c.sock)
	}}}
	res, err := hc.Post("http://127.0.0.1/load", "application/json", bytes.NewReader(c.local(t, cfg)))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(res.Body)
		t.Fatalf("load: %d %s", res.StatusCode, b)
	}
}

func (c *caddy) log(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(c.dir, "log"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// stop ends Caddy and returns its whole log. It does not wait for a clean
// end, which takes as long as the slowest client: visit has waited for the
// last lines.
func (c *caddy) stop(t *testing.T) string {
	t.Helper()
	_ = c.cmd.Process.Kill()
	_ = c.cmd.Wait()
	return c.log(t)
}

func closedPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// startApp is an app that breaks its answers; the word in the request's path
// says how.
func startApp(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serveBroken(c)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

func serveBroken(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	first, err := r.ReadString('\n')
	if err != nil {
		return
	}
	for line := first; strings.TrimSpace(line) != ""; {
		if line, err = r.ReadString('\n'); err != nil {
			return
		}
	}
	switch {
	case strings.Contains(first, "/reset"):
	case strings.Contains(first, "/partial"):
		io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 100000\r\n\r\nabc")
	case strings.Contains(first, "/garbage"):
		io.WriteString(c, "NOT HTTP\r\n\r\n")
	case strings.Contains(first, "/upload"):
		io.Copy(io.Discard, r)
	case strings.Contains(first, "/slow"):
		io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 100000000\r\n\r\n")
		for range 1500 {
			if _, err := c.Write(make([]byte, 65536)); err != nil {
				return
			}
		}
	}
}

const (
	target  = "/pathsecret?email=querysecret"
	headers = "CF-Connecting-IP: 203.0.113.9\r\nX-Forwarded-For: 203.0.113.9\r\nUser-Agent: VisitorUA\r\nCookie: a=cookiesecret\r\n"
)

func dialFrom(port int) (net.Conn, error) {
	d := net.Dialer{Timeout: 3 * time.Second, LocalAddr: &net.TCPAddr{IP: net.ParseIP(visitorIP)}}
	return d.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
}

func dialTLS(host string) (*tls.Conn, error) {
	c, err := dialFrom(443)
	if err != nil {
		return nil, err
	}
	s := tls.Client(c, &tls.Config{ServerName: host, InsecureSkipVerify: true})
	if err := s.Handshake(); err != nil {
		c.Close()
		return nil, err
	}
	return s, nil
}

// visit makes every kind of failed request Caddy writes a line for.
func visit(t *testing.T) {
	t.Helper()
	// HTTP/1.1, by hand: a client library would not break off like this.
	raw := func(host, method, path, more string, wait time.Duration, reset bool) string {
		s, err := dialTLS(host)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(s, "%s %s%s HTTP/1.1\r\nHost: %s\r\n%s%s", method, path, target, host, headers, more)
		s.SetReadDeadline(time.Now().Add(wait))
		answer, _ := io.ReadAll(io.LimitReader(s, 1000))
		if reset {
			s.NetConn().(*net.TCPConn).SetLinger(0)
			s.NetConn().Close()
		} else {
			s.Close()
		}
		return string(answer)
	}
	const done = "Connection: close\r\n\r\n"
	if a := raw(hostDown, "GET", "", done, 3*time.Second, false); !strings.HasPrefix(a, "HTTP/1.1 502 Bad Gateway\r\n") || !strings.HasSuffix(a, "\r\n\r\n") {
		t.Errorf("the answer for an app that is down changed: %q", a)
	}
	for _, how := range []string{"/reset", "/partial", "/garbage"} {
		raw(hostCut, "GET", how, done, 3*time.Second, false)
	}
	for _, reset := range []bool{false, true} {
		raw(hostCut, "POST", "/upload", "Content-Length: 1000000\r\n\r\n"+strings.Repeat("y", 50000), 300*time.Millisecond, reset)
		raw(hostCut, "GET", "/slow", "\r\n", time.Second, reset)
		raw(hostDown, "POST", "", "Transfer-Encoding: chunked\r\n\r\nZZ", 200*time.Millisecond, reset)
	}
	// Not every reset names the visitor's connection in its reason; a few do.
	for range 8 {
		raw(hostCut, "POST", "/upload", "Content-Length: 1000000\r\n\r\n"+strings.Repeat("y", 50000), 100*time.Millisecond, true)
	}
	raw(hostCut, "POST", "/upload", "Transfer-Encoding: chunked\r\n\r\nZZZ\r\n", 300*time.Millisecond, false)
	// Port 80: the redirect server also answers certificate checks.
	if s, err := dialFrom(80); err != nil {
		t.Error(err)
	} else {
		fmt.Fprintf(s, "GET /.well-known/acme-challenge%s HTTP/1.1\r\nHost: %s\r\n%s%s", target, hostDown, headers, done)
		io.Copy(io.Discard, s)
		s.Close()
	}
	if s, err := dialFrom(443); err != nil {
		t.Error(err)
	} else {
		io.WriteString(s, "not TLS\r\n\r\n")
		s.Close()
	}

	h2 := &http.Transport{
		ForceAttemptHTTP2: true,
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
		DialContext:       func(context.Context, string, string) (net.Conn, error) { return dialFrom(443) },
	}
	defer h2.CloseIdleConnections()
	requests(t, h2, 2)

	u, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP(visitorIP)})
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	qt := &quic.Transport{Conn: u}
	defer qt.Close()
	h3 := &http3.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		Dial: func(ctx context.Context, _ string, tc *tls.Config, qc *quic.Config) (*quic.Conn, error) {
			return qt.DialEarly(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 443}, tc, qc)
		},
	}
	defer h3.Close()
	requests(t, h3, 3)
	time.Sleep(500 * time.Millisecond) // the lines of requests given up last
}

// requests are the failures over HTTP/2 and HTTP/3.
func requests(t *testing.T, rt http.RoundTripper, major int) {
	t.Helper()
	do := func(method, host, path string, body io.Reader) {
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, method, "https://"+host+path+target, body)
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.Lines(headers) {
			k, v, _ := strings.Cut(strings.TrimSpace(line), ": ")
			req.Header.Set(k, v)
		}
		res, err := rt.RoundTrip(req)
		if err != nil {
			if host == hostDown { // a broken answer may end the stream before its headers
				t.Errorf("HTTP/%d %s%s: %v", major, host, path, err)
			}
			return
		}
		defer res.Body.Close()
		io.Copy(io.Discard, io.LimitReader(res.Body, 1000))
		if res.ProtoMajor != major || host == hostDown && res.StatusCode != http.StatusBadGateway {
			t.Errorf("HTTP/%d %s%s: %s %d", major, host, path, res.Proto, res.StatusCode)
		}
	}
	do("GET", hostDown, "", nil)
	do("GET", hostCut, "/reset", nil)
	do("GET", hostCut, "/partial", nil)
	do("GET", hostCut, "/slow", nil)
	do("POST", hostCut, "/upload", &brokenBody{})
}

// brokenBody fails in the middle of an upload.
type brokenBody struct{ n int }

func (b *brokenBody) Read(p []byte) (int, error) {
	if b.n++; b.n > 20 {
		return 0, io.ErrUnexpectedEOF
	}
	time.Sleep(20 * time.Millisecond)
	return len(p), nil
}
