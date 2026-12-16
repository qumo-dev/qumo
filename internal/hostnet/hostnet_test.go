package hostnet

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const routes = `Iface	Destination	Gateway 	Flags	RefCnt	Use	Metric	Mask		MTU	Window	IRTT
tailscale0	00000000	00000000	0001	0	0	500	00000000	0	0	0
eth0	00000000	0100A8C0	0003	0	0	100	00000000	0	0	0
eth0	0000A8C0	00000000	0001	0	0	100	00FFFFFF	0	0	0
`

const dev = `Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo: 1000 10 0 0 0 0 0 0 1000 10 0 0 0 0 0 0
  eth0: 5000 50 0 0 0 0 0 0 987654321 900 0 0 0 0 0 0
tailscale0: 70 1 0 0 0 0 0 0 42 1 0 0 0 0 0 0
`

// The default route with the lowest metric is the line: eth0, not
// tailscale0.
func TestRead(t *testing.T) {
	line, err := read(fakeFS{procNetRoute: routes, procNetDev: dev}.readFile)

	require.NoError(t, err)
	assert.Equal(t, Line{Interface: "eth0", Sent: 987654321}, line)
}

func TestRead_Fails(t *testing.T) {
	tests := map[string]struct {
		files fakeFS
	}{
		"no routes":          {files: fakeFS{procNetDev: dev}},
		"no default route":   {files: fakeFS{procNetRoute: "Iface Destination Gateway Flags RefCnt Use Metric Mask\neth0 0000A8C0 00000000 0001 0 0 100 00FFFFFF\n", procNetDev: dev}},
		"no counters":        {files: fakeFS{procNetRoute: routes}},
		"interface unlisted": {files: fakeFS{procNetRoute: routes, procNetDev: "    lo: 1 1 0 0 0 0 0 0 1 1 0 0 0 0 0 0\n"}},
		"short counters":     {files: fakeFS{procNetRoute: routes, procNetDev: "  eth0: 1 2 3\n"}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := read(tt.files.readFile)

			assert.ErrorContains(t, err, "read the line")
		})
	}
}
