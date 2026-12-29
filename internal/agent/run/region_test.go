package run

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/more-than-code/bot-agent/internal/agent/collect"
	"github.com/more-than-code/bot-agent/internal/agent/fakeserver"
	"github.com/more-than-code/bot-agent/internal/agent/protocol"
)

// regionFrom asks a stand-in for the provider instead of its own address.
func regionFrom(t *testing.T, provider string, h http.HandlerFunc) (string, time.Duration) {
	t.Helper()
	srv := httptest.NewServer(h)
	defer srv.Close()
	ask := regionAsks[provider]
	ask.base = srv.URL
	start := time.Now()
	region, err := ask.region(context.Background())
	if (err == nil) != (region != "") {
		t.Fatalf("region %q with error %v", region, err)
	}
	return region, time.Since(start)
}

// withToken answers path only to the session token it gave out.
func withToken(header, path, region string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/latest/api/token" && r.Header.Get(header+"-ttl-seconds") == "60":
			_, _ = w.Write([]byte("tok-1"))
		case r.Method == http.MethodGet && r.URL.Path == path && r.Header.Get(header) == "tok-1":
			_, _ = w.Write([]byte(region))
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}
}

func withHeader(header, value, uri, answer string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.RequestURI() != uri || r.Header.Get(header) != value {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(answer))
	}
}

func TestRegionOfEachProvider(t *testing.T) {
	// A proxy from the environment must not see the question.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	for provider, tc := range map[string]struct {
		h    http.HandlerFunc
		want string
	}{
		"aws":     {withToken("X-aws-ec2-metadata-token", "/latest/meta-data/placement/region", "ap-southeast-2"), "ap-southeast-2"},
		"gcp":     {withHeader("Metadata-Flavor", "Google", "/computeMetadata/v1/instance/zone", "projects/12/zones/australia-southeast1-b"), "australia-southeast1"},
		"azure":   {withHeader("Metadata", "true", "/metadata/instance/compute/location?api-version=2019-06-01&format=text", "newzealandnorth"), "newzealandnorth"},
		"alibaba": {withToken("X-aliyun-ecs-metadata-token", "/latest/meta-data/region-id", "cn-hangzhou\n"), "cn-hangzhou"},
	} {
		if got, _ := regionFrom(t, provider, tc.h); got != tc.want {
			t.Errorf("%s: %q, want %q", provider, got, tc.want)
		}
	}
	if len(regionAsks) != 4 {
		t.Fatalf("%d providers, 4 tested", len(regionAsks))
	}
}

func TestRegionBadAnswers(t *testing.T) {
	var followed atomic.Bool
	text := func(s string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(s)) }
	}
	for name, h := range map[string]http.HandlerFunc{
		"empty":      text(""),
		"a page":     text("<html>Sign in</html>"),
		"upper case": text("New Zealand North"),
		"too long":   text(strings.Repeat("a", 65)),
		"huge":       text(strings.Repeat("a", 1<<20)),
		"error": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(500)
			_, _ = w.Write([]byte("newzealandnorth"))
		},
		"huge headers": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Fill", strings.Repeat("a", 64<<10))
			_, _ = w.Write([]byte("newzealandnorth"))
		},
		"redirect": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/elsewhere" {
				followed.Store(true)
				_, _ = w.Write([]byte("newzealandnorth"))
				return
			}
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		},
	} {
		if got, _ := regionFrom(t, "azure", h); got != "" {
			t.Errorf("%s: %q", name, got)
		}
	}
	if followed.Load() {
		t.Error("followed a redirect")
	}
	for _, zone := range []string{"australia-southeast1-b", "projects/12/zones/", "projects/12/zones/x"} {
		if got, _ := regionFrom(t, "gcp", text(zone)); got != "" {
			t.Errorf("zone %q: %q", zone, got)
		}
	}
}

// TestRegionSilentProvider: the wait covers the token and the region together.
func TestRegionSilentProvider(t *testing.T) {
	got, took := regionFrom(t, "aws", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			time.Sleep(regionWait / 2)
			_, _ = w.Write([]byte("tok-1"))
			return
		}
		<-r.Context().Done()
	})
	if got != "" || took > regionWait+time.Second {
		t.Fatalf("%q after %s", got, took)
	}
}

// withDMI is a copy of the fixture's sys tree with these firmware texts.
func withDMI(t *testing.T, fixture, vendor, product string) string {
	t.Helper()
	sys := t.TempDir()
	if err := os.CopyFS(sys, os.DirFS(fixture)); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(sys, "class", "dmi", "id")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"sys_vendor": vendor, "product_name": product} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return sys
}

func TestHelloProviderAndRegion(t *testing.T) {
	for _, tc := range []struct {
		name, vendor, product, answer string
		provider, region              string
		asked                         int32
	}{
		{"answered", "Amazon EC2", "t4g.medium", "ap-southeast-2", "aws", "ap-southeast-2", 1},
		{"no answer", "Amazon EC2", "t4g.medium", "", "aws", "", 1},
		{"own hardware", "Dell Inc.", "PowerEdge R640", "ap-southeast-2", "other", "", 0},
		{"no firmware texts", "", "", "ap-southeast-2", "", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proc, sys, passwd := fixtureProc(t, 9)
			sys = withDMI(t, sys, tc.vendor, tc.product)
			var asked atomic.Int32
			r := startTuned(t, proc, sys, passwd, func(_ *fakeserver.Server, o *Options) {
				o.AskRegion = func(_ context.Context, provider string) string {
					if provider != tc.provider {
						t.Errorf("asked %q", provider)
					}
					asked.Add(1)
					return tc.answer
				}
			})
			defer stopRun(t, r.cancel, r.errCh)
			r.until(t, 60*time.Second)
			hello, raw := helloOf(t, r)
			text := func(s *string) string {
				if s == nil {
					return ""
				}
				return *s
			}
			if hello.Specs == nil || text(hello.Specs.Provider) != tc.provider || text(hello.Specs.Region) != tc.region || asked.Load() != tc.asked {
				t.Fatalf("asked %d times, hello %s", asked.Load(), raw)
			}
		})
	}
}

// TestRegionAskedUntilAnswered: a failure is asked again at the next connect,
// an answer is kept.
func TestRegionAskedUntilAnswered(t *testing.T) {
	_, sys, _ := fixtureProc(t, 9)
	sys = withDMI(t, sys, "Google", "Google Compute Engine")
	answers := []string{"", "europe-west1", "wrong"}
	asked := 0
	a := &agent{col: collect.New(collect.Roots{Sys: sys}, nil), opt: Options{AskRegion: func(_ context.Context, provider string) string {
		if provider != protocol.ProviderGCP {
			t.Errorf("asked %q", provider)
		}
		asked++
		return answers[asked-1]
	}}}
	for range 4 {
		a.learnRegion(context.Background())
	}
	if s := a.specs(); asked != 2 || s.Region == nil || *s.Region != "europe-west1" {
		t.Fatalf("asked %d times, region %v", asked, s.Region)
	}
}
