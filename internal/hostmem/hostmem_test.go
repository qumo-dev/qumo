package hostmem

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	cgroup  = "0::/nomad.slice/relay.scope\n"
	dir     = cgroupRoot + "/nomad.slice/relay.scope"
	parent  = cgroupRoot + "/nomad.slice"
	meminfo = "MemTotal:        2000000 kB\nMemFree:          100000 kB\nMemAvailable:     500000 kB\n"
)

// host is the use meminfo reports: 1,500,000 kB of 2,000,000 kB.
var host = Usage{Used: 1_500_000 * 1024, Limit: 2_000_000 * 1024}

func TestRead(t *testing.T) {
	tests := map[string]struct {
		files fakeFS
		want  Usage
	}{
		"the cgroup's working set against its limit": {
			files: fakeFS{
				procSelfCgroup:          cgroup,
				dir + "/memory.max":     "1073741824\n",
				dir + "/memory.current": "600000000\n",
				dir + "/memory.stat":    "anon 400000000\nfile 200000000\ninactive_file 100000000\n",
			},
			want: Usage{Used: 500_000_000, Limit: 1 << 30},
		},
		"an ancestor's limit nearer to being reached": {
			files: fakeFS{
				procSelfCgroup:             cgroup,
				dir + "/memory.max":        "1000\n",
				dir + "/memory.current":    "300\n",
				dir + "/memory.stat":       "inactive_file 0\n",
				parent + "/memory.max":     "500\n",
				parent + "/memory.current": "400\n",
				parent + "/memory.stat":    "inactive_file 0\n",
			},
			want: Usage{Used: 400, Limit: 500},
		},
		"its own limit nearer to being reached": {
			files: fakeFS{
				procSelfCgroup:             cgroup,
				dir + "/memory.max":        "1000\n",
				dir + "/memory.current":    "900\n",
				dir + "/memory.stat":       "inactive_file 0\n",
				parent + "/memory.max":     "5000\n",
				parent + "/memory.current": "1000\n",
				parent + "/memory.stat":    "inactive_file 0\n",
			},
			want: Usage{Used: 900, Limit: 1000},
		},
		"a limit set only on an ancestor": {
			files: fakeFS{
				procSelfCgroup:             cgroup,
				dir + "/memory.max":        "max\n",
				parent + "/memory.max":     "1000\n",
				parent + "/memory.current": "250\n",
				parent + "/memory.stat":    "inactive_file 50\n",
			},
			want: Usage{Used: 200, Limit: 1000},
		},
		"no limit over it is judged against the host": {
			files: fakeFS{
				procSelfCgroup:         cgroup,
				dir + "/memory.max":    "max\n",
				parent + "/memory.max": "max\n",
				procMeminfo:            meminfo,
			},
			want: host,
		},
		"the host's root cgroup, which has no limit, is judged against the host": {
			files: fakeFS{procSelfCgroup: "0::/\n", procMeminfo: meminfo},
			want:  host,
		},
		"a container's own cgroup namespace reads its limit at the root": {
			files: fakeFS{
				procSelfCgroup:                 "0::/\n",
				cgroupRoot + "/memory.max":     "2000\n",
				cgroupRoot + "/memory.current": "1500\n",
				cgroupRoot + "/memory.stat":    "inactive_file 500\n",
				procMeminfo:                    meminfo,
			},
			want: Usage{Used: 1000, Limit: 2000},
		},
		"memory kept under cgroup v1 is judged against the host": {
			files: fakeFS{procSelfCgroup: "4:memory:/user.slice\n0::/user.slice\n", procMeminfo: meminfo},
			want:  host,
		},
		"no cgroup v2 is judged against the host": {
			files: fakeFS{procSelfCgroup: "1:memory:/\n", procMeminfo: meminfo},
			want:  host,
		},
		"reclaimable cache past the current reads as none in use": {
			files: fakeFS{
				procSelfCgroup:          cgroup,
				dir + "/memory.max":     "1000\n",
				dir + "/memory.current": "100\n",
				dir + "/memory.stat":    "inactive_file 200\n",
			},
			want: Usage{Used: 0, Limit: 1000},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := read(tt.files.readFile)

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestRead_Fails(t *testing.T) {
	tests := map[string]struct {
		files fakeFS
	}{
		"nothing reported": {files: fakeFS{}},
		"a limit without its use": {
			files: fakeFS{procSelfCgroup: cgroup, dir + "/memory.max": "1000\n"},
		},
		"a limit that is not a number": {
			files: fakeFS{procSelfCgroup: cgroup, dir + "/memory.max": "lots\n"},
		},
		"meminfo without MemAvailable": {files: fakeFS{procMeminfo: "MemTotal: 2000 kB\n"}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := read(tt.files.readFile)

			assert.Error(t, err)
		})
	}
}

func TestUsage_Percent(t *testing.T) {
	tests := map[string]struct {
		usage Usage
		want  int64
	}{
		"rounded down":      {usage: Usage{Used: 500_000_000, Limit: 1 << 30}, want: 46},
		"no limit known: 0": {usage: Usage{Used: 5}, want: 0},
		"all of it in use":  {usage: Usage{Used: 1000, Limit: 1000}, want: 100},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.usage.Percent())
		})
	}
}
