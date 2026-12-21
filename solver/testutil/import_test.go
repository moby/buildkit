package testutil

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/moby/buildkit/identity"
	"github.com/moby/buildkit/solver"
	digest "github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

type gatedImport struct {
	solver.CacheManager
	seen  chan struct{}
	ready chan struct{}
	once  sync.Once
}

func (c *gatedImport) Ready() <-chan struct{} {
	c.once.Do(func() { close(c.seen) })
	return c.ready
}

func (c *gatedImport) Query(keys []solver.CacheKeyWithSelector, input solver.Index, dgst digest.Digest, output solver.Index) ([]*solver.CacheKey, error) {
	<-c.Ready()
	return c.CacheManager.Query(keys, input, dgst, output)
}

type importVertex struct {
	*vertex
	imports []solver.CacheManager
}

func (v *importVertex) Options() solver.VertexOptions {
	return solver.VertexOptions{CacheSources: v.imports}
}

type missingRecord struct {
	solver.CacheResultStorage
}

func (r missingRecord) Exists(context.Context, string) bool { return false }

type missingOnLoad struct {
	solver.CacheResultStorage
	attempted chan struct{}
}

func (r *missingOnLoad) Load(context.Context, solver.CacheResult) (solver.Result, error) {
	close(r.attempted)
	return nil, solver.ErrNotFound
}

func TestPendingCacheImports(t *testing.T) {
	ctx, cancel := context.WithTimeoutCause(t.Context(), 10*time.Second, context.DeadlineExceeded)
	defer cancel()
	newSolver := func(cache solver.CacheManager) *solver.Solver {
		s := solver.NewSolver(solver.SolverOpt{DefaultCache: cache, ResolveOpFunc: testOpResolver})
		t.Cleanup(s.Close)
		return s
	}
	build := func(ctx context.Context, s *solver.Solver, e solver.Edge) (string, error) {
		j, err := s.NewJob(identity.NewID())
		if err != nil {
			return "", err
		}
		defer j.Discard()
		res, err := j.Build(ctx, e)
		if err != nil {
			return "", err
		}
		defer res.Release(context.WithoutCancel(ctx))
		return unwrap(res), nil
	}
	root := func(key string) solver.Edge { return solver.Edge{Vertex: vtx(vtxOpt{cacheKeySeed: key, value: key})} }
	graph := func(value string, sources ...solver.CacheManager) solver.Edge {
		return solver.Edge{Vertex: &importVertex{vtx(vtxOpt{cacheKeySeed: "op", inputs: []solver.Edge{root("input")}, value: value}), sources}}
	}
	seed := func(s *solver.Solver, e solver.Edge) string {
		v, err := build(ctx, s, e)
		require.NoError(t, err)
		return v
	}
	gate := func() *gatedImport {
		c := &gatedImport{CacheManager: solver.NewInMemoryCacheManager(), ready: make(chan struct{}), seen: make(chan struct{})}
		t.Cleanup(func() {
			select {
			case <-c.ready:
			default:
				close(c.ready)
			}
		})
		return c
	}
	wait := func(ch <-chan struct{}) {
		select {
		case <-ch:
		case <-ctx.Done():
			t.Fatal(context.Cause(ctx))
		}
	}
	type answer struct {
		value string
		err   error
	}
	async := func(ctx context.Context, s *solver.Solver, e solver.Edge) <-chan answer {
		done := make(chan answer, 1)
		go func() { v, err := build(ctx, s, e); done <- answer{v, err} }()
		return done
	}
	check := func(done <-chan answer, want string) {
		select {
		case a := <-done:
			require.NoError(t, a.err)
			require.Equal(t, want, a.value)
		case <-ctx.Done():
			t.Fatal(context.Cause(ctx))
		}
	}

	local := newSolver(solver.NewInMemoryCacheManager())
	require.Equal(t, "local", seed(local, graph("local")))
	older, newer := gate(), gate()
	require.Equal(t, "older", seed(newSolver(older.CacheManager), graph("older")))
	require.Equal(t, "newer", seed(newSolver(newer.CacheManager), graph("newer")))

	// A pending import must not delay a loadable local result.
	check(async(ctx, local, graph("executed", newer)), "local")
	wait(newer.seen)

	// With only the input cached locally, wait for both sources without blocking other jobs.
	partial := newSolver(solver.NewInMemoryCacheManager())
	seed(partial, root("input"))
	done := async(ctx, partial, graph("executed", older, newer))
	wait(older.seen)
	check(async(ctx, partial, root("independent")), "independent")
	close(older.ready)
	close(newer.ready)
	check(done, "newer")
	// Already resolved imports retain timestamp ordering.
	check(async(ctx, local, graph("executed", older, newer)), "newer")

	missing := &missingOnLoad{solver.NewInMemoryResultStorage(), make(chan struct{})}
	stale := newSolver(solver.NewCacheManager(ctx, "stale", solver.NewInMemoryCacheStorage(), missing))
	seed(stale, graph("stale"))
	fallback := gate()
	seed(newSolver(fallback.CacheManager), graph("fallback"))
	done = async(ctx, stale, graph("executed", fallback))
	wait(missing.attempted)
	close(fallback.ready)
	check(done, "fallback")

	// A root can have a matching key but no usable local record.
	empty := newSolver(solver.NewCacheManager(ctx, "empty", solver.NewInMemoryCacheStorage(), missingRecord{solver.NewInMemoryResultStorage()}))
	seed(empty, root("root"))
	remote := gate()
	seed(newSolver(remote.CacheManager), solver.Edge{Vertex: vtx(vtxOpt{cacheKeySeed: "root", value: "remote"})})
	done = async(ctx, empty, solver.Edge{Vertex: vtx(vtxOpt{cacheKeySeed: "root", value: "executed", cacheSource: remote})})
	wait(remote.seen)
	close(remote.ready)
	check(done, "remote")

	blocked := gate()
	jobCtx, stop := context.WithCancelCause(ctx)
	defer stop(context.Canceled)
	done = async(jobCtx, local, solver.Edge{Vertex: vtx(vtxOpt{cacheKeySeed: "cold", cacheSource: blocked})})
	wait(blocked.seen)
	stop(context.Canceled)
	select {
	case a := <-done:
		require.ErrorIs(t, a.err, context.Canceled)
	case <-ctx.Done():
		t.Fatal(context.Cause(ctx))
	}
}
