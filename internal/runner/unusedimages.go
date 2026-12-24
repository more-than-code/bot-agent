package runner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/more-than-code/bot-agent/internal/agent/dockerusage"
	"github.com/more-than-code/bot-agent/internal/agent/images"
	"github.com/more-than-code/bot-agent/internal/agent/policy"
	"github.com/more-than-code/bot-agent/internal/agent/programs"
	"github.com/more-than-code/bot-agent/internal/agent/protocol"
	"github.com/more-than-code/bot-agent/internal/agent/unusedimages"
)

// Deadlines of agent-protocol v1.38; variables so tests can shorten them.
// A remove starts no further image after imageRemoveBudget, and cuts off one
// that is still going at imageRemoveLimit; both answer failed. The agent's
// own limit is 60 s, so the results still reach it.
var (
	imageListLimit    = 30 * time.Second
	imageRemoveBudget = 40 * time.Second
	imageRemoveLimit  = 55 * time.Second
)

// errRefused is an Engine 409: Docker will not delete the image unforced.
var errRefused = errors.New("refused")

// handleUnusedImages serves unused_image_list and unused_image_remove
// (agent-protocol v1.38).
func handleUnusedImages(ctx context.Context, verb string, in []byte, sys Sys) []byte {
	if ctx.Err() != nil {
		return imgErr(sys, programs.ReasonDocker)
	}
	if len(in) > programs.MaxFrame {
		return imgErr(sys, programs.ReasonBadSpec)
	}
	pol := policy.Load(policy.Files{
		Policy: sys.Policy, Passwd: sys.Passwd, Group: sys.Group, UID: sys.UID, SkipEnvFiles: true,
	})
	if verb == unusedimages.List {
		if !unusedimages.ParseList(in) {
			return imgErr(sys, programs.ReasonBadSpec)
		}
		if !pol.ImagesEnabled() && !pol.EdgeEnabled() {
			return imgErr(sys, dockerusage.ReasonDisabled)
		}
		return doUnusedImageList(ctx, sys)
	}
	ids, ok := unusedimages.ParseRemove(in)
	if !ok {
		return imgErr(sys, programs.ReasonBadSpec)
	}
	if !pol.ImageCleanupEnabled() {
		return imgErr(sys, programs.ReasonPolicy)
	}
	return doUnusedImageRemove(ctx, ids, sys)
}

func doUnusedImageList(ctx context.Context, sys Sys) []byte {
	lctx, cancel := context.WithTimeout(ctx, imageListLimit)
	defer cancel()
	eng := newEngine(dockerSock(sys), sys.Logf)
	all, err := eng.Images(lctx)
	if err == nil {
		var used map[string]bool
		if used, err = eng.UsedImages(lctx); err == nil {
			return images.Encode(unusedList(lctx, eng, all, used))
		}
	}
	if errors.Is(lctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		return imgErr(sys, dockerusage.ReasonTimeout)
	}
	return imgErr(sys, programs.ReasonDocker)
}

func unusedList(ctx context.Context, eng *engineClient, all []engineImage, used map[string]bool) unusedimages.ListReply {
	left := make([]engineImage, 0, len(all))
	for _, im := range all {
		if unusedimages.ValidID(im.ID) && !used[im.ID] {
			left = append(left, im)
		}
	}
	sort.Slice(left, func(i, j int) bool {
		if left[i].Size != left[j].Size {
			return left[i].Size > left[j].Size
		}
		return left[i].ID < left[j].ID
	})
	out := unusedimages.ListReply{Images: []unusedimages.Image{}, More: len(left) > unusedimages.MaxList}
	for _, im := range left[:min(len(left), unusedimages.MaxList)] {
		row := unusedimages.Image{ID: im.ID, Refs: im.refs(), Size: dfListed(im.Size), Pullable: fromRegistry(ctx, eng, im)}
		if im.Created > 0 {
			row.Created = protocol.Str(protocol.FormatTime(time.Unix(im.Created, 0)))
		}
		out.Images = append(out.Images, row)
	}
	return out
}

// fromRegistry reports whether Docker shows that the image came from a
// registry (measured with Docker 29, docs/spec-host-check-agent.md 2a). With
// the older image store only a pulled or pushed image has a registry digest.
// With the containerd store every image has one, equal to its id, so there
// only the daemon's own pull record counts. Any doubt is false: the person
// is then warned that deleting the image may be final.
func fromRegistry(ctx context.Context, eng *engineClient, im engineImage) bool {
	found := false
	for _, d := range im.RepoDigests {
		_, digest, ok := strings.Cut(d, "@")
		if !ok || !images.ValidDigest(digest) {
			continue
		}
		if digest == im.ID {
			return eng.ImagePulled(ctx, im.ID)
		}
		found = true
	}
	return found
}

func doUnusedImageRemove(ctx context.Context, ids []string, sys Sys) []byte {
	if err := ensureRuntime(sys.Root); err != nil {
		return imgErr(sys, programs.ReasonDocker)
	}
	rctx, cancel := context.WithTimeout(ctx, imageRemoveLimit)
	defer cancel()
	eng := newEngine(dockerSock(sys), sys.Logf)
	if _, err := eng.APIVersion(rctx); err != nil {
		return imgErr(sys, programs.ReasonDocker)
	}
	start, removed := time.Now(), 0
	out := unusedimages.RemoveReply{Results: make([]unusedimages.Result, 0, len(ids))}
	for _, id := range ids {
		res := unusedimages.Failed
		if rctx.Err() == nil && time.Since(start) < imageRemoveBudget {
			res = removeUnusedImage(rctx, eng, sys, id)
		}
		if res == unusedimages.Removed {
			removed++
		}
		out.Results = append(out.Results, unusedimages.Result{ID: id, Result: res})
	}
	if sys.Logf != nil {
		sys.Logf("bot-agent-runner: %s: asked %d, removed %d", unusedimages.Remove, len(ids), removed)
	}
	return images.Encode(out)
}

