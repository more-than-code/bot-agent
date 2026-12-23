package run

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/more-than-code/bot-agent/internal/agent/images"
	"github.com/more-than-code/bot-agent/internal/agent/protocol"
)

// DD 5908: container_deploy stops the running container and parks it as
// -prev before it creates the new one. When it then fails, the previous
// container must run again.

const oldDigest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// ctr is one container of swapHost.
type ctr struct {
	name    string
	state   string
	digest  string
	hash    string
	started string
}

// swapHost is a host with the entry's two container names. deploy is what
// container_deploy does to it; the other verbs act on it as the helper does.
type swapHost struct {
	cur, prev   *ctr
	deploy      func(h *swapHost) ([]byte, error)
	starts      int
	rollbacks   int
	rollbackErr []error // one per container_rollback; nil or none succeeds
	rollCode    string  // container_rollback refuses with it
	listFails   int     // container_list fails this many times after deploy
	lists       int     // container_list calls after deploy
	onList      func(h *swapHost, n int)
	deployed    bool
}

func runningOld() *ctr {
	return &ctr{name: "old", state: "running", digest: oldDigest, hash: strings.Repeat("ab", 32), started: "2026-10-16T10:00:00Z"}
}

// park is the first half of container_deploy: -prev removed, the current
// container stopped and renamed to it.
func (h *swapHost) park() {
	h.cur.state = "exited"
	h.prev, h.cur = h.cur, nil
}

func (h *swapHost) call(verb string, body []byte) ([]byte, error) {
	switch verb {
	case images.VerbPull:
		return images.Encode(images.PullResponse{Digest: imgDigest, ImageID: "sha256:image"}), nil
	case images.VerbDeploy:
		h.deployed = true
		return h.deploy(h)
	case images.VerbStatus:
		out := images.StatusResult{Status: missingStatus()}
		if h.cur != nil {
			d, s := h.cur.digest, h.cur.started
			out.Status = images.ImageStatus{Container: protocol.Str("acme-web"), State: h.cur.state, Digest: &d, Ports: []int{}}
			if s != "" {
				out.Status.StartedAt = &s
			}
			out.SpecHash = h.cur.hash
		}
		if h.prev != nil {
			d := h.prev.digest
			out.Prev = &images.PrevView{Digest: &d, SpecHash: h.prev.hash}
		}
		return images.Encode(out), nil
	case images.VerbList:
		if h.deployed {
			h.lists++
			if h.onList != nil {
				h.onList(h, h.lists)
			}
			if h.listFails > 0 {
				h.listFails--
				return refuse("error", "docker_unavailable"), nil
			}
		}
		items := []images.ContainerInfo{}
		for name, c := range map[string]*ctr{"/acme-web": h.cur, "/acme-web-prev": h.prev} {
			if c != nil {
				d := c.digest
				items = append(items, images.ContainerInfo{ID: "id-" + c.name, Name: name, State: c.state, Digest: &d})
			}
		}
		return images.Encode(images.ListResponse{Items: items}), nil
	case images.VerbRollback:
		if err := readRollback(body); err != nil {
			return nil, err
		}
		h.rollbacks++
		if len(h.rollbackErr) > 0 {
			err := h.rollbackErr[0]
			h.rollbackErr = h.rollbackErr[1:]
			if err != nil {
				return nil, err
			}
		}
		if h.rollCode != "" {
			return refuse("error", h.rollCode), nil
		}
		if h.prev == nil {
			return refuse("error", "conflict"), nil
		}
		h.cur, h.prev = h.prev, nil
		h.cur.state, h.cur.started = "running", "2026-10-16T12:00:09Z"
		return images.Encode(images.IDResponse{ContainerID: h.cur.name}), nil
	case images.VerbStart:
		h.starts++
		if h.cur == nil {
			return images.Encode(images.ActionResult{Status: missingStatus()}), nil
		}
		h.cur.state, h.cur.started = "running", "2026-10-16T12:00:09Z"
		return images.Encode(images.ActionResult{Status: runningStatus(0)}), nil
	case images.VerbStop:
		if h.cur != nil {
			h.cur.state = "exited"
		}
		return images.Encode(images.ActionResult{Status: missingStatus()}), nil
	case images.VerbLogs:
		lines := []string{}
		if h.cur != nil {
			lines = []string{"log of " + h.cur.name}
		}
		return images.Encode(images.LogsResponse{Container: "acme-web", Lines: lines}), nil
	default:
		return nil, errors.New(verb)
	}
}

