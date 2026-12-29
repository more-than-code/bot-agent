package collect

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/more-than-code/bot-agent/internal/agent/protocol"
)

const (
	x86Info = "processor\t: 0\nmodel\t\t: 79\nmodel name\t: Intel(R) Xeon(R) CPU @ 2.20GHz\ncpu MHz\t\t: 2199.998\n\n" +
		"processor\t: 1\nmodel\t\t: 79\nmodel name\t: Intel(R) Xeon(R) CPU @ 2.20GHz\ncpu MHz\t\t: 2199.998\n"
	piInfo = "processor\t: 0\nBogoMIPS\t: 108.00\nCPU implementer\t: 0x41\nCPU architecture: 8\nCPU part\t: 0xd08\n\n" +
		"Hardware\t: BCM2835\nRevision\t: c03114\nSerial\t\t: 10000000deadbeef\nModel\t\t: Raspberry Pi 4 Model B Rev 1.4\n"
	graviton = "processor\t: 0\nBogoMIPS\t: 243.75\nCPU implementer\t: 0x41\nCPU part\t: 0xd0c\n"
	mem      = "MemTotal:        2023876 kB\nMemAvailable:    1363932 kB\n"
	stat2    = "cpu  1 1 1 1 1 1 1 1\ncpu0 1 1 1 1 1 1 1 1\ncpu1 1 1 1 1 1 1 1 1\n"
)

func specsOf(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, body := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	c := New(Roots{Proc: filepath.Join(root, "proc"), Sys: filepath.Join(root, "sys"), Root: root}, nil)
	raw, err := json.Marshal(c.Specs())
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestSpecs(t *testing.T) {
	const dmi = "sys/class/dmi/id/"
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"x86 cloud VM", map[string]string{
			dmi + "sys_vendor": "Google\n", dmi + "product_name": "Google Compute Engine\n", dmi + "product_serial": "SECRET-1\n",
			"proc/cpuinfo": x86Info, "proc/stat": stat2, "proc/meminfo": mem,
			"etc/os-release":            "NAME=\"Debian GNU/Linux\"\nPRETTY_NAME=\"Debian GNU/Linux 12 (bookworm)\"\n",
			"proc/sys/kernel/osrelease": "6.1.0-28-cloud-amd64\n",
		}, `{"machine":"Google Compute Engine","cpu_model":"Intel(R) Xeon(R) CPU @ 2.20GHz","cpus":2,"cpu_mhz":2200,"memory_bytes":2072449024,"os_name":"Debian GNU/Linux 12 (bookworm)","kernel":"6.1.0-28-cloud-amd64","provider":"gcp","region":null}`},
		{"arm cloud VM, no speed", map[string]string{
			dmi + "sys_vendor": "Amazon EC2\n", dmi + "product_name": "t4g.small\n", "proc/cpuinfo": graviton,
		}, `{"machine":"Amazon EC2 t4g.small","cpu_model":"Neoverse-N1","cpus":null,"cpu_mhz":null,"memory_bytes":null,"os_name":null,"kernel":null,"provider":"aws","region":null}`},
		{"raspberry pi", map[string]string{
			"proc/device-tree/model": "Raspberry Pi 4 Model B Rev 1.4\x00", "proc/device-tree/serial-number": "10000000deadbeef\x00", "proc/cpuinfo": piInfo,
			"sys/devices/system/cpu/cpu0/cpufreq/cpuinfo_max_freq": "1500000\n",
			"sys/devices/system/cpu/cpu3/cpufreq/cpuinfo_max_freq": "1800000\n",
		}, `{"machine":"Raspberry Pi 4 Model B Rev 1.4","cpu_model":"Cortex-A72","cpus":null,"cpu_mhz":1800,"memory_bytes":null,"os_name":null,"kernel":null,"provider":"other","region":null}`},
		{"filler text, os-release in usr/lib", map[string]string{
			dmi + "sys_vendor": "To Be Filled By O.E.M.\n", dmi + "product_name": "System Product Name\n",
			"usr/lib/os-release": "PRETTY_NAME='SUSE Linux Enterprise Server 16.0'\n", "proc/cpuinfo": "CPU implementer\t: 0x99\nCPU part\t: 0x001\n",
		}, `{"machine":null,"cpu_model":null,"cpus":null,"cpu_mhz":null,"memory_bytes":null,"os_name":"SUSE Linux Enterprise Server 16.0","kernel":null,"provider":null,"region":null}`},
		{"nothing readable", nil,
			`{"machine":null,"cpu_model":null,"cpus":null,"cpu_mhz":null,"memory_bytes":null,"os_name":null,"kernel":null,"provider":null,"region":null}`},
		{"odd files", map[string]string{
			"proc/sys/kernel/osrelease": strings.Repeat("6", maxSpecFile+1), "proc/stat": "x", "proc/meminfo": "MemTotal: 0 kB\n",
			"proc/cpuinfo": "model name\t: a\x1b[31m\u202eb\xff\tc\ncpu MHz\t: NaN\n",
		}, `{"machine":null,"cpu_model":"a[31mb c","cpus":null,"cpu_mhz":null,"memory_bytes":null,"os_name":null,"kernel":null,"provider":null,"region":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := specsOf(t, tc.files); got != tc.want {
				t.Fatalf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}

func TestSpecTextCut(t *testing.T) {
	got := specText(strings.Repeat("é", 500))
	if got == nil || utf8.RuneCountInString(*got) != protocol.MaxSpecText {
		t.Fatalf("cut %v", got)
	}
}

func TestProvider(t *testing.T) {
	const dmi = "sys/class/dmi/id/"
	for _, tc := range []struct {
		name, vendor, product, chassis string
		want                           string
	}{
		{"aws", "Amazon EC2", "c5.metal", "Amazon EC2", "aws"},
		{"google", "Google", "Google Compute Engine", "", "gcp"},
		{"google laptop", "Google", "Eve", "", "other"},
		{"alibaba", "Alibaba Cloud", "Alibaba Cloud ECS", "", "alibaba"},
		{"azure", "Microsoft Corporation", "Virtual Machine", azureChassis, "azure"},
		{"own hyper-v", "Microsoft Corporation", "Virtual Machine", "2831-3616-6111-9725-0803-0833-46", "other"},
		{"hyper-v or azure", "Microsoft Corporation", "Virtual Machine", "", ""},
		{"azure's tag elsewhere", "Dell Inc.", "PowerEdge R640", azureChassis, "other"},
		{"xen", "Xen", "HVM domU", "", ""},
		{"filler", "To Be Filled By O.E.M.", "Default string", "", ""},
		{"no firmware texts", "", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := specsOf(t, map[string]string{
				dmi + "sys_vendor": tc.vendor + "\n", dmi + "product_name": tc.product + "\n", dmi + "chassis_asset_tag": tc.chassis + "\n",
			})
			var got protocol.HostSpecs
			if err := json.Unmarshal([]byte(raw), &got); err != nil {
				t.Fatal(err)
			}
			provider := ""
			if got.Provider != nil {
				provider = *got.Provider
			}
			if provider != tc.want || got.Region != nil {
				t.Fatalf("got %s", raw)
			}
		})
	}
}
