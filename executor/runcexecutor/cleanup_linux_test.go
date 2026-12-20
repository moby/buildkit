//go:build linux

package runcexecutor

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/moby/sys/mountinfo"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// overlayBundle creates a bundle whose rootfs is an overlay mount with lower
// entries bin/ and etc/, mirroring a step rootfs backed by a snapshot upper
// dir. It returns the bundle, the rootfs path and the upper dir.
func overlayBundle(t *testing.T) (bundle, rootFSPath, upper string) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("requires root to mount overlayfs")
	}
	base := t.TempDir()
	lower := filepath.Join(base, "lower")
	upper = filepath.Join(base, "upper")
	work := filepath.Join(base, "work")
	bundle = filepath.Join(base, "bundle")
	rootFSPath = filepath.Join(bundle, "rootfs")
	for _, d := range []string{filepath.Join(lower, "bin"), filepath.Join(lower, "etc"), upper, work, rootFSPath} {
		require.NoError(t, os.MkdirAll(d, 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(lower, "bin", "sh"), []byte("sh"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(bundle, "config.json"), []byte("{}"), 0o600))
	require.NoError(t, unix.Mount("overlay", rootFSPath, "overlay", 0, "lowerdir="+lower+",upperdir="+upper+",workdir="+work))
	t.Cleanup(func() {
		unix.Unmount(rootFSPath, unix.MNT_DETACH)
	})
	return bundle, rootFSPath, upper
}

// holdRootFS opens a file on the rootfs and keeps it open in a child process
// until release is called, so that a non-lazy unmount fails with EBUSY.
func holdRootFS(t *testing.T, rootFSPath string) (release func()) {
	t.Helper()
	cmd := exec.Command("sleep", "300")
	f, err := os.Open(filepath.Join(rootFSPath, "bin", "sh"))
	require.NoError(t, err)
	cmd.Stdin = f
	require.NoError(t, cmd.Start())
	f.Close()
	released := false
	release = func() {
		if !released {
			released = true
			cmd.Process.Kill()
			cmd.Wait()
		}
	}
	t.Cleanup(release)
	return release
}

func isMountPoint(t *testing.T, p string) bool {
	t.Helper()
	m, err := mountinfo.Mounted(p)
	require.NoError(t, err)
	return m
}

func upperEntries(t *testing.T, upper string) map[string]os.FileMode {
	t.Helper()
	ents, err := os.ReadDir(upper)
	require.NoError(t, err)
	out := map[string]os.FileMode{}
	for _, e := range ents {
		info, err := e.Info()
		require.NoError(t, err)
		out[e.Name()] = info.Mode()
	}
	return out
}

// TestCleanupBusyRootFSDetachesLazily is the fixed cleanup sequence when the
// rootfs is busy: the lazy unmount detaches it, the bundle is removed, and the
// snapshot upper dir is not modified.
func TestCleanupBusyRootFSDetachesLazily(t *testing.T) {
	bundle, rootFSPath, upper := overlayBundle(t)
	holdRootFS(t, rootFSPath)

	require.ErrorIs(t, mount.Unmount(rootFSPath, 0), unix.EBUSY, "precondition: rootfs must be busy")

	require.NoError(t, unmountRootFS(context.Background(), rootFSPath))
	require.False(t, isMountPoint(t, rootFSPath))
	require.NoError(t, removeBundle(bundle, rootFSPath))
	_, err := os.Stat(bundle)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Empty(t, upperEntries(t, upper), "snapshot upper dir must not be modified")
}

// TestRemoveBundleDoesNotRecurseIntoMountedRootFS covers the case where the
// rootfs cannot be unmounted at all: removeBundle must not delete through it.
func TestRemoveBundleDoesNotRecurseIntoMountedRootFS(t *testing.T) {
	bundle, rootFSPath, upper := overlayBundle(t)
	holdRootFS(t, rootFSPath)
	require.ErrorIs(t, mount.Unmount(rootFSPath, 0), unix.EBUSY)

	err := removeBundle(bundle, rootFSPath)
	require.ErrorIs(t, err, syscall.EBUSY)
	require.True(t, isMountPoint(t, rootFSPath))
	require.Empty(t, upperEntries(t, upper), "snapshot upper dir must not be modified")
	_, err = os.Stat(filepath.Join(rootFSPath, "bin", "sh"))
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(bundle, "config.json"))
	require.ErrorIs(t, err, os.ErrNotExist, "other bundle entries are still cleaned up")
}

