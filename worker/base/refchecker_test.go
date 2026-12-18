package base

import (
	"testing"

	"github.com/moby/buildkit/cache"
	digest "github.com/opencontainers/go-digest"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
)

func TestCombineRefCheckers(t *testing.T) {
	byKey := keyRefChecker("image-record")
	bySnapshot := snapshotRefChecker("container-snapshot")

	t.Run("nil", func(t *testing.T) {
		fn := combineRefCheckers(nil, bySnapshot.fn(), nil)
		require.NotNil(t, fn)
		c, err := fn()
		require.NoError(t, err)
		require.True(t, c.Exists("", nil, "container-snapshot"))
		require.False(t, c.Exists("image-record", nil, ""))

		require.Nil(t, combineRefCheckers(nil, nil))
	})

	t.Run("either", func(t *testing.T) {
		c, err := combineRefCheckers(byKey.fn(), bySnapshot.fn())()
		require.NoError(t, err)
		require.True(t, c.Exists("image-record", nil, ""))
		require.True(t, c.Exists("other", nil, "container-snapshot"))
		require.False(t, c.Exists("other", nil, "other"))
	})

	t.Run("error", func(t *testing.T) {
		failing := func() (cache.ExternalRefChecker, error) {
			return nil, errors.New("checker failed")
		}
		_, err := combineRefCheckers(byKey.fn(), failing)()
		require.ErrorContains(t, err, "checker failed")
	})
}

// keyRefChecker reports the cache record with the given ID.
type keyRefChecker string

func (c keyRefChecker) Exists(key string, _ []digest.Digest, _ string) bool {
	return key == string(c)
}

func (c keyRefChecker) fn() cache.ExternalRefCheckerFunc {
	return func() (cache.ExternalRefChecker, error) { return c, nil }
}

// snapshotRefChecker reports the cache records with the given snapshot.
type snapshotRefChecker string

func (c snapshotRefChecker) Exists(_ string, _ []digest.Digest, snapshotID string) bool {
	return snapshotID == string(c)
}

func (c snapshotRefChecker) fn() cache.ExternalRefCheckerFunc {
	return func() (cache.ExternalRefChecker, error) { return c, nil }
}
