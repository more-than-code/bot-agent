package collect

import (
	"reflect"
	"testing"
)

// us1 as read on 2026-12-27 (DD 4ggu): an OpenVZ disk and its only partition.
const us1Diskstats = ` 182  450736 ploop28171 15568679 0 628179175 0 319927361 0 5228439024 0 0 0 0
 182  450737 ploop28171p1 13187840 0 533475243 0 81568464 0 1308509313 0 0 0 0
`

func TestParseDiskstatsPloop(t *testing.T) {
	for _, tc := range []struct {
		name, data string
		want       []DiskIO
	}{
		{"us1", us1Diskstats, []DiskIO{{"ploop28171", 533475243 * 512, 1308509313 * 512}}},
		{"no partition", " 182 16 ploop5 1 0 10 0 1 0 20 0 0 0 0\n", []DiskIO{{"ploop5", 10 * 512, 20 * 512}}},
		{"two partitions", " 182 16 ploop5 1 0 99 0 1 0 99 0 0 0 0\n 182 17 ploop5p1 1 0 1 0 1 0 2 0 0 0 0\n 182 18 ploop5p2 1 0 10 0 1 0 20 0 0 0 0\n", []DiskIO{{"ploop5", 11 * 512, 22 * 512}}},
		{"other disks keep their own line", " 8 0 sda 1 0 10 0 1 0 20 0 0 0 0\n 8 1 sda1 1 0 1 0 1 0 2 0 0 0 0\n", []DiskIO{{"sda", 10 * 512, 20 * 512}}},
	} {
		got, err := ParseDiskstats(tc.data)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %+v (%v), want %+v", tc.name, got, err, tc.want)
		}
	}
}
