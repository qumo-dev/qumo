package version

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestVersionFunctions(t *testing.T) {
	origVersion := version
	origCommit := commit
	origDate := date

	defer func() {
		version = origVersion
		commit = origCommit
		date = origDate
	}()

	t.Run("DefaultValues", func(t *testing.T) {
		assert.Equal(t, "dev", Version())
		assert.Equal(t, "none", Commit())
		assert.Equal(t, "unknown", Date())

		full := Full()
		assert.Contains(t, full, "qumo dev")
		assert.Contains(t, full, "commit: none")
		assert.Contains(t, full, "built:  unknown")

		assert.Equal(t, "qumo dev", Short())
	})

	t.Run("ModifiedValues", func(t *testing.T) {
		// As ldflags inject them.
		version = "v1.2.3"
		commit = "abcdef1"
		date = "2023-01-01T00:00:00Z"

		assert.Equal(t, "v1.2.3", Version())
		assert.Equal(t, "abcdef1", Commit())
		assert.Equal(t, "2023-01-01T00:00:00Z", Date())

		full := Full()
		assert.Contains(t, full, "qumo v1.2.3")
		assert.Contains(t, full, "commit: abcdef1")
		assert.Contains(t, full, "built:  2023-01-01T00:00:00Z")

		assert.Equal(t, "qumo v1.2.3", Short())
	})
}
