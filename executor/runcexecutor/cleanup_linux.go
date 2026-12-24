//go:build linux

package runcexecutor

import (
	"context"
	stderrors "errors"
	"os"
	"path/filepath"
	"syscall"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/moby/buildkit/util/bklog"
	"github.com/moby/sys/mountinfo"
	"github.com/pkg/errors"
)

// unmountRootFS unmounts the step rootfs. If the unmount fails, for example
// with EBUSY because a process outside the container still holds a file open
// on the rootfs, it falls back to a lazy unmount (MNT_DETACH). A lazy unmount
// detaches the mount from the mount namespace immediately, so the rootfs is no
// longer reachable through rootFSPath and the bundle can be removed without
// deleting anything from the mounted filesystem. If the rootfs is still
// mounted afterwards, the error is returned.
func unmountRootFS(ctx context.Context, rootFSPath string) error {
	return unmountRootFSWith(ctx, rootFSPath, mount.Unmount, mountinfo.Mounted)
}

func unmountRootFSWith(ctx context.Context, rootFSPath string, unmount func(string, int) error, mounted func(string) (bool, error)) error {
	uerr := unmount(rootFSPath, 0)
	if uerr == nil {
		return nil
	}

	// Something may still be using the rootfs, for example a process outside
	// the container holding a file open on it. Detach it lazily so it is no
	// longer reachable through rootFSPath.
	derr := unmount(rootFSPath, syscall.MNT_DETACH)

	// Check the actual mount state rather than trusting the unmount results.
	isMounted, merr := mounted(rootFSPath)
	switch {
	case os.IsNotExist(merr):
		// The rootfs directory is already gone, nothing left to unmount.
		return nil
	case merr == nil && !isMounted:
		bklog.G(ctx).WithError(uerr).Warnf("unmount of rootfs %s failed, detached it lazily", rootFSPath)
		return nil
	case merr != nil && derr == nil:
		// The lazy unmount reported success, so assume it was detached.
		bklog.G(ctx).WithError(uerr).WithError(merr).Warnf("unmount of rootfs %s failed and its mount state could not be checked, detached it lazily", rootFSPath)
		return nil
	}
	return errors.Wrapf(stderrors.Join(uerr, derr, merr), "failed to unmount rootfs %s", rootFSPath)
}

// removeBundle removes the executor bundle after the step rootfs has been
// unmounted. Unlike os.RemoveAll, it never recurses into rootFSPath: the
// rootfs directory is removed with os.Remove, which only succeeds if it is an
// empty directory and not a mount point. If the rootfs is still mounted,
// os.Remove fails with EBUSY and the mounted contents, including the step
// snapshot, are left untouched. Other entries in the bundle (such as
// config.json) are not mount targets and are removed recursively.
// See moby/buildkit#7566.
func removeBundle(bundle, rootFSPath string) error {
	entries, err := os.ReadDir(bundle)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	rootFSName := filepath.Base(rootFSPath)
	var errs []error
	for _, ent := range entries {
		p := filepath.Join(bundle, ent.Name())
		if ent.Name() == rootFSName {
			err = os.Remove(p)
		} else {
			err = os.RemoveAll(p)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	if err := os.Remove(bundle); err != nil && !os.IsNotExist(err) {
		errs = append(errs, err)
	}
	return stderrors.Join(errs...)
}
