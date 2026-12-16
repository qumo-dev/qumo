package doctor

import (
	"bytes"
	"errors"
	"testing"

	"github.com/qumo-dev/qumo/internal/gctune"
	"github.com/stretchr/testify/assert"
)

func TestReport(t *testing.T) {
	tests := map[string]struct {
		env         gctune.Env
		wantContain []string
	}{
		"nothing set → runtime default, opt-in hint": {
			env:         gctune.Env{},
			wantContain: []string{"GOGC        = (unset)", "RELAY_GOGC  = (unset)", "100%", "source: runtime default", "Set RELAY_GOGC"},
		},
		"RELAY_GOGC applied → shows value and source": {
			env:         gctune.Env{RelayGOGC: "800"},
			wantContain: []string{"RELAY_GOGC  = 800", "800%", "source: RELAY_GOGC"},
		},
		"GOGC owns it → runtime-controlled, shadowed RELAY_GOGC surfaced": {
			env:         gctune.Env{GOGC: "150", RelayGOGC: "800"},
			wantContain: []string{"GOGC=150 (runtime-controlled)", "source: GOGC", "never overrides", "RELAY_GOGC \"800\" ignored because GOGC \"150\" is set"},
		},
		"invalid RELAY_GOGC → warning + falls back to default": {
			env:         gctune.Env{RelayGOGC: "notanint"},
			wantContain: []string{"Warning:", "invalid RELAY_GOGC", "100%", "source: runtime default"},
		},
		"GOMEMLIMIT set → discouraged warning": {
			env:         gctune.Env{RelayGOGC: "800", GOMEMLIMIT: "8GiB"},
			wantContain: []string{"GOMEMLIMIT  = 8GiB", "GOMEMLIMIT is set (8GiB); not recommended"},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			report(&buf, tt.env, capacityEnv{})
			out := buf.String()
			for _, want := range tt.wantContain {
				assert.Contains(t, out, want)
			}
		})
	}
}

func TestReport_Capacity(t *testing.T) {
	tests := map[string]struct {
		env         capacityEnv
		wantContain []string
		wantMissing string
	}{
		"nothing set → no limits": {
			env:         capacityEnv{},
			wantContain: []string{"MAX_EGRESS_KBPS    = (unset)", "MAX_CPU_PERCENT    = (unset)", "MAX_MEMORY_PERCENT = (unset)", "Egress:   no limit", "Host CPU: no limit", "Memory:   no limit"},
		},
		"all set → full, room and ceiling": {
			env: capacityEnv{maxEgressKbps: "80000", maxCPUPercent: "75", maxMemoryPercent: "80"},
			wantContain: []string{
				"Egress:   full at 80000 kbit/s, room again at or below 72000, new client sessions refused from 88000",
				"Host CPU: full at 75%, room again at or below 67, new client sessions refused from 83",
				"Memory:   full at 80%, room again at or below 72, new client sessions refused from 88",
			},
			wantMissing: "will not start",
		},
		"invalid → each warned": {
			env:         capacityEnv{maxEgressKbps: "fast", maxMemoryPercent: "95"},
			wantContain: []string{`invalid MAX_EGRESS_KBPS "fast"`, `invalid MAX_MEMORY_PERCENT "95"`, "the relay will not start"},
		},
		"a watermark whose resource can't be measured": {
			env: capacityEnv{maxEgressKbps: "75000", maxCPUPercent: "75", maxMemoryPercent: "80",
				lineErr: errors.New("no default route"), cpuErr: errors.New("no /proc/stat"), memoryErr: errors.New("no cgroup")},
			wantContain: []string{
				"MAX_EGRESS_KBPS needs the host's line counters (no default route): the relay will not start with it",
				"MAX_CPU_PERCENT needs the host's CPU times (no /proc/stat): the relay will not start with it",
				"MAX_MEMORY_PERCENT needs the relay's memory limit (no cgroup): the relay will not start with it",
			},
		},
		"a session cap left set": {
			env:         capacityEnv{maxClientSessions: "500"},
			wantContain: []string{"MAX_CLIENT_SESSIONS is no longer supported: the relay will not start with it"},
		},
		"no watermark where nothing can be measured": {
			env:         capacityEnv{lineErr: errors.New("x"), cpuErr: errors.New("x"), memoryErr: errors.New("x")},
			wantContain: []string{"Egress:   no limit", "Host CPU: no limit", "Memory:   no limit"},
			wantMissing: "will not start",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer

			err := report(&buf, gctune.Env{}, tt.env)

			assert.NoError(t, err)
			out := buf.String()
			for _, want := range tt.wantContain {
				assert.Contains(t, out, want)
			}
			if tt.wantMissing != "" {
				assert.NotContains(t, out, tt.wantMissing)
			}
		})
	}
}

func TestRun_RejectsArgs(t *testing.T) {
	// A stray topic/flag must get feedback, not a silently-ignored full report.
	assert.Error(t, Run([]string{"gc"}))
}
