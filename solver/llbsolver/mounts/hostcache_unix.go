//go:build !windows

package mounts

import (
	"os"
	"path/filepath"
	"syscall"

	"github.com/pkg/errors"
	"golang.org/x/sys/unix"
)

func hostCacheMountsSupported() error {
	return nil
}

// tryLockFile takes an advisory flock(2) lock without blocking and reports
// whether it was acquired.
func tryLockFile(f *os.File, exclusive bool) (bool, error) {
	how := unix.LOCK_SH
	if exclusive {
		how = unix.LOCK_EX
	}
	for {
		err := unix.Flock(int(f.Fd()), how|unix.LOCK_NB)
		switch {
		case err == nil:
			return true, nil
		case errors.Is(err, unix.EWOULDBLOCK):
			return false, nil
		case errors.Is(err, unix.EINTR):
			continue
		default:
			return false, errors.Wrapf(err, "failed to lock %s", f.Name())
		}
	}
}

func unlockFile(f *os.File) error {
	return unix.Flock(int(f.Fd()), unix.LOCK_UN)
}

func fileOwnerAndMode(fi os.FileInfo) (uid, gid int, mode uint32, _ error) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, 0, errors.Errorf("unsupported file info %T", fi.Sys())
	}
	return int(st.Uid), int(st.Gid), uint32(st.Mode) & 0o7777, nil
}

// checkTrustedAncestors makes sure only root and the daemon's user can rename or
// replace a directory above dir. Anyone else who could would be able to swap
// dir for a directory of their own after startup and read what builds write.
// A parent writable by others is fine with the sticky bit, which keeps them
// from renaming entries they don't own.
func checkTrustedAncestors(dir string) error {
	euid := os.Geteuid()
	unmapped := unmappedUID()
	for p := filepath.Dir(dir); ; p = filepath.Dir(p) {
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			return errors.Errorf("unsupported file info %T", fi.Sys())
		}
		if owner := int(st.Uid); owner != 0 && owner != euid && owner != unmapped {
			return errors.Errorf("%s is owned by uid %d: every parent directory must be owned by root or by the user buildkitd runs as", p, owner)
		}
		if uint32(st.Mode)&0o022 != 0 && uint32(st.Mode)&unix.S_ISVTX == 0 {
			return errors.Errorf("%s is writable by group or others without the sticky bit: every parent directory must be writable only by its owner", p)
		}
		if p == filepath.Dir(p) {
			return nil
		}
	}
}

func applyOwnerAndMode(p string, uid, gid int, mode uint32) error {
	if err := os.Lchown(p, uid, gid); err != nil {
		return err
	}
	// Chmod after chown: chown clears setuid/setgid bits.
	return unix.Chmod(p, mode)
}

type fileKey struct {
	dev, ino uint64
}

// fileUsage returns the inode of fi and the space allocated to it, which is
// what a sparse file or one with several links really takes on disk.
func fileUsage(fi os.FileInfo) (fileKey, int64, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fileKey{}, 0, false
	}
	return fileKey{dev: uint64(st.Dev), ino: uint64(st.Ino)}, int64(st.Blocks) * 512, true
}
