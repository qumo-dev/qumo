package hostmem

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func files(m map[string]string) func(string) ([]byte, error) {
	return func(name string) ([]byte, error) {
		s, ok := m[name]
		if !ok {
			return nil, errors.New("no such file")
		}
		return []byte(s), nil
	}
}

const (
	cgroup  = "0::/nomad.slice/relay.scope\n"
	dir     = cgroupRoot + "/nomad.slice/relay.scope"
	meminfo = "MemTotal:        2000000 kB\nMemFree:          100000 kB\nMemAvailable:     500000 kB\n"
)

func TestRead(t *testing.T) {
	tests := map[string]struct {
		files map[string]string
		want  Usage
	}{
		"the cgroup's working set against its limit": {
			files: map[string]string{
				procSelfCgroup:          cgroup,
				dir + "/memory.max":     "1073741824\n",
				dir + "/memory.current": "600000000\n",
				dir + "/memory.stat":    "anon 400000000\nfile 200000000\ninactive_file 100000000\n",
			},
			want: Usage{Used: 500_000_000, Limit: 1 << 30},
		},
		"a cgroup with no limit is judged against the host": {
			files: map[string]string{
				procSelfCgroup:      cgroup,
				dir + "/memory.max": "max\n",
				procMeminfo:         meminfo,
			},
			want: Usage{Used: 1_500_000 * 1024, Limit: 2_000_000 * 1024},
		},
		"no cgroup v2 is judged against the host": {
			files: map[string]string{procSelfCgroup: "1:memory:/\n", procMeminfo: meminfo},
			want:  Usage{Used: 1_500_000 * 1024, Limit: 2_000_000 * 1024},
		},
		"reclaimable cache past the current reads as none in use": {
			files: map[string]string{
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
			got, err := read(files(tt.files))

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestRead_Fails(t *testing.T) {
	tests := map[string]map[string]string{
		"nothing reported": {},
		"a limit without its use": {
			procSelfCgroup: cgroup, dir + "/memory.max": "1000\n",
		},
		"meminfo without MemAvailable": {procMeminfo: "MemTotal: 2000 kB\n"},
	}
	for name, fs := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := read(files(fs))

			assert.Error(t, err)
		})
	}
}

func TestUsage_Percent(t *testing.T) {
	assert.Equal(t, int64(46), Usage{Used: 500_000_000, Limit: 1 << 30}.Percent(), "rounded down")
	assert.Zero(t, Usage{Used: 5}.Percent(), "no limit known: 0")
}
