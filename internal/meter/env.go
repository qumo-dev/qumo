package meter

import (
	"context"
	"fmt"
	"os"
)

// FromEnv returns the Reporter of the server name to QUMO_USAGE_URL, or nil
// when it is unset:
//
//	QUMO_USAGE_URL   - where usage is reported (package usage); needs QUMO_AUTH_KEYS, whose keys it is reported under
//	QUMO_RELAY_TOKEN - bearer token sent to it
func FromEnv(name string) (*Reporter, error) {
	usageURL := os.Getenv("QUMO_USAGE_URL")
	if usageURL == "" {
		return nil, nil
	}
	if os.Getenv("QUMO_AUTH_KEYS") == "" {
		return nil, fmt.Errorf("%s: QUMO_USAGE_URL needs QUMO_AUTH_KEYS: usage is reported under the keys of the key set", name)
	}
	r, err := New(Config{Name: name, URL: usageURL, Token: os.Getenv("QUMO_RELAY_TOKEN")})
	if err != nil {
		return nil, fmt.Errorf("%s: QUMO_USAGE_URL: %w", name, err)
	}
	return r, nil
}

// Start runs r until the returned stop is called, which sends what is left
// once more and returns when it has: call it after the server has shut down
// and its sessions have recorded their close. A nil Reporter runs nothing.
func (r *Reporter) Start() (stop func()) {
	if r == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Run(ctx)
	}()
	return func() {
		cancel()
		<-done
	}
}
