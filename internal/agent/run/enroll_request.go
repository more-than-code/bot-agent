package run

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/coder/websocket"
	"github.com/more-than-code/bot-agent/internal/agent/conn"
	"github.com/more-than-code/bot-agent/internal/agent/protocol"
)

// EnrollStateFile is the v1.30 enrol request state in the state directory.
// It holds the user code, the approval link, the expiry and a status. The
// code lets any signed-in user approve the host into their own org, so the
// file is 0600: only the bot-agent user and root (install.sh) read it.
const EnrollStateFile = "enroll-pending.json"

// errEnrollEnded stops reconnects until the agent is restarted: the
// request was denied, expired, or this server cannot take it.
var errEnrollEnded = errors.New("enrol request ended")

// enrollState is the file's JSON. Status is pending, denied, expired,
// unsupported (the server has approval enrol turned off), rejected (the
// server refused the request: an older server, or a used request) or lost
// (refused after it was pending: approved, but the credential never came).
type enrollState struct {
	Status                  string `json:"status"`
	UserCode                string `json:"user_code,omitempty"`
	VerificationURIComplete string `json:"verification_uri_complete,omitempty"`
	ExpiresAt               string `json:"expires_at,omitempty"`
}

// enrollRequest sends the v1.30 enroll_request and handles the answer.
func (a *agent) enrollRequest(ctx context.Context, c *websocket.Conn) error {
	frame := protocol.EnrollRequest{
		V: protocol.Version, Type: "enroll_request", RequestSecret: a.cfg.EnrollRequest,
		Hostname: a.host, AgentVersion: protocol.AgentVersion,
		OS: runtime.GOOS, Arch: runtime.GOARCH, AlwaysOn: a.cfg.AlwaysOn,
	}
	if err := conn.WriteJSON(ctx, c, frame); err != nil {
		return err
	}
	typ, raw, err := conn.ReadFrame(ctx, c)
	if err != nil {
		return err
	}
	switch typ {
	case "enroll_pending":
		var p protocol.EnrollPending
		if err := json.Unmarshal(raw, &p); err != nil || protocol.CheckEnrollPending(p) != nil {
			return errors.New("enroll_pending frame")
		}
		a.writeEnrollState(enrollState{Status: "pending", UserCode: p.UserCode, VerificationURIComplete: p.VerificationURIComplete, ExpiresAt: p.ExpiresAt})
		if p.UserCode != a.enrollCode {
			a.enrollCode = p.UserCode
			// The code lets anyone signed in approve the host into their own
			// org, and the journal is readable by more than root (DD z0f9).
			a.opt.Log.Printf("bot-agent: waiting for approval (expires %s); sudo install.sh check prints the link", p.ExpiresAt)
		}
		a.enrollWait = time.Duration(p.Interval) * time.Second
		return conn.ErrEnrollPending
	case "enrolled":
		err := a.persistEnrolled(raw)
		a.removeEnrollState()
		return err
	case "error":
		var e protocol.ServerError
		if err := json.Unmarshal(raw, &e); err != nil || e.ErrorCode == "" {
			return errors.New("server error")
		}
		status := ""
		switch e.ErrorCode {
		case "access_denied":
			status = "denied"
		case "expired_token":
			status = "expired"
		case "unsupported":
			status = "unsupported"
		case "unauthenticated":
			status = "rejected"
			// After a pending answer the secret was known, so the server
			// consumed it: the request was approved, but the enrolled frame
			// never arrived (DD q0qn).
			if a.enrollCode != "" || a.enrollStatePending() {
				status = "lost"
			}
		case "rate_limited":
			a.opt.Log.Printf("bot-agent: server error_code=rate_limited")
			a.enrollWait = 60 * time.Second
			return conn.ErrEnrollPending
		default:
			return a.serverError(raw)
		}
		a.writeEnrollState(enrollState{Status: status})
		a.opt.Log.Printf("bot-agent: enrol request %s; run install.sh enroll again (not retrying)", status)
		return errEnrollEnded
	default:
		if typ != "" {
			a.opt.Log.Printf("bot-agent: ignored frame type %s", quoteLog(typ))
		}
		return errors.New("expected enroll_pending")
	}
}

// writeEnrollState replaces the state file (0600) through a temporary file.
func (a *agent) writeEnrollState(st enrollState) {
	b, err := json.Marshal(st)
	if err == nil {
		err = writeFileAtomic(filepath.Join(a.cfg.StateDir, EnrollStateFile), append(b, '\n'), 0o600)
	}
	if err != nil {
		a.opt.Log.Printf("bot-agent: could not write the enrol state")
	}
}

// enrollStatePending reports whether the state file says pending: an
// earlier run of this agent saw the request waiting for approval.
func (a *agent) enrollStatePending() bool {
	b, err := os.ReadFile(filepath.Join(a.cfg.StateDir, EnrollStateFile))
	if err != nil || len(b) > 4096 {
		return false
	}
	var st enrollState
	return json.Unmarshal(b, &st) == nil && st.Status == "pending"
}

func (a *agent) removeEnrollState() {
	err := os.Remove(filepath.Join(a.cfg.StateDir, EnrollStateFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		a.opt.Log.Printf("bot-agent: could not remove the enrol state")
	}
}

func writeFileAtomic(path string, body []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(body); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Chmod(mode); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}
