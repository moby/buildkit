package control

import (
	"context"

	controlapi "github.com/moby/buildkit/api/services/control"
)

func (c *Controller) ListCacheMounts(ctx context.Context, r *controlapi.ListCacheMountsRequest) (*controlapi.ListCacheMountsResponse, error) {
	infos, err := c.opt.HostCacheMounts.List(ctx, r.Size)
	if err != nil {
		return nil, err
	}
	resp := &controlapi.ListCacheMountsResponse{}
	for _, info := range infos {
		resp.CacheMounts = append(resp.CacheMounts, &controlapi.CacheMount{
			ID:        info.ID,
			Instances: int32(info.Instances),
			Size:      info.Size,
		})
	}
	return resp, nil
}

func (c *Controller) CreateCacheMount(ctx context.Context, r *controlapi.CreateCacheMountRequest) (*controlapi.CreateCacheMountResponse, error) {
	if err := c.opt.HostCacheMounts.Create(r.ID); err != nil {
		return nil, err
	}
	return &controlapi.CreateCacheMountResponse{}, nil
}

func (c *Controller) RemoveCacheMount(ctx context.Context, r *controlapi.RemoveCacheMountRequest) (*controlapi.RemoveCacheMountResponse, error) {
	if err := c.opt.HostCacheMounts.Remove(r.ID); err != nil {
		return nil, err
	}
	return &controlapi.RemoveCacheMountResponse{}, nil
}

func (c *Controller) ResetCacheMount(ctx context.Context, r *controlapi.ResetCacheMountRequest) (*controlapi.ResetCacheMountResponse, error) {
	if err := c.opt.HostCacheMounts.Reset(ctx, r.ID); err != nil {
		return nil, err
	}
	return &controlapi.ResetCacheMountResponse{}, nil
}
