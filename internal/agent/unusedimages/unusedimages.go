// Package unusedimages is the shared wire model of agent-protocol v1.38
// (docs/contracts/agent-protocol-v1.md "v1.38 images no container uses"):
// the two task kinds, which are also the helper verbs, and their requests
// and answers. The agent and the helper both import it. It does not talk to
// Docker.
package unusedimages

import (
	"regexp"

	"github.com/more-than-code/bot-agent/internal/agent/images"
)

const (
	// List is read-only; Remove deletes. Each is a task kind and the helper
	// verb of the same name. The older kind image_remove is something else:
	// it removes an entry's container.
	List   = "unused_image_list"
	Remove = "unused_image_remove"

	// MaxList, MaxRefs and MaxRef bound the list; MaxIDs one remove.
	MaxList = 200
	MaxRefs = 5
	MaxRef  = 200
	MaxIDs  = 50
)

// Results of one image in a remove.
const (
	Removed = "removed"
	InUse   = "in_use"
	Refused = "refused"
	Missing = "missing"
	Failed  = "failed"
)

var idRE = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// ValidID reports a full image id, the only text a remove takes to Docker.
func ValidID(s string) bool { return idRE.MatchString(s) }

// ValidRef reports a name the list may carry: printable ASCII, no space.
func ValidRef(s string) bool {
	if s == "" || len(s) > MaxRef {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] <= ' ' || s[i] > '~' {
			return false
		}
	}
	return true
}

// Image is one image no container was created from. Size and Created are
// null when Docker did not know them. Pullable is true only when Docker
// shows that the image came from a registry.
type Image struct {
	ID       string   `json:"id"`
	Refs     []string `json:"refs"`
	Size     *int64   `json:"size"`
	Created  *string  `json:"created"`
	Pullable bool     `json:"pullable"`
}

// ListReply is the helper's list answer. More is true when images past
// MaxList were left out.
type ListReply struct {
	Images []Image `json:"images"`
	More   bool    `json:"more"`
}

// RemoveRequest is the remove task's spec and the helper's request.
type RemoveRequest struct {
	IDs []string `json:"ids"`
}

// Result is what happened to one image.
type Result struct {
	ID     string `json:"id"`
	Result string `json:"result"`
}

// RemoveReply is the helper's remove answer, in the order asked.
type RemoveReply struct {
	Results []Result `json:"results"`
}

// ParseList reports whether raw is exactly {}.
func ParseList(raw []byte) bool {
	return images.Decode(raw, &struct{}{}) == nil
}

// ParseRemove reads a remove request: 1 to MaxIDs full ids, no duplicate and
// no other key.
func ParseRemove(raw []byte) ([]string, bool) {
	var r RemoveRequest
	if images.Decode(raw, &r) != nil || len(r.IDs) < 1 || len(r.IDs) > MaxIDs {
		return nil, false
	}
	seen := map[string]bool{}
	for _, id := range r.IDs {
		if !ValidID(id) || seen[id] {
			return nil, false
		}
		seen[id] = true
	}
	return r.IDs, true
}

// DecodeList reads the helper's list strictly and checks the limits again.
func DecodeList(raw []byte) (ListReply, bool) {
	var r ListReply
	if images.Decode(raw, &r) != nil || r.Images == nil || len(r.Images) > MaxList {
		return ListReply{}, false
	}
	for _, im := range r.Images {
		if !ValidID(im.ID) || im.Refs == nil || len(im.Refs) > MaxRefs || (im.Size != nil && *im.Size < 0) {
			return ListReply{}, false
		}
		for _, ref := range im.Refs {
			if !ValidRef(ref) {
				return ListReply{}, false
			}
		}
	}
	return r, true
}

// DecodeRemove reads the helper's remove answer strictly: one known result
// for each id asked, in the same order.
func DecodeRemove(raw []byte, ids []string) (RemoveReply, bool) {
	var r RemoveReply
	if images.Decode(raw, &r) != nil || len(r.Results) != len(ids) {
		return RemoveReply{}, false
	}
	for i, x := range r.Results {
		if x.ID != ids[i] {
			return RemoveReply{}, false
		}
		switch x.Result {
		case Removed, InUse, Refused, Missing, Failed:
		default:
			return RemoveReply{}, false
		}
	}
	return r, true
}