func (h *swapHost) oldRuns() bool {
	return h.cur != nil && h.cur.name == "old" && h.cur.state == "running"
}

func swapRun(t *testing.T, deploy func(h *swapHost) ([]byte, error)) (*agent, *swapHost, *testClock) {
	t.Helper()
	a, fake, clock, _ := imageRun(t)
	host := &swapHost{
		cur:    runningOld(),
		prev:   &ctr{name: "older", state: "exited", digest: imgDigest, hash: strings.Repeat("cd", 32)},
		deploy: deploy,
	}
	fake.fn = host.call
	return a, host, clock
}

// refuseAfterPark is a container_deploy that parked the old container and
// was then refused.
func refuseAfterPark(code string) func(h *swapHost) ([]byte, error) {
	return func(h *swapHost) ([]byte, error) {
		h.park()
		return refuse("error", code), nil
	}
}

func policySpec(onFail string) []byte {
	return []byte(strings.Replace(string(serviceSpec(true, 5, 3031)), `"kind":"service"`,
		`"kind":"service","health_policy":{"on_deploy_failure":"`+onFail+`"}`, 1))
}

func whyOf(m map[string]any) string {
	s, _ := m["reason"].(string)
	return s
}

func stateOf(m map[string]any) string {
	st, _ := m["status"].(map[string]any)
	s, _ := st["state"].(string)
	return s
}

func TestFailedCreateOrStartRestoresPrevious(t *testing.T) {
	cases := map[string]struct {
		deploy func(h *swapHost) ([]byte, error)
		reason string
	}{
		"start refused": {refuseAfterPark("container_start_failed"), "could not start the container"},
		// Create, a volume or the file store refused after the old one was parked.
		"name or volume conflict": {refuseAfterPark("conflict"), "another container is in the way"},
		"docker error":            {refuseAfterPark("docker_unavailable"), "Docker is not reachable"},
		// The helper could not remove the container that failed to start.
		"new container left behind": {func(h *swapHost) ([]byte, error) {
			h.park()
			h.cur = &ctr{name: "new", state: "created", digest: imgDigest, hash: imgHash}
			return refuse("error", "container_start_failed"), nil
		}, "could not start the container"},
		// The helper went away after the park.
		"helper gone": {func(h *swapHost) ([]byte, error) {
			h.park()
			return nil, errHelper
		}, whyHelper},
		// Stopped, but the rename to -prev did not happen.
		"stopped and not parked": {func(h *swapHost) ([]byte, error) {
			h.prev = nil
			h.cur.state = "exited"
			return refuse("error", "docker_unavailable"), nil
		}, "Docker is not reachable"},
	}
	for name, tc := range cases {
		for _, kind := range []string{"image_deploy", "image_rollback"} {
			t.Run(name+"/"+kind, func(t *testing.T) {
				a, host, _ := swapRun(t, tc.deploy)
				spec := serviceSpec(true, 5, 3031)
				if kind == "image_rollback" {
					// Not the kept digest, so it pulls and deploys.
					host.prev.digest = oldDigest
					spec = serviceRollbackSpec()
				}
				m := assertDeploy(t, mustImage(t, a, kind, spec, 120), "rolled_back", "failed")
				if !host.oldRuns() {
					t.Fatalf("current %+v prev %+v", host.cur, host.prev)
				}
				if !strings.Contains(whyOf(m), tc.reason) || stateOf(m) != "running" || dig(m) != imgDigest {
					t.Fatalf("%v", m)
				}
				if raw := string(marshalPayload(t, m)); strings.Contains(raw, "log of old") && name != "stopped and not parked" {
					t.Fatalf("the old container's log: %s", raw)
				}
			})
		}
	}
}

