package solver

import (
	"context"
	"testing"
	"time"

	"github.com/moby/buildkit/client"
	"github.com/moby/buildkit/session"
	digest "github.com/opencontainers/go-digest"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
)

// TestSkippedAfterCanceledCacheKey checks that a vertex whose cache key
// failed for one input keeps its never-run inputs skipped when that failure
// cancels the cache key computation of another input.
func TestSkippedAfterCanceledCacheKey(t *testing.T) {
	ctx := t.Context()
	l := NewSolver(SolverOpt{
		ResolveOpFunc: testOpResolver,
		DefaultCache:  NewInMemoryCacheManager(),
	})
	defer l.Close()

	j, err := l.NewJob(t.Name())
	require.NoError(t, err)
	defer j.Discard()

	ch := make(chan *client.SolveStatus)
	vtxs := map[string]client.Vertex{}
	done := make(chan error, 1)
	go func() {
		done <- j.Status(ctx, ch)
	}()
	statusDone := make(chan struct{})
	go func() {
		defer close(statusDone)
		for s := range ch {
			for _, v := range s.Vertexes {
				vtxs[v.Name] = *v
			}
		}
	}()

	started := make(chan struct{})
	var canceled bool
	g := Edge{
		Vertex: vtx(vtxOpt{
			name: "failed",
			inputs: []Edge{
				{Vertex: vtx(vtxOpt{
					name:   "never run",
					inputs: []Edge{{Vertex: &vertexBlock{vtx(vtxOpt{name: "running"})}}},
				})},
				{Vertex: vtxConst(1, vtxOpt{})},
				{Vertex: vtxConst(2, vtxOpt{})},
			},
			slowCacheCompute: map[int]ResultBasedCacheFunc{
				1: func(ctx context.Context, _ Result, _ session.Group) (digest.Digest, error) {
					select {
					case <-started:
					case <-time.After(5 * time.Second):
						return "", errors.New("other input not started")
					case <-ctx.Done():
						return "", context.Cause(ctx)
					}
					return "", errors.New("cache key failed")
				},
				2: func(ctx context.Context, _ Result, _ session.Group) (digest.Digest, error) {
					close(started)
					<-ctx.Done()
					canceled = true
					return "", context.Cause(ctx)
				},
			},
		}),
	}
	_, err = j.Build(ctx, g)
	require.ErrorContains(t, err, "cache key failed")
	j.CloseProgress()
	require.NoError(t, <-done)
	<-statusDone
	require.True(t, canceled, "cache key computation of the other input was not canceled")

	require.Contains(t, vtxs, "failed")
	require.Contains(t, vtxs["failed"].Error, "cache key failed")
	require.Contains(t, vtxs, "never run")
	v := vtxs["never run"]
	require.True(t, v.Skipped, "not reported as skipped: %+v", v)
	require.True(t, v.Cached, "skipped vertex not reported as cached: %+v", v)
}

// TestEncoreNotRunOrder checks that an input that never ran is reported the
// same way whichever path to it is walked first: cached when one path goes
// through a vertex merged into a vertex that completed, skipped otherwise.
func TestEncoreNotRunOrder(t *testing.T) {
	shared := digest.FromString("shared")
	merged := digest.FromString("merged")
	target := digest.FromString("target")
	failed := digest.FromString("failed")
	other := digest.FromString("other")

	for _, tc := range []struct {
		name   string
		inputs []digest.Digest
	}{
		{"shared first", []digest.Digest{other, shared, merged}},
		{"merged first", []digest.Digest{merged, shared, other}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vs := newVertexStream()
			now := time.Now()
			vs.append(client.Vertex{Digest: shared})
			vs.append(client.Vertex{Digest: other})
			vs.append(client.Vertex{Digest: merged, Inputs: []digest.Digest{shared}})
			vs.append(client.Vertex{Digest: target, Started: &now, Completed: &now})
			vs.addMerge(mergedVertex{digest: merged, target: target})
			vs.cacheKeyFailed[failed] = struct{}{}
			vs.append(client.Vertex{Digest: failed, Inputs: tc.inputs, Started: &now, Completed: &now, Error: "failed"})

			out := map[digest.Digest]*client.Vertex{}
			for _, v := range vs.encore() {
				out[v.Digest] = v
			}
			for _, dgst := range []digest.Digest{shared, merged} {
				require.Contains(t, out, dgst)
				v := out[dgst]
				require.True(t, v.Cached, "not reported as cached: %+v", v)
				require.False(t, v.Skipped, "used result reported as skipped: %+v", v)
				require.NotNil(t, v.Completed)
			}
			require.Contains(t, out, other)
			require.True(t, out[other].Skipped, "not reported as skipped: %+v", out[other])
			require.True(t, out[other].Cached, "skipped vertex not reported as cached: %+v", out[other])
		})
	}
}

// vertexBlock is a vertex that runs until it is canceled.
type vertexBlock struct {
	*vertex
}

func (v *vertexBlock) Sys() any {
	return v
}

func (v *vertexBlock) Exec(ctx context.Context, _ JobContext, _ []Result) ([]Result, error) {
	<-ctx.Done()
	return nil, context.Cause(ctx)
}

// TestEncoreMergedOutputs checks that a vertex is not skipped when one of its
// outputs was merged into a vertex that completed, whatever another output
// was merged into later.
func TestEncoreMergedOutputs(t *testing.T) {
	merged := digest.FromString("merged")
	completed := digest.FromString("completed")
	running := digest.FromString("running")
	failed := digest.FromString("failed")

	vs := newVertexStream()
	now := time.Now()
	vs.append(client.Vertex{Digest: merged})
	vs.append(client.Vertex{Digest: completed, Started: &now, Completed: &now})
	vs.append(client.Vertex{Digest: running, Started: &now})
	vs.addMerge(mergedVertex{digest: merged, target: completed})
	vs.addMerge(mergedVertex{digest: merged, target: running})
	vs.cacheKeyFailed[failed] = struct{}{}
	vs.append(client.Vertex{Digest: failed, Inputs: []digest.Digest{merged}, Started: &now, Completed: &now, Error: "failed"})

	out := map[digest.Digest]*client.Vertex{}
	for _, v := range vs.encore() {
		out[v.Digest] = v
	}
	require.Contains(t, out, merged)
	v := out[merged]
	require.True(t, v.Cached, "not reported as cached: %+v", v)
	require.False(t, v.Skipped, "used result reported as skipped: %+v", v)
	require.Contains(t, out, running)
	require.Equal(t, context.Canceled.Error(), out[running].Error)
}

func TestEncoreMergedFailedLoad(t *testing.T) {
	merged := digest.FromString("merged")
	target := digest.FromString("target")
	failed := digest.FromString("failed")

	vs := newVertexStream()
	now := time.Now()
	vs.append(client.Vertex{Digest: merged})
	vs.append(client.Vertex{Digest: target, Started: &now, Cached: true})
	vs.append(client.Vertex{Digest: target, Started: &now, Completed: &now, Cached: true, Error: context.Canceled.Error()})
	vs.addMerge(mergedVertex{digest: merged, target: target})
	vs.cacheKeyFailed[failed] = struct{}{}
	vs.append(client.Vertex{Digest: failed, Inputs: []digest.Digest{merged}, Started: &now, Completed: &now, Error: "failed"})

	out := map[digest.Digest]*client.Vertex{}
	for _, v := range vs.encore() {
		out[v.Digest] = v
	}
	require.Contains(t, out, merged)
	v := out[merged]
	require.True(t, v.Cached, "not reported as cached: %+v", v)
	require.True(t, v.Skipped, "result of a canceled load reported as used: %+v", v)
}
