//go:build !windows

package mounts

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/moby/buildkit/solver/pb"
	"github.com/moby/buildkit/util/grpcerrors"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
)

func TestHostCacheRegistryCreate(t *testing.T) {
	h := newTestRegistry(t, privateTempDir(t))
	require.Nil(t, h.lookup("gocache"))
	require.NoError(t, h.Create("gocache"))
	require.NotNil(t, h.lookup("/gocache"), "the Dockerfile frontend's form of the ID is host-backed")

	require.Equal(t, codes.AlreadyExists, grpcerrors.Code(h.Create("/gocache")))
	require.Equal(t, codes.InvalidArgument, grpcerrors.Code(h.Create("/")))
	long := make([]byte, hostCacheMaxName+1)
	for i := range long {
		long[i] = 'a'
	}
	require.Equal(t, codes.InvalidArgument, grpcerrors.Code(h.Create(string(long))))

	// A second daemon sharing the directory sees the same IDs.
	other := NewHostCacheMounts(h.dir)
	require.NotNil(t, other.lookup("gocache"))
}

func TestHostCacheRegistryList(t *testing.T) {
	h := newTestRegistry(t, privateTempDir(t), "b", "a")
	l, err := h.lookup("a").acquire(t.Context(), pb.CacheSharingOpt_SHARED, nil)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(l.dir, "f"), make([]byte, 1000), 0o644))
	require.NoError(t, l.release())
	// Internal entries of the directory are not IDs.
	require.NoError(t, os.Mkdir(filepath.Join(h.dir, hostCacheRemovedPrefix+"x"), 0o700))

	infos, err := h.List(false)
	require.NoError(t, err)
	require.Len(t, infos, 2)
	require.Equal(t, "a", infos[0].ID)
	require.Equal(t, 1, infos[0].Instances)
	require.EqualValues(t, -1, infos[0].Size)
	require.Equal(t, "b", infos[1].ID)
	require.Equal(t, 0, infos[1].Instances)

	infos, err = h.List(true)
	require.NoError(t, err)
	require.GreaterOrEqual(t, infos[0].Size, int64(1000))
}

func TestHostCacheRegistryRemove(t *testing.T) {
	h := newTestRegistry(t, privateTempDir(t), "c")
	require.Equal(t, codes.NotFound, grpcerrors.Code(h.Remove("missing")))

	d := h.lookup("c")
	l, err := d.acquire(t.Context(), pb.CacheSharingOpt_SHARED, nil)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(l.dir, "f"), nil, 0o644))

	require.Equal(t, codes.FailedPrecondition, grpcerrors.Code(h.Remove("c")), "a build is using it")
	require.NotNil(t, h.lookup("c"))
	require.FileExists(t, filepath.Join(l.dir, "f"))
	require.NoError(t, l.release())

	require.NoError(t, h.Remove("c"))
	require.Nil(t, h.lookup("c"))
	require.NoDirExists(t, d.path)
	require.Eventually(t, func() bool {
		entries, err := os.ReadDir(h.dir)
		return err == nil && len(entries) == 0
	}, 5*time.Second, 20*time.Millisecond, "the removed directory is deleted")

	// Creating it again starts empty.
	require.NoError(t, h.Create("c"))
	l, err = h.lookup("c").acquire(t.Context(), pb.CacheSharingOpt_SHARED, nil)
	require.NoError(t, err)
	require.NoFileExists(t, filepath.Join(l.dir, "f"))
	require.NoError(t, l.release())
}

func TestHostCacheRegistryRemoveWhileCreating(t *testing.T) {
	h := newTestRegistry(t, privateTempDir(t), "c")
	d := h.lookup("c")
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
	l, err := h.lookup("c").acquire(t.Context(), pb.CacheSharingOpt_SHARED, nil)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(l.dir, "f"), nil, 0o644))
	require.NoError(t, l.release())

	require.NoError(t, h.Reset(t.Context(), "/c"))
	l, err = h.lookup("c").acquire(t.Context(), pb.CacheSharingOpt_SHARED, nil)
	require.NoError(t, err)
	require.NoFileExists(t, filepath.Join(l.dir, "f"))
	require.NoError(t, l.release())

	require.Equal(t, codes.NotFound, grpcerrors.Code(h.Reset(t.Context(), "missing")))
}
