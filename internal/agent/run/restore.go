package run

import (
	"context"
	"strings"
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
	// not come out of the task's budget, which may be used up,.
	restoreBudget = 60 * time.Second
	// swapWaitMax bounds how long a stopping agent waits for a swap. It is
	// under systemd's default 90 s stop timeout.
	swapWaitMax = 75 * time.Second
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

// runningID is the id of the entry's container when it runs now, from
// container_list. ok is false when Docker did not answer.
func (a *agent) runningID(ctx context.Context, name string) (id string, ok bool) {
	items, err := a.listAll(ctx)
	if err != nil {
		return "", false
	}
	if it, found := findListed(items, name); found && it.State == "running" {
		return it.ID, true
	}
	return "", true
}

// restorePrevious makes container id, which ran under name before a failed
// container_deploy, run again. The id is what tells it from the new one and
// from an older -prev: hashes and start times do not, since a forced
// redeploy keeps the hashes and Docker may restart a container by itself.
// It re-reads the state before every step, so repeating is safe.
func (a *agent) restorePrevious(ctx context.Context, req tasks.ImageReq, name, id, code string, callErr error) swapEnd {
	// Detached: the task's deadline may have passed, or the agent may be
	// stopping, and the app is down until this is done.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), restoreBudget)
	defer cancel()
	unsure := stopMaybePending(code, callErr)
	start := a.now()
	tries := 0
	for {
		if items, err := a.listAll(ctx); err == nil {
			it, found := findID(items, id)
			step := ""
			switch {
			case !found:
				return swapLost
			case strings.TrimPrefix(it.Name, "/") != name:
				step = images.VerbRollback // parked on -prev
			case it.State != "running" && refusedBeforeStop(code):
				// It stopped by itself; the deploy did not touch it.
				return swapUntouched
			case it.State != "running":
				step = images.VerbStart // stopped, not parked
			case tries > 0:
				return swapRestored
			case !unsure || a.now().Sub(start) >= stopSettle:
				return swapUntouched
			}
			if step != "" {
				if tries == restoreTries {
					return swapLost
				}
				tries++
				if a.restoreStep(ctx, req, step) {
					continue
				}
			}
		}
		if a.expired(ctx, start.Add(restoreBudget)) || a.sleep(ctx, imagePoll) != nil {
			return swapLost
		}
	}
}

// restoreStep runs one helper verb and reports whether it succeeded.
func (a *agent) restoreStep(ctx context.Context, req tasks.ImageReq, verb string) bool {
	body := images.Encode(images.EntryRequest{Project: req.Project, Entry: req.Entry})
	code, err := a.callImage(ctx, verb, body, nil)
	return err == nil && code == ""
}

func findID(items []images.ContainerInfo, id string) (images.ContainerInfo, bool) {
	for _, it := range items {
		if it.ID == id {
			return it, true
		}
	}
	return images.ContainerInfo{}, false
}

// refusedBeforeStop is a refusal the helper gives only before it stops
// anything.
func refusedBeforeStop(code string) bool {
	switch code {
	case programs.ReasonPolicy, programs.ReasonBadSpec, programs.ReasonNetworksDocker, programs.ReasonPrivateAddress:
		return true
	default:
		return false
	}
}

// stopMaybePending reports a container_deploy answer that leaves open
// whether Docker is still stopping the previous container.
func stopMaybePending(code string, err error) bool {
	return err != nil || code == programs.ReasonDocker
}

// waitSwaps blocks until no deploy is between stopping one container and
// having one run again. Run calls it before it returns, so an agent that is
// told to stop does not leave the app down. A stop ends the container_deploy
// call at once (socketHelper), so restoreBudget covers what is left;
// swapWaitMax bounds the whole wait whatever a helper does.
func (a *agent) waitSwaps() {
	done := make(chan struct{})
	go func() {
		a.swaps.Lock()
		a.swaps.Unlock() //lint:ignore SA2001 it only waits for the readers
		close(done)
	}()
	t := time.NewTimer(swapWaitMax)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
	}
}
