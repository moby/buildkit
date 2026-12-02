package cache

import (
	"sync"
	"testing"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/moby/sys/user"
	"github.com/stretchr/testify/require"
)

// sharedMountable returns the same mount slice on every call, the way Docker's
// graphdriver snapshotter hands one refcounted mount list to all callers.
type sharedMountable struct {
	mounts []mount.Mount
}

func (m *sharedMountable) Mount() ([]mount.Mount, func() error, error) {
	return m.mounts, func() error { return nil }, nil
}

func (m *sharedMountable) IdentityMapping() *user.IdentityMapping {
	return nil
}

func sharedMounts() []mount.Mount {
	return []mount.Mount{
		{
			Type:    "overlay",
			Source:  "overlay",
			Options: []string{"lowerdir=/lower", "upperdir=/upper", "workdir=/work"},
		},
		{
			Type:    "bind",
			Source:  "/src",
			Options: []string{"rbind", "rw"},
		},
	}
}

func TestReadOnlyMounterDoesNotWriteIntoTheCallerSlice(t *testing.T) {
	shared := sharedMounts()
	m := &readOnlyMounter{&sharedMountable{mounts: shared}}

	mounts, release, err := m.Mount()
	require.NoError(t, err)
	require.NoError(t, release())

	require.Equal(t, sharedMounts(), shared)
	require.Equal(t, []string{"lowerdir=/upper:/lower"}, mounts[0].Options)
	require.Equal(t, []string{"rbind", "ro"}, mounts[1].Options)
}

func TestReadOnlyMounterReturnsIndependentMountsPerCall(t *testing.T) {
	shared := sharedMounts()
	m := &readOnlyMounter{&sharedMountable{mounts: shared}}

	first, _, err := m.Mount()
	require.NoError(t, err)
	second, _, err := m.Mount()
	require.NoError(t, err)

	first[1].Options[0] = "changed"
	require.Equal(t, []string{"rbind", "ro"}, second[1].Options)
	require.Equal(t, sharedMounts(), shared)
}

// Mounts of one reference can run concurrently (parallel builds sharing a
// context); run with -race to catch options written into the shared slice.
func TestReadOnlyMounterConcurrentMounts(t *testing.T) {
	m := &readOnlyMounter{&sharedMountable{mounts: sharedMounts()}}

	const callers = 8
	var wg sync.WaitGroup
	mounts := make([][]mount.Mount, callers)
	errs := make([]error, callers)
	for i := range mounts {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			result, release, err := m.Mount()
			if err != nil {
				errs[i] = err
				return
			}
			defer release()
			mounts[i] = result
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		require.NoError(t, err, "caller %d", i)
		require.NotEmpty(t, mounts[i], "caller %d", i)
		for _, mnt := range mounts[i] {
			require.NotEmpty(t, mnt.Options, "caller %d", i)
		}
	}
}
