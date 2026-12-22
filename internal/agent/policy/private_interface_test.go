package policy

import "testing"

// v1.34: private_interface names one interface. Absent or empty is off; a
// refused name, an unquoted or a repeated key makes the whole file invalid.
func TestPrivateInterfaceKey(t *testing.T) {
	for _, tc := range []struct {
		body, name, reason string
	}{
		{"enabled = true\n", "", ""},
		{"private_interface = \"\"\n", "", ""},
		{"private_interface = \"tailscale0\"\n", "tailscale0", ""},
		{"private_interface = \"ens18.100\"\n", "ens18.100", ""},
		{"private_interface = \"lo\"\n", "", "parse"},
		{"private_interface = \"docker0\"\n", "", "parse"},
		{"private_interface = \"br-0a1b2c\"\n", "", "parse"},
		{"private_interface = \"veth0\"\n", "", "parse"},
		{"private_interface = \"a-name-over-15-b\"\n", "", "parse"},
		{"private_interface = \"eth0 \"\n", "", "parse"},
		{"private_interface = eth1\n", "", "parse"},
		{"private_interface = [\"eth1\"]\n", "", "parse"},
		{"private_interface = \"eth1\" \"eth2\"\n", "", "parse"},
		{"private_interface = \"eth1\"\nprivate_interface = \"eth1\"\n", "", "parse"},
		{"private_interfaces = \"eth1\"\n", "", "unknown_key"},
	} {
		p := loadBytes(t, []byte(tc.body), 0o644, rootUID)
		if p.Valid != (tc.reason == "") || p.PrivateInterface != tc.name || p.Reason != tc.reason {
			t.Fatalf("%q: valid=%v name=%q reason=%q", tc.body, p.Valid, p.PrivateInterface, p.Reason)
		}
	}
}
