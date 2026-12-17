package hls

import (
	"bytes"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sync/atomic"

	"github.com/qumo-dev/qumo/internal/certreload"
	"github.com/qumo-dev/qumo/internal/envconfig"
)

// originCheck lets in only requests carrying a secret in a header, the one a
// CDN in front adds to every request it sends the egress, so viewers can't
// reach the egress past the CDN's token checks. A nil originCheck lets every
// request in.
type originCheck struct {
	header string
	file   string
	// secrets holds the secrets the header may carry, one per line of file:
	// several let a CDN move to a new one without a refused request.
	secrets atomic.Pointer[[][]byte]
}

// originCheckFromEnv reads the origin check:
//
//	HLS_ORIGIN_HEADER      - the request header a CDN in front carries the origin secret in (default: none, every request is let in)
//	HLS_ORIGIN_SECRET_FILE - a file of the secrets that header may carry, one per line, read again every minute; set both or neither
//
// The file is read again until ctx ends.
func originCheckFromEnv(ctx context.Context) (*originCheck, error) {
	header := envconfig.String("HLS_ORIGIN_HEADER", "")
	file := envconfig.String("HLS_ORIGIN_SECRET_FILE", "")
	if header == "" && file == "" {
		return nil, nil
	}
	if header == "" || file == "" {
		return nil, errors.New("hls: set both HLS_ORIGIN_HEADER and HLS_ORIGIN_SECRET_FILE, or neither")
	}
	o := &originCheck{header: header, file: file}
	if err := o.load(); err != nil {
		return nil, fmt.Errorf("hls: HLS_ORIGIN_SECRET_FILE: %w", err)
	}
	go certreload.Run(ctx, func() {
		if err := o.load(); err != nil {
			slog.Warn("hls: keeping the origin secrets", "file", o.file, "err", err)
		}
	})
	return o, nil
}

// load reads the secrets from the file, keeping the ones it holds when the
// file can't be read or holds none.
func (o *originCheck) load() error {
	data, err := os.ReadFile(o.file)
	if err != nil {
		return err
	}
	var secrets [][]byte
	for line := range bytes.Lines(data) {
		if s := bytes.TrimSpace(line); len(s) > 0 {
			secrets = append(secrets, s)
		}
	}
	if len(secrets) == 0 {
		return errors.New("no secret in the file")
	}
	o.secrets.Store(&secrets)
	return nil
}

// allows reports whether value is one of the secrets.
func (o *originCheck) allows(value string) bool {
	v := []byte(value)
	ok := 0
	for _, s := range *o.secrets.Load() {
		ok |= subtle.ConstantTimeCompare(v, s)
	}
	return ok == 1
}

// wrap returns next behind the check: a request without one of the secrets
// in the header is answered 403.
func (o *originCheck) wrap(next http.Handler) http.Handler {
	if o == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !o.allows(r.Header.Get(o.header)) {
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}
