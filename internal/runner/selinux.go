package runner

import (
	"os"
	"path/filepath"
)

// containerLabel is the SELinux label for content containers may use. It is
// fixed: nothing from a request or runner.toml reaches it.
const containerLabel = "system_u:object_r:container_file_t:s0"

// labeler returns the call that lets containers use what the helper mounts
// into them, or nil on a host without SELinux; permissive counts as on
// (docs/spec-selinux-mounts.md). It takes an open file, never a path. A
// label that cannot be set is logged, once per request, and does not stop the verb: a host
// whose policy has no such label does not confine containers either.
func (sys Sys) labeler() func(fd int) {
	if _, err := os.Stat(filepath.Join(sys.Sysfs, "fs", "selinux", "enforce")); err != nil {
		return nil
	}
	set := sys.setLabel
	if set == nil {
		set = fsetLabel
	}
	logged := false
	return func(fd int) {
		if err := set(fd, containerLabel); err != nil && !logged {
			logged = true
			logf(sys, "bot-agent-runner: selinux: could not label a mounted file: "+err.Error())
		}
	}
}
