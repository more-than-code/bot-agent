package run

import (
	"context"
	"time"

	"github.com/more-than-code/bot-agent/internal/agent/images"
	"github.com/more-than-code/bot-agent/internal/agent/programs"
	"github.com/more-than-code/bot-agent/internal/agent/tasks"
)

// container_deploy stops the running container and parks it as -prev
// before it creates and starts the new one. When it then fails, nothing
// runs, and the agent brings the previous container back (DD 5908).

const (
	// restoreBudget bounds bringing the previous container back. It does
	// not come out of the task's budget, which may be used up, and it fits
	// in systemd's 90 s stop timeout (waitSwaps).
	restoreBudget = 60 * time.Second
	// stopSettle is how long a previous container that still runs is
	// watched when the helper's answer does not say whether a stop is under
	// way. Docker finishes a stop after its client has gone.
	stopSettle = (images.StopGraceSec + 5) * time.Second
	// restoreTries bounds the attempts to start the previous container.
	restoreTries = 3
)

// swapEnd is what restorePrevious found or did.
type swapEnd int

const (
	// swapUntouched: the failed deploy left the previous container running.
	swapUntouched swapEnd = iota
	// swapRestored: it was stopped and runs again.
	swapRestored
	// swapLost: it does not run, or Docker did not say.
	swapLost
)

// restorePrevious makes the container that ran before a failed
// container_deploy run again. pre is its status from before the deploy.
// unsure means the helper's answer does not rule out a stop still under
// way. It re-reads the state before every step, so repeating is safe.
// last is the newest status read, else pre's.
func (a *agent) restorePrevious(ctx context.Context, req tasks.ImageReq, pre images.StatusResult, unsure bool) (swapEnd, images.ImageStatus) {
	// Detached: the task's deadline may have passed, or the agent may be
	// stopping, and the app is down until this is done.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), restoreBudget)
	defer cancel()
	start := a.now()
	last := pre.Status
	tries := 0
	for {
		resp, code, err := a.imageStatus(ctx, req.Project, req.Entry)
		if err == nil && code == "" {
			last = resp.Status
			step := nextStep(pre, resp)
			switch {
			case step == "" && last.State != "running":
				return swapLost, last
			case step == "" && tries > 0:
				return swapRestored, last
			case step == "" && (!unsure || a.now().Sub(start) >= stopSettle):
				return swapUntouched, last
			case step != "" && tries == restoreTries:
				return swapLost, last
			case step != "":
				tries++
				if a.restoreStep(ctx, req, step) {
					continue
				}
			}
		}
		if a.expired(ctx, start.Add(restoreBudget)) || a.sleep(ctx, imagePoll) != nil {
			return swapLost, last
		}
	}
}

// restoreStep runs one helper verb and reports whether it succeeded.
func (a *agent) restoreStep(ctx context.Context, req tasks.ImageReq, verb string) bool {
	body := images.Encode(images.EntryRequest{Project: req.Project, Entry: req.Entry})
	code, err := a.callImage(ctx, verb, body, nil)
	return err == nil && code == ""
}

// nextStep is the helper verb that brings the previous container back:
// container_rollback when it is parked on -prev, container_start when it
// still has the entry's name but is stopped. "" means there is nothing to
// do: it runs, or it is gone.
//
// StartedAt is the current container's identity. An older -prev from a
// forced redeploy has the same hashes, and must not replace the container
// when the helper refused before it touched anything.
func nextStep(pre, now images.StatusResult) string {
	st := now.Status
	untouched := st.State != "missing" && sameText(st.StartedAt, pre.Status.StartedAt)
	if !untouched && now.Prev != nil && sameText(now.Prev.Digest, pre.Status.Digest) &&
		now.Prev.SpecHash == pre.SpecHash && now.Prev.FilesHash == pre.FilesHash {
		return images.VerbRollback
	}
	switch st.State {
	case "running", "missing":
		return ""
	default:
		return images.VerbStart
	}
}

func sameText(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// stopMaybePending reports a container_deploy answer that leaves open
// whether Docker is still stopping the previous container.
func stopMaybePending(code string, err error) bool {
	return err != nil || code == programs.ReasonDocker
}

// waitSwaps blocks until no deploy is between stopping one container and
// having one run again. Run calls it before it returns, so an agent that is
// told to stop does not leave the app down.
func (a *agent) waitSwaps() {
	a.swaps.Lock()
	defer a.swaps.Unlock()
}