// A refusal before anything was stopped keeps its outcome, and the kept
// older version is never swapped in.
func TestRefusalBeforeStopIsNotARollback(t *testing.T) {
	for code, outcome := range map[string]string{
		"conflict": "conflict", "policy_denied": "forbidden_spec",
		"bad_spec": "forbidden_spec", "docker_unavailable": "failed",
	} {
		for _, same := range []bool{false, true} {
			a, host, _ := swapRun(t, func(*swapHost) ([]byte, error) { return refuse("error", code), nil })
			if same {
				// A forced redeploy left -prev with the current version's hashes.
				host.prev.digest, host.prev.hash = host.cur.digest, host.cur.hash
			}
			assertDeploy(t, mustImage(t, a, "image_deploy", serviceSpec(true, 5, 3031), 120), outcome, "failed")
			if !host.oldRuns() || host.rollbacks != 0 || host.starts != 0 || host.prev == nil || host.prev.name != "older" {
				t.Fatalf("%s: current %+v prev %+v rollbacks %d starts %d", code, host.cur, host.prev, host.rollbacks, host.starts)
			}
		}
	}
}

// Docker may restart a container by itself while a deploy is refused, and
// -prev may carry the same digest and hashes (a forced or env-only
// redeploy). The older twin must not replace it.
func TestRestartedContainerIsNotReplacedByItsTwin(t *testing.T) {
	for _, code := range []string{"docker_unavailable", "conflict", "policy_denied"} {
		a, host, _ := swapRun(t, func(h *swapHost) ([]byte, error) {
			h.cur.started = "2026-10-16T12:00:05Z"
			return refuse("error", code), nil
		})
		host.prev.digest, host.prev.hash = host.cur.digest, host.cur.hash
		res := mustImage(t, a, "image_deploy", serviceSpec(true, 5, 3031), 120)
		assertDeploy(t, res, map[string]string{"docker_unavailable": "failed", "conflict": "conflict", "policy_denied": "forbidden_spec"}[code], "failed")
		if !host.oldRuns() || host.rollbacks != 0 || host.starts != 0 {
			t.Fatalf("%s: current %+v rollbacks %d starts %d", code, host.cur, host.rollbacks, host.starts)
		}
	}
}

// A container that stopped by itself while the helper refused the deploy up
// front is left as it is.
func TestRefusedUpFrontStartsNothing(t *testing.T) {
	a, host, _ := swapRun(t, func(h *swapHost) ([]byte, error) {
		h.cur.state = "exited"
		return refuse("error", "policy_denied"), nil
	})
	m := assertDeploy(t, mustImage(t, a, "image_deploy", serviceSpec(true, 5, 3031), 120), "forbidden_spec", "failed")
	if host.starts != 0 || host.rollbacks != 0 || stateOf(m) != "exited" {
		t.Fatalf("starts %d rollbacks %d %v", host.starts, host.rollbacks, m)
	}
}

// Without the running container's id nothing could bring it back, so the
// deploy is not begun.
func TestNoSwapWithoutTheRunningID(t *testing.T) {
	a, host, _ := swapRun(t, refuseAfterPark("conflict"))
	fake := a.opt.Helper.(*fakeHelper)
	fake.fn = func(verb string, body []byte) ([]byte, error) {
		if verb == images.VerbList {
			return refuse("error", "docker_unavailable"), nil
		}
		return host.call(verb, body)
	}
	assertDeploy(t, mustImage(t, a, "image_deploy", serviceSpec(true, 5, 3031), 120), "failed", "failed")
	if host.deployed || !host.oldRuns() {
		t.Fatalf("deployed %v current %+v", host.deployed, host.cur)
	}
}

// Docker finishes a stop after its client has gone, so an old container
// that still runs right after a lost helper call is watched for the grace.
func TestRestoreWaitsForALateStop(t *testing.T) {
	a, host, clock := swapRun(t, func(*swapHost) ([]byte, error) { return nil, errHelper })
	host.onList = func(h *swapHost, n int) {
		if n == 5 {
			h.cur.state = "exited"
		}
	}
	assertDeploy(t, mustImage(t, a, "image_deploy", serviceSpec(true, 5, 3031), 120), "rolled_back", "failed")
	if !host.oldRuns() || host.starts != 1 || clock.sleeps() == 0 {
		t.Fatalf("current %+v starts %d", host.cur, host.starts)
	}
}

