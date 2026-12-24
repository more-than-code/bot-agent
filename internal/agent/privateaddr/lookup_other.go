//go:build !linux

package privateaddr

import "net/netip"

// kernelLookup exists so the packages build on a developer's machine. The
// agent and the helper run on Linux only.
func kernelLookup(string) ([]netip.Addr, bool) { return nil, false }