// removeUnusedImage deletes one image no container was created from. It holds
// the lock a deploy holds while it creates its container, so the two cannot
// cross. Docker's own check, without force, is the last word.
func removeUnusedImage(ctx context.Context, eng *engineClient, sys Sys, id string) string {
	unlock, err := lockCount(sys.Root)
	if err != nil {
		return unusedimages.Failed
	}
	defer unlock()
	used, err := eng.UsedImages(ctx)
	if err != nil {
		return unusedimages.Failed
	}
	if used[id] {
		return unusedimages.InUse
	}
	switch err := eng.ImageDelete(ctx, id); {
	case err == nil:
		return unusedimages.Removed
	case errors.Is(err, errNotFound):
		return unusedimages.Missing
	case errors.Is(err, errRefused):
		if used, err := eng.UsedImages(ctx); err == nil && used[id] {
			return unusedimages.InUse
		}
		return unusedimages.Refused
	default:
		return unusedimages.Failed
	}
}

// engineImage is the part of one GET /images/json row the list reads. Labels
// and every other field are never decoded.
type engineImage struct {
	ID          string   `json:"Id"`
	RepoTags    []string `json:"RepoTags"`
	RepoDigests []string `json:"RepoDigests"`
	Size        int64    `json:"Size"`
	Created     int64    `json:"Created"`
}

// refs is the image's names, at most MaxRefs. An image without a tag that
// Docker knows by digest is named by the repository alone.
func (im engineImage) refs() []string {
	out := []string{}
	add := func(s string) {
		if len(out) < unusedimages.MaxRefs && unusedimages.ValidRef(s) && !strings.HasPrefix(s, "<none>") {
			out = append(out, s)
		}
	}
	for _, t := range im.RepoTags {
		add(t)
	}
	if len(out) == 0 {
		for _, d := range im.RepoDigests {
			repo, _, _ := strings.Cut(d, "@")
			add(repo)
		}
	}
	return out
}

// Images is GET /images/json: every image but Docker's intermediate layers.
func (e *engineClient) Images(ctx context.Context) ([]engineImage, error) {
	code, body, err := e.do(ctx, http.MethodGet, "/images/json", nil, nil, nil, maxDFJSON)
	if err != nil || code != http.StatusOK {
		return nil, errEngine
	}
	var out []engineImage
	if json.Unmarshal(body, &out) != nil {
		return nil, errEngine
	}
	return out, nil
}

// UsedImages is the ids of the images containers were created from, running
// or stopped. A row without an image id fails the call: it could hide a use.
func (e *engineClient) UsedImages(ctx context.Context) (map[string]bool, error) {
	q := url.Values{}
	q.Set("all", "1")
	code, body, err := e.do(ctx, http.MethodGet, "/containers/json", q, nil, nil, maxEngineJSON)
	if err != nil || code != http.StatusOK {
		return nil, errEngine
	}
	var rows []struct {
		ImageID string `json:"ImageID"`
	}
	if json.Unmarshal(body, &rows) != nil {
		return nil, errEngine
	}
	out := map[string]bool{}
	for _, r := range rows {
		if !unusedimages.ValidID(r.ImageID) {
			return nil, errEngine
		}
		out[r.ImageID] = true
	}
	return out, nil
}

// ImagePulled reports whether the daemon recorded a pull of the image
// (Identity.Pull). Only daemons newer than apiMax have it, so this one read
// speaks the daemon's own version.
func (e *engineClient) ImagePulled(ctx context.Context, id string) bool {
	if !unusedimages.ValidID(id) || e.negotiate(ctx) != nil || !apiMax.less(e.daemon) {
		return false
	}
	spoken := e.ver
	e.ver = e.daemon
	defer func() { e.ver = spoken }()
	code, body, err := e.do(ctx, http.MethodGet, "/images/"+id+"/json", nil, nil, nil, maxEngineJSON)
	if err != nil || code != http.StatusOK {
		return false
	}
	var raw struct {
		Identity struct {
			Pull []struct {
				Repository string `json:"Repository"`
			} `json:"Pull"`
		} `json:"Identity"`
	}
	return json.Unmarshal(body, &raw) == nil && len(raw.Identity.Pull) > 0 && raw.Identity.Pull[0].Repository != ""
}

// ImageDelete is DELETE /images/<id> without force. The id is the only
// request text in it.
func (e *engineClient) ImageDelete(ctx context.Context, id string) error {
	if !unusedimages.ValidID(id) {
		return errEngine
	}
	q := url.Values{}
	q.Set("force", "false")
	code, _, err := e.do(ctx, http.MethodDelete, "/images/"+id, q, nil, nil, maxEngineJSON)
	switch {
	case err != nil:
		return errEngine
	case code == http.StatusOK:
		return nil
	case code == http.StatusNotFound:
		return errNotFound
	case code == http.StatusConflict:
		return errRefused
	default:
		return errEngine
	}
}
