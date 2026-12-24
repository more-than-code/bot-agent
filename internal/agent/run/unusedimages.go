package run

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/more-than-code/bot-agent/internal/agent/agentupgrade"
	"github.com/more-than-code/bot-agent/internal/agent/dockerusage"
	"github.com/more-than-code/bot-agent/internal/agent/images"
	"github.com/more-than-code/bot-agent/internal/agent/programs"
	"github.com/more-than-code/bot-agent/internal/agent/protocol"
	"github.com/more-than-code/bot-agent/internal/agent/unusedimages"
)

// runUnusedImages answers unused_image_list and unused_image_remove
// (agent-protocol v1.38) with the helper verb of the same name. Success is
// state succeeded with outcome ok; anything else is failed with
// {"outcome":"failed","reason":code}, like docker_usage.
func (a *agent) runUnusedImages(ctx context.Context, task protocol.Task) protocol.TaskResult {
	a.setHelperKind(task.Kind)
	defer a.setHelperKind("")
	// The helper's gate, checked here first so a host without the helper
	// gets the same answer. tasks.Decide has checked a remove.
	if task.Kind == unusedimages.List && !a.policy.ImagesEnabled() && !a.policy.EdgeEnabled() {
		return dockerUsageFailed(task, dockerusage.ReasonDisabled)
	}
	tctx, cancel := context.WithTimeout(ctx, dockerUsageTimeout(task.TimeoutSec))
	defer cancel()
	raw, err := a.call(tctx, task.Kind, task.Spec)
	if err != nil {
		if errors.Is(tctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			return dockerUsageFailed(task, dockerusage.ReasonTimeout)
		}
		return dockerUsageFailed(task, dockerusage.ReasonUnavailable)
	}
	if code, refused := unusedImagesRefusal(raw); refused {
		a.logHelper(task.Kind, code)
		return dockerUsageFailed(task, code)
	}
	payload := map[string]any{"outcome": "ok"}
	ok := false
	if task.Kind == unusedimages.List {
		var list unusedimages.ListReply
		list, ok = unusedimages.DecodeList(raw)
		payload["images"], payload["more"] = list.Images, list.More
	} else if ids, valid := unusedimages.ParseRemove(task.Spec); valid {
		var rem unusedimages.RemoveReply
		rem, ok = unusedimages.DecodeRemove(raw, ids)
		payload["results"] = rem.Results
	}
	if !ok {
		a.logHelper(task.Kind, "decode")
		return dockerUsageFailed(task, dockerusage.ReasonUnavailable)
	}
	return protocol.TaskResult{
		V: protocol.Version, Type: "task_result", TaskID: task.TaskID,
		State: "succeeded", Payload: payload,
	}
}

// unusedImagesRefusal reads the helper's {"error": code}. A code the
// contract does not name is docker_unavailable. A reply without "error" is
// not a refusal.
func unusedImagesRefusal(raw []byte) (string, bool) {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil || m["error"] == nil {
		return "", false
	}
	var r images.ErrorBody
	if images.Decode(raw, &r) == nil {
		switch r.Error {
		case dockerusage.ReasonDisabled, dockerusage.ReasonTimeout, programs.ReasonPolicy, agentupgrade.ReasonBusy:
			return r.Error, true
		}
	}
	return dockerusage.ReasonUnavailable, true
}
