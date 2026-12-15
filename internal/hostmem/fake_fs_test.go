package hostmem

import (
	"fmt"
	"io/fs"
)

// fakeFS is the files a test reads, by name; a name it lacks does not exist,
// as os.ReadFile reports it.
type fakeFS map[string]string

func (f fakeFS) readFile(name string) ([]byte, error) {
	s, ok := f[name]
	if !ok {
		return nil, fmt.Errorf("open %s: %w", name, fs.ErrNotExist)
	}
	return []byte(s), nil
}
