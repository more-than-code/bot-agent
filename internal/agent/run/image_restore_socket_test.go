package run

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/more-than-code/bot-agent/internal/agent/images"
)

// swapServer answers the helper protocol on a unix socket for several
// entries. As in the real helper, a closed connection cancels the verb,
// deploys queue on one lock, and a deploy whose caller has gone by the time
// it gets the lock touches nothing.
type swapServer struct {
	path     string
	slow     time.Duration // the deploy's time after the park
	mu       sync.Mutex    // hosts
	hosts    map[string]*swapHost
	count    sync.Mutex // image-count.lock
	arrived  chan string
	parked   chan string
	finished []string // deploys that were not cut off
}

func newSwapServer(t *testing.T, slow time.Duration, entries ...string) *swapServer {
	t.Helper()
	s := &swapServer{
		path: filepath.Join(t.TempDir(), "s"), slow: slow, hosts: map[string]*swapHost{},
		arrived: make(chan string, 8), parked: make(chan string, 8),
	}
	for _, e := range entries {
		s.hosts[e] = &swapHost{cur: runningOld()}
	}
	ln, err := net.Listen("unix", s.path)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	t.Cleanup(func() { ln.Close(); wg.Wait() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer c.Close()
				s.serve(c)
			}()
		}
	}()
	return s
}

func (s *swapServer) serve(c net.Conn) {
	r := bufio.NewReader(c)
	line, err := r.ReadBytes('\n')
	if err != nil {
		return
	}
	var f struct {
		Verb    string          `json:"verb"`
		Request json.RawMessage `json:"request"`
	}
	if json.Unmarshal(line, &f) != nil {
		return
	}
	var who struct {
		Entry string `json:"entry"`
	}
	_ = json.Unmarshal(f.Request, &who)
	if f.Verb != images.VerbDeploy {
		_, _ = c.Write(s.other(f.Verb, who.Entry, f.Request))
		return
	}
	gone := make(chan struct{})
	go func() {
		_, _ = r.ReadByte()
		close(gone)
	}()
	s.arrived <- who.Entry
	s.count.Lock()
	defer s.count.Unlock()
	select {
	case <-gone:
		return
	case <-time.After(200 * time.Millisecond): // both callers leave at once
	}
	s.mu.Lock()
	s.hosts[who.Entry].park()
	s.mu.Unlock()
	s.parked <- who.Entry
	select {
	case <-gone:
		return
	case <-time.After(s.slow):
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.finished = append(s.finished, who.Entry)
	s.hosts[who.Entry].cur = &ctr{name: "new", state: "running", digest: imgDigest, hash: imgHash}
	_, _ = c.Write(images.Encode(images.IDResponse{ContainerID: "new"}))
}

func (s *swapServer) other(verb, entry string, body []byte) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if verb == images.VerbList {
		items := []images.ContainerInfo{}
		for e, h := range s.hosts {
			for name, c := range map[string]*ctr{"/acme-" + e: h.cur, "/acme-" + e + "-prev": h.prev} {
				if c != nil {
					items = append(items, images.ContainerInfo{ID: e + "-" + c.name, Name: name, State: c.state})
				}
			}
		}
		return images.Encode(images.ListResponse{Items: items})
	}
	h := s.hosts[entry]
	if h == nil { // image_pull names no entry
		h = &swapHost{}
	}
	out, err := h.call(verb, []byte(strings.Replace(string(body), `"`+entry+`"`, `"web"`, 1)))
	if err != nil {
		return refuse("error", "docker_unavailable")
	}
	return out
}

func socketSpec(entry string) []byte {
	return []byte(strings.Replace(string(serviceSpec(true, 5, 3031)), `"entry":"web"`, `"entry":"`+entry+`"`, 1))
}

// Stopping the agent must end a container_deploy that is under way, bring
// the old container back, and leave a deploy that waits behind it undone.
func TestAgentStopEndsDeploysOnTheSocket(t *testing.T) {
	s := newSwapServer(t, 20*time.Second, "web", "api")
	a, _, _, _ := imageRun(t)
	a.opt.Helper = socketHelper{path: s.path, dialTimeout: time.Second}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup
	deploy := func(entry string) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.execute(ctx, imageTask("image_deploy", socketSpec(entry), 120))
		}()
	}
	deploy("web")
	<-s.parked
	deploy("api")
	<-s.arrived // web
	<-s.arrived // api, now waiting for the lock
	begin := time.Now()
	cancel()
	a.waitSwaps()
	if took := time.Since(begin); took > 10*time.Second {
		t.Fatalf("stopping took %s", took)
	}
	s.mu.Lock()
	web, api := s.hosts["web"], s.hosts["api"]
	if !web.oldRuns() || web.rollbacks != 1 || !api.oldRuns() || api.rollbacks+api.starts != 0 || len(s.finished) != 0 {
		t.Errorf("web %+v (rollbacks %d) api %+v finished %v", web.cur, web.rollbacks, api.cur, s.finished)
	}
	s.mu.Unlock()
	wg.Wait()
	if len(s.parked) != 0 {
		t.Fatal("the waiting deploy was begun after the stop")
	}
}
