package relay

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestBroadcastNotify_Init(t *testing.T) {
	var n broadcastNotify
	n.init()
	state := n.listen()
	assert.Equal(t, uint64(0), state.seq, "initial seq should be 0")
	assert.NotNil(t, state.ch, "initial channel should not be nil")
}

func TestBroadcastNotify_ZeroValueSafe(t *testing.T) {
	// Verify lazyInit makes zero-value safe
	var n broadcastNotify
	state := n.listen()
	assert.Equal(t, uint64(0), state.seq, "zero-value should return seq=0")
	assert.NotNil(t, state.ch, "zero-value should return valid channel")
}

func TestBroadcastNotify_NotifyAdvancesSeq(t *testing.T) {
	var n broadcastNotify
	n.init()

	state := n.listen()
	assert.Equal(t, uint64(0), state.seq)

	n.notify()

	state = n.listen()
	assert.Equal(t, uint64(1), state.seq, "notify should advance seq by 1")

	n.notify()
	state = n.listen()
	assert.Equal(t, uint64(2), state.seq, "second notify should advance seq to 2")
}

func TestBroadcastNotify_OldChannelClosed(t *testing.T) {
	var n broadcastNotify
	n.init()

	// Capture the initial channel
	before := n.listen()
	assert.Equal(t, uint64(0), before.seq)

	// Notify should close the old channel
	n.notify()

	// The old channel should be closed - select should return immediately
	select {
	case <-before.ch:
		// Expected: channel is closed
	default:
		t.Error("old channel should be closed after notify")
	}

	// The new channel should be open (not closed)
	after := n.listen()
	select {
	case <-after.ch:
		t.Error("new channel should not be closed after notify")
	default:
		// Expected: channel is open
	}
}