// TestCleanupNormalUnmount removes the bundle completely after a normal
// unmount, as os.RemoveAll did before.
func TestCleanupNormalUnmount(t *testing.T) {
	bundle, rootFSPath, upper := overlayBundle(t)

	require.NoError(t, unmountRootFS(context.Background(), rootFSPath))
	require.False(t, isMountPoint(t, rootFSPath))
	require.NoError(t, removeBundle(bundle, rootFSPath))
	_, err := os.Stat(bundle)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Empty(t, upperEntries(t, upper))
}

// TestRemoveBundleUnmountedRootFS covers cleanup paths where the rootfs was
// never mounted (for example mount.All failed) and where the bundle is gone.
func TestRemoveBundleUnmountedRootFS(t *testing.T) {
	bundle := filepath.Join(t.TempDir(), "bundle")
	rootFSPath := filepath.Join(bundle, "rootfs")
	require.NoError(t, os.MkdirAll(rootFSPath, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(bundle, "config.json"), []byte("{}"), 0o600))
	require.NoError(t, removeBundle(bundle, rootFSPath))
	_, err := os.Stat(bundle)
	require.ErrorIs(t, err, os.ErrNotExist)

	// No rootfs directory at all.
	require.NoError(t, os.MkdirAll(bundle, 0o700))
	require.NoError(t, removeBundle(bundle, rootFSPath))
	_, err = os.Stat(bundle)
	require.ErrorIs(t, err, os.ErrNotExist)

	// Bundle already removed.
	require.NoError(t, removeBundle(bundle, rootFSPath))
}

func TestUnmountRootFSWith(t *testing.T) {
	ctx := context.Background()
	ebusy := &os.PathError{Op: "unmount", Path: "rootfs", Err: unix.EBUSY}

	t.Run("success", func(t *testing.T) {
		calls := 0
		err := unmountRootFSWith(ctx, "rootfs", func(_ string, flags int) error {
			calls++
			require.Equal(t, 0, flags)
			return nil
		}, func(string) (bool, error) { t.Fatal("mount check not needed"); return false, nil })
		require.NoError(t, err)
		require.Equal(t, 1, calls)
	})

	t.Run("busy then lazy detach", func(t *testing.T) {
		var flagsSeen []int
		err := unmountRootFSWith(ctx, "rootfs", func(_ string, flags int) error {
			flagsSeen = append(flagsSeen, flags)
			if flags == 0 {
				return ebusy
			}
			return nil
		}, func(string) (bool, error) { return false, nil })
		require.NoError(t, err)
		require.Equal(t, []int{0, syscall.MNT_DETACH}, flagsSeen)
	})

	t.Run("still mounted after lazy detach", func(t *testing.T) {
		err := unmountRootFSWith(ctx, "rootfs", func(string, int) error {
			return ebusy
		}, func(string) (bool, error) { return true, nil })
		require.ErrorIs(t, err, unix.EBUSY)
	})

	t.Run("lazy detach reports success but still mounted", func(t *testing.T) {
		err := unmountRootFSWith(ctx, "rootfs", func(_ string, flags int) error {
			if flags == 0 {
				return ebusy
			}
			return nil
		}, func(string) (bool, error) { return true, nil })
		require.ErrorIs(t, err, unix.EBUSY)
	})

	t.Run("mount check fails and lazy detach fails", func(t *testing.T) {
		err := unmountRootFSWith(ctx, "rootfs", func(string, int) error {
			return ebusy
		}, func(string) (bool, error) { return false, os.ErrPermission })
		require.ErrorIs(t, err, unix.EBUSY)
	})

	t.Run("rootfs already gone", func(t *testing.T) {
		err := unmountRootFSWith(ctx, "rootfs", func(string, int) error {
			return &os.PathError{Op: "unmount", Path: "rootfs", Err: unix.ENOENT}
		}, func(string) (bool, error) { return false, os.ErrNotExist })
		require.NoError(t, err)
	})
}
