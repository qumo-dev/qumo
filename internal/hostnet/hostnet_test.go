package hostnet

import (
	"errors"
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

func files(m map[string]string) func(string) ([]byte, error) {
	return func(name string) ([]byte, error) {
		s, ok := m[name]
		if !ok {
			return nil, errors.New("no such file")
		}
		return []byte(s), nil
	}
}

func TestRead(t *testing.T) {
	sent, iface, err := read(files(map[string]string{procNetRoute: routes, procNetDev: dev}))

	require.NoError(t, err)
	assert.Equal(t, "eth0", iface, "the default route with the lowest metric")
	assert.Equal(t, uint64(987654321), sent)
}

func TestRead_Fails(t *testing.T) {
	tests := map[string]map[string]string{
		"no routes":          {procNetDev: dev},
		"no default route":   {procNetRoute: "Iface Destination Gateway Flags RefCnt Use Metric Mask\neth0 0000A8C0 00000000 0001 0 0 100 00FFFFFF\n", procNetDev: dev},
		"no counters":        {procNetRoute: routes},
		"interface unlisted": {procNetRoute: routes, procNetDev: "    lo: 1 1 0 0 0 0 0 0 1 1 0 0 0 0 0 0\n"},
		"short counters":     {procNetRoute: routes, procNetDev: "  eth0: 1 2 3\n"},
	}
	for name, fs := range tests {
		t.Run(name, func(t *testing.T) {
			_, _, err := read(files(fs))

			assert.ErrorContains(t, err, "read the line")
		})
	}
}
