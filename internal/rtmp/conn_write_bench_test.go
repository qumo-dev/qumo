package rtmp

import (
	"testing"
)

// BenchmarkWriteRawMessage targets Conn.writeRawMessage (the chunked message
// writer), which the async-writer change moves off the caller's mutex.
func BenchmarkWriteRawMessage(b *testing.B) {
	// fakeNetConn with an empty write queue discards every write.
	conn := newConn(&fakeNetConn{})
	conn.writeChunkSize = 4096

	payload := make([]byte, 4000)
	for i := range payload {
		payload[i] = byte(i)
	}
	msg := &rawMessage{typeID: messageTypeVideo, streamID: 1, timestamp: 33, payload: payload}

	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = conn.writeRawMessage(csidVideo, msg)
	}
}

func BenchmarkWriteRawMessageParallel(b *testing.B) {
	conn := newConn(&fakeNetConn{})
	conn.writeChunkSize = 4096

	payload := make([]byte, 4000)
	for i := range payload {
		payload[i] = byte(i)
	}
	msg := &rawMessage{typeID: messageTypeVideo, streamID: 1, timestamp: 33, payload: payload}

	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_ = conn.writeRawMessage(csidVideo, msg)
		}
	})
}
