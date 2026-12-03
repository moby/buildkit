package cache

import (
	"slices"
	"sync"
	"testing"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/moby/sys/user"
)

// sharedMountable hands the same mount slice to every caller and refcounts it,
// the way moby's graphdriver snapshot adapter returns one mount list per
// snapshot.
type sharedMountable struct {
	mu       sync.Mutex
	mounts   []mount.Mount
	refCount int
}

func (m *sharedMountable) Mount() ([]mount.Mount, func() error, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.mounts == nil {
		m.mounts = []mount.Mount{{Source: "/tmp/x", Type: "bind", Options: []string{"rbind"}}}
	}
	m.refCount++
	return m.mounts, func() error {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.refCount--; m.refCount == 0 {
			m.mounts = nil
		}
		return nil
	}, nil
}

func (m *sharedMountable) IdentityMapping() *user.IdentityMapping { return nil }

// readOnlyMounter must not rewrite options in the shared slice: concurrent
// read-only mounts of one ref would otherwise race on it, and a torn slice
// header crashes the daemon in parseMountOptions. Fails with -race on the
// unfixed code; the final assertion also fails without -race.
func TestReadonlyMounterSharedSlice(t *testing.T) {
	shared := &sharedMountable{}
	_, hold, _ := shared.Mount()
	original := shared.mounts

	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			for range 200 {
				mounts, release, err := setReadonly(shared).Mount()
				if err != nil {
					t.Error(err)
					return
				}
				for _, o := range mounts[0].Options {
					_ = o
				}
				release()
			}
		})
	}
	wg.Wait()

	if !slices.Equal(original[0].Options, []string{"rbind"}) {
		t.Errorf("shared mount options modified in place: %v", original[0].Options)
	}
	hold()
}
