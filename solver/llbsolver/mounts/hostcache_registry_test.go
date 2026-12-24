//go:build !windows

package mounts

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/moby/buildkit/solver/pb"
	"github.com/moby/buildkit/util/grpcerrors"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
)

func TestHostCacheRegistryCreate(t *testing.T) {
	h := newTestRegistry(t, privateTempDir(t))
	require.Nil(t, lookupDir(t, h, "gocache"))
	require.NoError(t, h.Create("gocache"))
	require.NotNil(t, lookupDir(t, h, "/gocache"), "the Dockerfile frontend's form of the ID is host-backed")

	require.Equal(t, codes.AlreadyExists, grpcerrors.Code(h.Create("/gocache")))
	require.Equal(t, codes.InvalidArgument, grpcerrors.Code(h.Create("/")))
	long := make([]byte, hostCacheMaxName+1)
	for i := range long {
		long[i] = 'a'
	}
	require.Equal(t, codes.InvalidArgument, grpcerrors.Code(h.Create(string(long))))

	// A second daemon sharing the directory sees the same IDs.
	other := NewHostCacheMounts(h.dir)
	require.NotNil(t, lookupDir(t, other, "gocache"))
}

func TestHostCacheRegistryList(t *testing.T) {
	h := newTestRegistry(t, privateTempDir(t), "b", "a")
	l, err := lookupDir(t, h, "a").acquire(t.Context(), pb.CacheSharingOpt_SHARED, nil)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(l.dir, "f"), make([]byte, 1000), 0o644))
	require.NoError(t, l.release())
	// Internal entries of the directory are not IDs.
	require.NoError(t, os.Mkdir(filepath.Join(h.dir, hostCacheRemovedPrefix+"x"), 0o700))

	infos, err := h.List(t.Context(), false)
	require.NoError(t, err)
	require.Len(t, infos, 2)
	require.Equal(t, "a", infos[0].ID)
	require.Equal(t, 1, infos[0].Instances)
	require.EqualValues(t, -1, infos[0].Size)
	require.Equal(t, "b", infos[1].ID)
	require.Equal(t, 0, infos[1].Instances)

	infos, err = h.List(t.Context(), true)
	require.NoError(t, err)
	require.GreaterOrEqual(t, infos[0].Size, int64(1000))
}

func TestHostCacheRegistryRemove(t *testing.T) {
	h := newTestRegistry(t, privateTempDir(t), "c")
	require.Equal(t, codes.NotFound, grpcerrors.Code(h.Remove("missing")))

	d := lookupDir(t, h, "c")
	l, err := d.acquire(t.Context(), pb.CacheSharingOpt_SHARED, nil)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(l.dir, "f"), nil, 0o644))

	require.Equal(t, codes.FailedPrecondition, grpcerrors.Code(h.Remove("c")), "a build is using it")
	require.NotNil(t, lookupDir(t, h, "c"))
	require.FileExists(t, filepath.Join(l.dir, "f"))
	require.NoError(t, l.release())

	require.NoError(t, h.Remove("c"))
	require.Nil(t, lookupDir(t, h, "c"))
	require.NoDirExists(t, d.path)
	require.Eventually(t, func() bool {
		entries, err := os.ReadDir(h.dir)
		return err == nil && len(entries) == 0
	}, 5*time.Second, 20*time.Millisecond, "the removed directory is deleted")

	// Creating it again starts empty.
	require.NoError(t, h.Create("c"))
	l, err = lookupDir(t, h, "c").acquire(t.Context(), pb.CacheSharingOpt_SHARED, nil)
	require.NoError(t, err)
	require.NoFileExists(t, filepath.Join(l.dir, "f"))
	require.NoError(t, l.release())
}

func TestHostCacheRegistryRemoveWhileCreating(t *testing.T) {
	h := newTestRegistry(t, privateTempDir(t), "c")
	d := lookupDir(t, h, "c")
	cf, err := openLockFile(filepath.Join(d.path, hostCacheCreateLock))
	require.NoError(t, err)
	defer cf.Close()
	locked, err := tryLockFile(cf, true)
	require.NoError(t, err)
	require.True(t, locked)
	require.Equal(t, codes.FailedPrecondition, grpcerrors.Code(h.Remove("c")), "an instance is being created")
	require.NoError(t, unlockFile(cf))
	require.NoError(t, h.Remove("c"))
}

func TestHostCacheRegistryStartupFinishesRemovals(t *testing.T) {
	dir := privateTempDir(t)
	removed := filepath.Join(dir, hostCacheRemovedPrefix+"interrupted")
	require.NoError(t, os.MkdirAll(filepath.Join(removed, "0"), 0o700))
	newTestRegistry(t, dir)
	require.Eventually(t, func() bool {
		_, err := os.Stat(removed)
		return os.IsNotExist(err)
	}, 5*time.Second, 20*time.Millisecond)
}

func TestHostCacheRegistryReset(t *testing.T) {
	h := newTestRegistry(t, privateTempDir(t), "c")
	l, err := lookupDir(t, h, "c").acquire(t.Context(), pb.CacheSharingOpt_SHARED, nil)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(l.dir, "f"), nil, 0o644))
	require.NoError(t, l.release())

	require.NoError(t, h.Reset(t.Context(), "/c"))
	l, err = lookupDir(t, h, "c").acquire(t.Context(), pb.CacheSharingOpt_SHARED, nil)
	require.NoError(t, err)
	require.NoFileExists(t, filepath.Join(l.dir, "f"))
	require.NoError(t, l.release())

	require.Equal(t, codes.NotFound, grpcerrors.Code(h.Reset(t.Context(), "missing")))
}

func TestHostCacheRegistryRemoveWhileAcquiring(t *testing.T) {
	h := newTestRegistry(t, privateTempDir(t), "c")
	d := lookupDir(t, h, "c")
	// A build holds the ID lock while it adds a base or picks an instance.
	unlock, err := lockPath(t.Context(), filepath.Join(d.path, hostCacheIDLock), false, hostCacheRetryInterval)
	require.NoError(t, err)
	require.Equal(t, codes.FailedPrecondition, grpcerrors.Code(h.Remove("c")))
	unlock()
	require.NoError(t, h.Remove("c"))
}

func TestHostCacheRegistryListHonorsContext(t *testing.T) {
	h := newTestRegistry(t, privateTempDir(t), "a", "b")
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(errors.New("stop"))
	_, err := h.List(ctx, true)
	require.ErrorContains(t, err, "stop")
}