func TestRestoreRetriesAndReports(t *testing.T) {
	t.Run("docker comes back", func(t *testing.T) {
		a, host, _ := swapRun(t, refuseAfterPark("docker_unavailable"))
		host.listFails = 4
		host.rollbackErr = []error{errHelper}
		assertDeploy(t, mustImage(t, a, "image_deploy", serviceSpec(true, 5, 3031), 120), "rolled_back", "failed")
		if !host.oldRuns() || host.rollbacks != 2 {
			t.Fatalf("current %+v rollbacks %d", host.cur, host.rollbacks)
		}
	})
	t.Run("old container does not start either", func(t *testing.T) {
		a, host, _ := swapRun(t, refuseAfterPark("container_start_failed"))
		host.rollCode = "container_start_failed"
		m := assertDeploy(t, mustImage(t, a, "image_deploy", serviceSpec(true, 5, 3031), 120), "rollback_failed", "failed")
		if host.rollbacks != restoreTries || stateOf(m) != "missing" || !strings.Contains(whyOf(m), "could not start") {
			t.Fatalf("rollbacks %d %v", host.rollbacks, m)
		}
	})
	t.Run("docker stays away", func(t *testing.T) {
		a, host, clock := swapRun(t, refuseAfterPark("docker_unavailable"))
		host.listFails = 1000
		start := clock.now()
		assertDeploy(t, mustImage(t, a, "image_deploy", serviceSpec(true, 5, 3031), 120), "rollback_failed", "failed")
		if took := clock.now().Sub(start); took > restoreBudget+imagePoll {
			t.Fatalf("took %s", took)
		}
	})
}

// The owner's stop and keep settings, and an old container that was not
// running, are not brought back. The result has the state after the deploy.
func TestNoRestoreWhenNotWanted(t *testing.T) {
	for _, onFail := range []string{"stop", "keep"} {
		a, host, _ := swapRun(t, refuseAfterPark("container_start_failed"))
		m := assertDeploy(t, mustImage(t, a, "image_deploy", policySpec(onFail), 120), "failed", "failed")
		if host.rollbacks != 0 || host.starts != 0 || stateOf(m) != "missing" {
			t.Fatalf("%s: rollbacks %d %v", onFail, host.rollbacks, m)
		}
	}
	a, host, _ := swapRun(t, refuseAfterPark("container_start_failed"))
	host.cur.state = "exited"
	assertDeploy(t, mustImage(t, a, "image_deploy", serviceSpec(true, 5, 3031), 120), "failed", "failed")
	if host.rollbacks != 0 || host.starts != 0 {
		t.Fatalf("rollbacks %d starts %d", host.rollbacks, host.starts)
	}
}

// parkHelper blocks container_deploy, after its park, until the caller gives
// up, as the socket helper's client side does.
type parkHelper struct {
	*fakeHelper
	parked chan struct{}
}

func (c *parkHelper) Call(ctx context.Context, verb string, body []byte) ([]byte, error) {
	out, err := c.fakeHelper.Call(ctx, verb, body)
	if verb == images.VerbDeploy && err == nil {
		close(c.parked)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return out, err
}

func TestRestoreOutlivesTheTask(t *testing.T) {
	setup := func(t *testing.T) (*agent, *swapHost, *parkHelper) {
		a, host, _ := swapRun(t, refuseAfterPark("docker_unavailable"))
		h := &parkHelper{fakeHelper: a.opt.Helper.(*fakeHelper), parked: make(chan struct{})}
		a.opt.Helper = h
		return a, host, h
	}
	t.Run("task timeout", func(t *testing.T) {
		a, host, _ := setup(t)
		assertDeploy(t, mustImage(t, a, "image_deploy", serviceSpec(true, 5, 3031), 1), "rolled_back", "failed")
		if !host.oldRuns() {
			t.Fatalf("current %+v", host.cur)
		}
	})
	// The agent is told to stop in the middle of the swap: Run waits on
	// waitSwaps, and the old container runs before it returns.
	t.Run("agent stops", func(t *testing.T) {
		a, host, h := setup(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			a.execute(ctx, imageTask("image_deploy", serviceSpec(true, 5, 3031), 120))
		}()
		<-h.parked
		cancel()
		a.waitSwaps()
		if !host.oldRuns() {
			t.Fatalf("current %+v", host.cur)
		}
		<-done
	})
}
