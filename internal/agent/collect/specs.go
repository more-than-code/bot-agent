package collect

import (
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/more-than-code/bot-agent/internal/agent/protocol"
)

// Read limits: /proc/cpuinfo grows with the CPUs, every other file is short.
const (
	maxSpecFile = 64 << 10
	maxCPUInfo  = 8 << 20
)

// Specs reads what the host is made of (agent-protocol v1.39). A fact that
// cannot be read is nil. It never reads a serial number or the machine id.
// Region stays nil: the firmware does not hold it.
func (c *Collector) Specs() *protocol.HostSpecs {
	proc := func(name string, limit int64) string { return readCapped(filepath.Join(c.roots.Proc, name), limit) }
	s := &protocol.HostSpecs{
		Machine:  specText(c.machine()),
		Provider: specText(c.provider()),
		OSName:   specText(c.osName()),
		Kernel:   specText(proc("sys/kernel/osrelease", maxSpecFile)),
	}
	model, mhz := parseCPUInfo(proc("cpuinfo", maxCPUInfo))
	s.CPUModel = specText(model)
	if top := c.maxFreqMHz(); top > 0 {
		mhz = top
	}
	if mhz > 0 {
		s.CPUMHz = &mhz
	}
	if _, n, err := ParseStat(proc("stat", maxCPUInfo)); err == nil && n > 0 {
		s.CPUs = &n
	}
	if total, _, err := ParseMeminfo(proc("meminfo", maxSpecFile)); err == nil && total <= math.MaxInt64 {
		n := int64(total)
		s.MemoryBytes = &n
	}
	return s
}

// machine is the maker and model from the firmware, else the board name of a
// device tree, such as a Raspberry Pi's.
func (c *Collector) machine() string {
	vendor, product := c.dmi("sys_vendor"), c.dmi("product_name")
	switch {
	case vendor == "" && product == "":
		return strings.TrimRight(readCapped(filepath.Join(c.roots.Proc, "device-tree/model"), maxSpecFile), "\x00")
	case strings.HasPrefix(strings.ToLower(product), strings.ToLower(vendor)):
		return product
	}
	return vendor + " " + product
}

// azureChassis is the chassis tag of every Azure machine. A Hyper-V machine
// of one's own has the same maker and model, and another tag.
const azureChassis = "7783-7084-3265-9085-8269-3286-77"

// provider is where the machine runs, by its firmware's texts (agent-protocol
// v1.41): one of the protocol.Provider values, or "" when they don't tell.
func (c *Collector) provider() string {
	vendor, product := c.dmi("sys_vendor"), c.dmi("product_name")
	switch {
	case vendor == "Amazon EC2":
		return protocol.ProviderAWS
	case product == "Google Compute Engine" || product == "Google":
		return protocol.ProviderGCP
	case vendor == "Alibaba Cloud" || strings.HasPrefix(product, "Alibaba Cloud ECS"):
		return protocol.ProviderAlibaba
	case vendor == "Microsoft Corporation" && product == "Virtual Machine":
		switch c.dmi("chassis_asset_tag") {
		case azureChassis:
			return protocol.ProviderAzure
		case "":
			return ""
		}
	case vendor == "Xen":
		// Xen names itself, not where it runs.
		return ""
	}
	if c.machine() == "" {
		return ""
	}
	return protocol.ProviderOther
}

// dmi is one of the firmware's texts, or "" when the maker left it unfilled.
func (c *Collector) dmi(name string) string {
	s := strings.TrimSpace(readCapped(filepath.Join(c.roots.Sys, "class/dmi/id", name), maxSpecFile))
	if firmwareFiller[strings.ToLower(s)] {
		return ""
	}
	return s
}

// firmwareFiller is text makers leave in the fields they did not fill in.
var firmwareFiller = map[string]bool{
	"to be filled by o.e.m.": true,
	"system product name":    true,
	"system manufacturer":    true,
	"default string":         true,
	"not specified":          true,
	"o.e.m.":                 true,
	"unknown":                true,
	"none":                   true,
}

func (c *Collector) osName() string {
	for _, name := range []string{"etc/os-release", "usr/lib/os-release"} {
		for line := range strings.Lines(readCapped(filepath.Join(c.roots.Root, name), maxSpecFile)) {
			if v, ok := strings.CutPrefix(strings.TrimSpace(line), "PRETTY_NAME="); ok {
				return strings.Trim(v, `"'`)
			}
		}
	}
	return ""
}

// maxFreqMHz is the highest speed the kernel lists for any CPU, or 0.
func (c *Collector) maxFreqMHz() int {
	files, _ := filepath.Glob(filepath.Join(c.roots.Sys, "devices/system/cpu/cpu[0-9]*/cpufreq/cpuinfo_max_freq"))
	top := 0
	for _, f := range files {
		if khz, err := strconv.Atoi(strings.TrimSpace(readCapped(f, maxSpecFile))); err == nil {
			top = max(top, khz/1000)
		}
	}
	return top
}

// parseCPUInfo returns the CPU's name and its highest current speed in MHz.
// ARM kernels print codes instead of a name, and no speed.
func parseCPUInfo(data string) (model string, mhz int) {
	var implementer, part string
	for line := range strings.Lines(data) {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		switch strings.TrimSpace(key) {
		case "model name":
			if model == "" {
				model = value
			}
		case "cpu MHz":
			if f, err := strconv.ParseFloat(value, 64); err == nil && f > 0 && f < 1e6 {
				mhz = max(mhz, int(math.Round(f)))
			}
		case "CPU implementer":
			if implementer == "" {
				implementer = value
			}
		case "CPU part":
			if part == "" {
				part = value
			}
		}
	}
	if model == "" {
		model = armCores[implementer+" "+part]
	}
	return model, mhz
}

// armCores names the ARM cores of common servers and boards by their
// implementer and part codes.
var armCores = map[string]string{
	"0x41 0xd03": "Cortex-A53",
	"0x41 0xd05": "Cortex-A55",
	"0x41 0xd07": "Cortex-A57",
	"0x41 0xd08": "Cortex-A72",
	"0x41 0xd09": "Cortex-A73",
	"0x41 0xd0a": "Cortex-A75",
	"0x41 0xd0b": "Cortex-A76",
	"0x41 0xd0c": "Neoverse-N1",
	"0x41 0xd40": "Neoverse-V1",
	"0x41 0xd41": "Cortex-A78",
	"0x41 0xd49": "Neoverse-N2",
	"0x41 0xd4f": "Neoverse-V2",
	"0xc0 0xac3": "Ampere-1",
	"0xc0 0xac4": "Ampere-1a",
}

// specText makes one printable line of at most protocol.MaxSpecText
// characters, or nil when nothing is left.
func specText(s string) *string {
	s = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case r == utf8.RuneError || !unicode.IsPrint(r):
			return -1
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > protocol.MaxSpecText {
		s = strings.TrimSpace(string(r[:protocol.MaxSpecText]))
	}
	if s == "" {
		return nil
	}
	return &s
}

// readCapped is the file's text, or "" when it cannot be read or is larger
// than limit.
func readCapped(path string, limit int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(b)) > limit {
		return ""
	}
	return string(b)
}
