package mounts

import (
	"context"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/moby/buildkit/identity"
	"github.com/moby/buildkit/util/grpcerrors"
	"github.com/pkg/errors"
	"google.golang.org/grpc/codes"
)

const (
	// hostCacheMaxName is the longest directory name most filesystems accept.
	hostCacheMaxName = 255

	hostCacheRemovedPrefix = ".removed-"
)

// HostCacheMountInfo describes one host-backed cache mount ID.
type HostCacheMountInfo struct {
	ID string
	// Instances is the number of copies of the cache, across all bases.
	Instances int
	// Size is the disk usage in bytes, or -1 when it wasn't requested.
	Size int64
}

func (h *HostCacheMounts) available() error {
	if h == nil {
		return grpcerrors.WrapCode(errors.New("host cache mounts are not supported by this daemon"), codes.FailedPrecondition)
	}
	if h.unavailable != nil {
		return grpcerrors.WrapCode(h.unavailable, codes.FailedPrecondition)
	}
	return nil
}

// List describes every host-backed ID, sorted by ID. Computing sizes walks
// every file, so it is only done when asked for.
func (h *HostCacheMounts) List(withSize bool) ([]HostCacheMountInfo, error) {
	if err := h.available(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(h.dir)
	if err != nil {
		return nil, err
	}
	var out []HostCacheMountInfo
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		id, err := url.PathUnescape(e.Name())
		if err != nil {
			continue
		}
		d := &hostCacheDir{id: id, path: filepath.Join(h.dir, e.Name())}
		info := HostCacheMountInfo{ID: id, Size: -1}
		bases, err := d.withBases()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		for _, b := range bases {
			insts, err := b.instances()
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
			info.Instances += len(insts)
		}
		if withSize {
			info.Size = diskUsage(d.path)
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// Create makes id host-backed.
func (h *HostCacheMounts) Create(id string) error {
	if err := h.available(); err != nil {
		return err
	}
	nid := normalizeHostCacheID(id)
	if nid == "" {
		return grpcerrors.WrapCode(errors.Errorf("invalid cache mount id %q", id), codes.InvalidArgument)
	}
	name := hostCacheDirName(nid)
	if len(name) > hostCacheMaxName {
		return grpcerrors.WrapCode(errors.Errorf("cache mount id %q is too long", id), codes.InvalidArgument)
	}
	if err := os.Mkdir(filepath.Join(h.dir, name), 0o700); err != nil {
		if errors.Is(err, os.ErrExist) {
			return grpcerrors.WrapCode(errors.Errorf("cache mount %q is already host-backed", nid), codes.AlreadyExists)
		}
		return err
	}
	return nil
}

// Remove deletes id and its cache, after which builds use a snapshot cache
// mount for it. It fails while a build is using the cache.
func (h *HostCacheMounts) Remove(id string) error {
	if err := h.available(); err != nil {
		return err
	}
	d := h.lookup(id)
	if d == nil {
		return grpcerrors.WrapCode(errors.Errorf("cache mount %q is not host-backed", normalizeHostCacheID(id)), codes.NotFound)
	}
	unlock, err := d.lockAll()
	if err != nil {
		return err
	}
	defer unlock()
	// Holding every lock means no build uses the cache or is setting up an
	// instance, and once renamed the ID is no longer host-backed.
	removed := filepath.Join(h.dir, hostCacheRemovedPrefix+identity.NewID())
	if err := os.Rename(d.path, removed); err != nil {
		return err
	}
	go removeAll(removed)
	return nil
}

// Reset empties the host directory behind id, as --no-cache does.
func (h *HostCacheMounts) Reset(ctx context.Context, id string) error {
	if err := h.available(); err != nil {
		return err
	}
	if h.lookup(id) == nil {
		return grpcerrors.WrapCode(errors.Errorf("cache mount %q is not host-backed", normalizeHostCacheID(id)), codes.NotFound)
	}
	return h.Prune(ctx, map[string]bool{id: false})
}

// lockAll takes, without waiting, the create lock and every instance lock of
// d and of each of its bases. It fails if any of them is held.
func (d *hostCacheDir) lockAll() (func(), error) {
	var held []*os.File
	unlock := func() {
		for _, f := range held {
			unlockFile(f)
			f.Close()
		}
	}
	lock := func(p string) error {
		f, err := openLockFile(p)
		if err != nil {
			return err
		}
		locked, err := tryLockFile(f, true)
		if err != nil || !locked {
			f.Close()
			if err == nil {
				err = grpcerrors.WrapCode(errors.Errorf("cache mount %q is in use", d.id), codes.FailedPrecondition)
			}
			return err
		}
		held = append(held, f)
		return nil
	}
	bases, err := d.withBases()
	if err != nil {
		return nil, err
	}
	for _, b := range bases {
		if err := lock(filepath.Join(b.path, hostCacheCreateLock)); err != nil {
			unlock()
			return nil, err
		}
		insts, err := b.instances()
		if err != nil {
			unlock()
			return nil, err
		}
		for _, n := range insts {
			if err := lock(b.instancePath(n) + hostCacheLockSuffix); err != nil {
				unlock()
				return nil, err
			}
		}
	}
	return unlock, nil
}

// cleanupLeftovers finishes removals a restart interrupted and cleans up
// inside every host-backed ID.
func (h *HostCacheMounts) cleanupLeftovers() {
	entries, err := os.ReadDir(h.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		p := filepath.Join(h.dir, e.Name())
		if strings.HasPrefix(e.Name(), hostCacheRemovedPrefix) {
			go removeAll(p)
			continue
		}
		if !strings.HasPrefix(e.Name(), ".") {
			(&hostCacheDir{id: e.Name(), path: p}).cleanupLeftovers()
		}
	}
}

// diskUsage adds up the sizes of the files under p, ignoring files that
// disappear while it walks.
func diskUsage(p string) int64 {
	var size int64
	filepath.WalkDir(p, func(_ string, e fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if fi, err := e.Info(); err == nil && fi.Mode().IsRegular() {
			size += fi.Size()
		}
		return nil
	})
	return size
}
