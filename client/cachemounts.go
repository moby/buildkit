package client

import (
	"context"

	controlapi "github.com/moby/buildkit/api/services/control"
	"github.com/pkg/errors"
)

// CacheMount is a cache mount ID whose contents the daemon keeps in a
// directory on its host instead of the snapshotter.
type CacheMount struct {
	ID string `json:"id"`
	// Instances is the number of copies of the cache: builds that can't use
	// the existing copy because of their sharing mode, or that start from a
	// different base, get their own.
	Instances int `json:"instances"`
	// Size is the disk usage in bytes, or -1 when it was not requested.
	Size int64 `json:"size"`
}

// ListCacheMounts lists the host-backed cache mount IDs. Computing sizes reads
// every file of every cache, so it is only done when withSize is set.
func (c *Client) ListCacheMounts(ctx context.Context, withSize bool) ([]*CacheMount, error) {
	resp, err := c.ControlClient().ListCacheMounts(ctx, &controlapi.ListCacheMountsRequest{Size: withSize})
	if err != nil {
		return nil, errors.Wrap(err, "failed to list cache mounts")
	}
	out := make([]*CacheMount, 0, len(resp.CacheMounts))
	for _, m := range resp.CacheMounts {
		out = append(out, &CacheMount{ID: m.ID, Instances: int(m.Instances), Size: m.Size})
	}
	return out, nil
}

// CreateCacheMount makes the cache mount id host-backed: from then on, builds
// on this daemon keep its contents on the host.
func (c *Client) CreateCacheMount(ctx context.Context, id string) error {
	if _, err := c.ControlClient().CreateCacheMount(ctx, &controlapi.CreateCacheMountRequest{ID: id}); err != nil {
		return errors.Wrapf(err, "failed to create cache mount %q", id)
	}
	return nil
}

// RemoveCacheMount deletes the cache mount id and its contents; later builds
// use a regular cache mount for it. It fails while a build uses the cache.
func (c *Client) RemoveCacheMount(ctx context.Context, id string) error {
	if _, err := c.ControlClient().RemoveCacheMount(ctx, &controlapi.RemoveCacheMountRequest{ID: id}); err != nil {
		return errors.Wrapf(err, "failed to remove cache mount %q", id)
	}
	return nil
}

// ResetCacheMount empties the cache mount id, as building with --no-cache
// does.
func (c *Client) ResetCacheMount(ctx context.Context, id string) error {
	if _, err := c.ControlClient().ResetCacheMount(ctx, &controlapi.ResetCacheMountRequest{ID: id}); err != nil {
		return errors.Wrapf(err, "failed to reset cache mount %q", id)
	}
	return nil
}
