package hostcpu

import (
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParse(t *testing.T) {
	tests := map[string]struct {
		stat    string
		want    Times
		wantErr bool
	}{
		"every field, guest left out": {
			stat: "cpu  1 2 4 100 50 8 16 32 1000 1000\ncpu0 9 9 9 9 9 9 9 9 9 9\n",
			want: Times{1, 2, 4, 100, 50, 8, 16, 32},
		},
		"the sum, not one CPU's line": {
			stat: "cpu0 9 9 9 9 9 9 9 9\ncpu  1 0 0 7 0 0 0 0\n",
			want: Times{1, 0, 0, 7},
		},
		"no cpu line":            {stat: "intr 1 2 3\n", wantErr: true},
		"empty":                  {stat: "", wantErr: true},
		"a kernel without steal": {stat: "cpu  1 2 3 4 5 6 7\n", wantErr: true},
		"not a number":           {stat: "cpu  1 2 3 x 5 6 7 8\n", wantErr: true},
		"a host that counts none": {
			stat: "cpu  0 0 0 0 0 0 0 0 0 0\n", wantErr: true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := parse(strings.NewReader(tt.stat))

			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestTimes_PercentSince(t *testing.T) {
	first := Times{1000, 1000, 1000, 1000, 1000, 1000, 1000, 1000}
	// after is first with the given field moved by each amount.
	after := func(moves map[int]int) Times {
		now := first
		for i, d := range moves {
			now[i] = uint64(int(now[i]) + d)
		}
		return now
	}
	tests := map[string]struct {
		now    Times
		want   int64
		wantOK bool
	}{
		"user":                               {now: after(map[int]int{0: 50, 3: 50}), want: 50, wantOK: true},
		"nice":                               {now: after(map[int]int{1: 50, 3: 50}), want: 50, wantOK: true},
		"system":                             {now: after(map[int]int{2: 50, 3: 50}), want: 50, wantOK: true},
		"irq":                                {now: after(map[int]int{5: 50, 3: 50}), want: 50, wantOK: true},
		"softirq":                            {now: after(map[int]int{6: 50, 3: 50}), want: 50, wantOK: true},
		"steal is busy":                      {now: after(map[int]int{7: 50, 3: 50}), want: 50, wantOK: true},
		"iowait is not busy":                 {now: after(map[int]int{0: 50, 4: 50}), want: 50, wantOK: true},
		"all busy":                           {now: after(map[int]int{0: 200}), want: 100, wantOK: true},
		"all idle":                           {now: after(map[int]int{3: 200}), want: 0, wantOK: true},
		"rounds down":                        {now: after(map[int]int{0: 749, 3: 251}), want: 74, wantOK: true},
		"iowait going back is still":         {now: after(map[int]int{0: 80, 3: 20, 4: -900}), want: 80, wantOK: true},
		"steal going back hides no busy one": {now: after(map[int]int{0: 80, 3: 20, 7: -900}), want: 80, wantOK: true},
		"no time passed":                     {now: first},
		"every counter going back":           {now: Times{}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, ok := tt.now.PercentSince(first)

			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestRead(t *testing.T) {
	times, err := Read()

	if runtime.GOOS != "linux" {
		assert.Error(t, err, "only Linux reports them")
		return
	}
	require.NoError(t, err)
	assert.NotZero(t, times)
}
