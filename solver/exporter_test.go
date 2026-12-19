package solver

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/moby/buildkit/identity"
	"github.com/moby/buildkit/session"
	"github.com/moby/buildkit/util/compression"
	digest "github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

func TestCompareCacheRecord(t *testing.T) {
	now := time.Now()
	a := &CacheRecord{CreatedAt: now, Priority: 1}
	b := &CacheRecord{CreatedAt: now, Priority: 2}
	c := &CacheRecord{CreatedAt: now.Add(1 * time.Second), Priority: 1}
	d := &CacheRecord{CreatedAt: now.Add(-1 * time.Second), Priority: 1}

	records := []*CacheRecord{b, nil, d, a, c, nil}
	slices.SortFunc(records, compareCacheRecord)

	names := map[*CacheRecord]string{
		a:   "a",
		b:   "b",
		c:   "c",
		d:   "d",
		nil: "nil",
	}
	var got []string
	for _, r := range records {
		got = append(got, names[r])
	}
	want := []string{"c", "a", "b", "d", "nil", "nil"}
	if !slices.Equal(got, want) {
		t.Fatalf("unexpected order: got %v, want %v", got, want)
	}
}

type lazyOptResultStorage struct {
	CacheResultStorage
	requiredKeyByResultID map[string]string
}

func (s *lazyOptResultStorage) LoadRemotes(ctx context.Context, res CacheResult, comp *compression.Config, g session.Group) ([]*Remote, error) {
	if reqKey, ok := s.requiredKeyByResultID[res.ID]; ok {
		getter := CacheOptGetterOf(ctx)
		if getter == nil {
			return nil, errors.New("missing cache opt getter for " + reqKey)
		}
		vals := getter(true, reqKey)
		if _, found := vals[reqKey]; !found {
			return nil, errors.New("missing remote provider for " + reqKey)
		}
	}
	return []*Remote{{
		Descriptors: []ocispecs.Descriptor{{Digest: dgst(res.ID)}},
	}}, nil
}

type testExportRecord struct {
	CacheExporterRecordBase
	dgst    digest.Digest
	results []CacheExportResult
}

type recordingExportTarget struct {
	records []*testExportRecord
	byDgst  map[digest.Digest]*testExportRecord
}

func newRecordingExportTarget() *recordingExportTarget {
	return &recordingExportTarget{
		byDgst: make(map[digest.Digest]*testExportRecord),
	}
}

func (t *recordingExportTarget) Add(d digest.Digest, deps [][]CacheLink, results []CacheExportResult) (CacheExporterRecord, bool, error) {
	rec := &testExportRecord{
		dgst:    d,
		results: slices.Clone(results),
	}
	t.records = append(t.records, rec)
	t.byDgst[d] = rec
	return rec, true, nil
}

// TestExportToMultiStageCacheOptGetter reproduces moby/buildkit#6893:
// llbsolver/export.go installs a CacheOptGetter covering only the final stage's
// output ref before calling ExportTo. A cross-stage COPY --from dependency
// built on a different lazy base image must still fall back to its own
// recordCtxOpts instead of dropping its cache layers, while the final stage
// must still take the O(1) fast path without invoking its ancestor walk.
func TestExportToMultiStageCacheOptGetter(t *testing.T) {
	ctx := t.Context()

	storage := NewInMemoryCacheStorage()
	results := &lazyOptResultStorage{
		CacheResultStorage:    NewInMemoryResultStorage(),
		requiredKeyByResultID: map[string]string{},
	}
	cm := NewCacheManager(ctx, identity.NewID(), storage, results)

	// Build stage (ubuntu lazy base) -> buildStep
	buildBaseRes := testResult("ubuntu-base")
	buildBaseCK, err := cm.Save(NewCacheKey(dgst("ubuntu-base"), "", 0), buildBaseRes, time.Now())
	require.NoError(t, err)

	buildStepRes := testResult("build-step")
	results.requiredKeyByResultID[buildStepRes.ID()] = "ubuntu-handler"
	buildStepCK, err := cm.Save(testCacheKey(dgst("build-step"), 0, *buildBaseCK), buildStepRes, time.Now())
	require.NoError(t, err)

	buildGetterCalls := 0
	buildExp := buildStepCK.Exporter.(*exporter)
	buildExp.recordCtxOpts = func(ctx context.Context) context.Context {
		return WithCacheOptGetter(ctx, func(includeAncestors bool, keys ...any) map[any]any {
			buildGetterCalls++
			out := map[any]any{}
			for _, k := range keys {
				if k == "ubuntu-handler" {
					out[k] = "ubuntu-desc-handler"
				}
			}
			return out
		})
	}

	// Final stage (alpine lazy base) -> COPY --from=build
	finalBaseRes := testResult("alpine-base")
	finalBaseCK, err := cm.Save(NewCacheKey(dgst("alpine-base"), "", 0), finalBaseRes, time.Now())
	require.NoError(t, err)

	finalCopyRes := testResult("final-copy")
	results.requiredKeyByResultID[finalCopyRes.ID()] = "alpine-handler"
	finalCopyCK, err := cm.Save(testCacheKey(dgst("final-copy"), 0, *finalBaseCK, *buildStepCK), finalCopyRes, time.Now())
	require.NoError(t, err)

	finalGetterCalls := 0
	finalExp := finalCopyCK.Exporter.(*exporter)
	finalExp.recordCtxOpts = func(ctx context.Context) context.Context {
		return WithCacheOptGetter(ctx, func(includeAncestors bool, keys ...any) map[any]any {
			finalGetterCalls++
			out := map[any]any{}
			for _, k := range keys {
				if k == "alpine-handler" {
					out[k] = "alpine-desc-handler"
				}
			}
			return out
		})
	}

	// Simulate llbsolver/export.go's withDescHandlerCacheOpts(ctx, finalRef):
	// it only knows the final stage's base handler ("alpine-handler").
	exportCtx := WithCacheOptGetter(ctx, func(includeAncestors bool, keys ...any) map[any]any {
		out := map[any]any{}
		for _, k := range keys {
			if k == "alpine-handler" {
				out[k] = "alpine-desc-handler-from-final-ref"
			}
		}
		return out
	})

	target := newRecordingExportTarget()
	recs, err := finalCopyCK.Exporter.ExportTo(exportCtx, target, CacheExportOpt{
		Mode:            CacheExportModeMax,
		IgnoreBacklinks: true,
	})
	require.NoError(t, err)
	require.Len(t, recs, 1, "final record must be exported")

	buildRecKey := rootKey(buildStepCK.CacheKey.Digest(), buildStepCK.CacheKey.Output())
	require.Contains(t, target.byDgst, buildRecKey, "build-stage layer must not be dropped")
	require.Len(t, target.byDgst[buildRecKey].results, 1, "build-stage layer must include its remote result")
	require.Equal(t, 0, finalGetterCalls, "final stage should resolve from caller's base getter without invoking its ancestor walk")
	require.Equal(t, 1, buildGetterCalls, "build stage should fall back to its own recordCtxOpts when caller's getter misses")
}

// TestExportToPreservesParentGetterWhenDepHasNoRecordCtxOpts verifies that a
// dependency restored from persistent cache without its own recordCtxOpts still
// inherits its parent stage's CacheOptGetter.
func TestExportToPreservesParentGetterWhenDepHasNoRecordCtxOpts(t *testing.T) {
	ctx := t.Context()

	storage := NewInMemoryCacheStorage()
	results := &lazyOptResultStorage{
		CacheResultStorage:    NewInMemoryResultStorage(),
		requiredKeyByResultID: map[string]string{},
	}
	cm := NewCacheManager(ctx, identity.NewID(), storage, results)

	baseRes := testResult("base")
	baseCK, err := cm.Save(NewCacheKey(dgst("base"), "", 0), baseRes, time.Now())
	require.NoError(t, err)

	// Cached dep with no recordCtxOpts of its own, requiring the stage's lazy handler.
	cachedDepRes := testResult("cached-dep")
	results.requiredKeyByResultID[cachedDepRes.ID()] = "stage-handler"
	cachedDepCK, err := cm.Save(testCacheKey(dgst("cached-dep"), 0, *baseCK), cachedDepRes, time.Now())
	require.NoError(t, err)

	parentRes := testResult("parent")
	results.requiredKeyByResultID[parentRes.ID()] = "stage-handler"
	parentCK, err := cm.Save(testCacheKey(dgst("parent"), 0, *cachedDepCK), parentRes, time.Now())
	require.NoError(t, err)

	parentExp := parentCK.Exporter.(*exporter)
	parentExp.recordCtxOpts = func(ctx context.Context) context.Context {
		return WithCacheOptGetter(ctx, func(includeAncestors bool, keys ...any) map[any]any {
			out := map[any]any{}
			for _, k := range keys {
				if k == "stage-handler" {
					out[k] = "stage-desc-handler"
				}
			}
			return out
		})
	}

	// Caller has an unrelated base getter (e.g. from final stage ref).
	exportCtx := WithCacheOptGetter(ctx, func(includeAncestors bool, keys ...any) map[any]any {
		return map[any]any{}
	})

	target := newRecordingExportTarget()
	recs, err := parentCK.Exporter.ExportTo(exportCtx, target, CacheExportOpt{
		Mode:            CacheExportModeMax,
		IgnoreBacklinks: true,
	})
	require.NoError(t, err)
	require.Len(t, recs, 1)

	depRecKey := rootKey(cachedDepCK.CacheKey.Digest(), cachedDepCK.CacheKey.Output())
	require.Contains(t, target.byDgst, depRecKey)
	require.Len(t, target.byDgst[depRecKey].results, 1)
}

// TestExportToBoundsGetterChainDepth verifies that nested records with their own
// recordCtxOpts replace the per-record fallback instead of stacking O(depth)
// ancestor-walk closures.
func TestExportToBoundsGetterChainDepth(t *testing.T) {
	ctx := t.Context()

	storage := NewInMemoryCacheStorage()
	results := &lazyOptResultStorage{
		CacheResultStorage:    NewInMemoryResultStorage(),
		requiredKeyByResultID: map[string]string{},
	}
	cm := NewCacheManager(ctx, identity.NewID(), storage, results)

	rootRes := testResult("root")
	rootCK, err := cm.Save(NewCacheKey(dgst("root"), "", 0), rootRes, time.Now())
	require.NoError(t, err)

	leafRes := testResult("leaf")
	results.requiredKeyByResultID[leafRes.ID()] = "leaf-handler"
	leafCK, err := cm.Save(testCacheKey(dgst("leaf"), 0, *rootCK), leafRes, time.Now())
	require.NoError(t, err)

	midRes := testResult("mid")
	midCK, err := cm.Save(testCacheKey(dgst("mid"), 0, *leafCK), midRes, time.Now())
	require.NoError(t, err)

	topRes := testResult("top")
	topCK, err := cm.Save(testCacheKey(dgst("top"), 0, *midCK), topRes, time.Now())
	require.NoError(t, err)

	var topCalls, midCalls, leafCalls int
	topCK.Exporter.(*exporter).recordCtxOpts = func(ctx context.Context) context.Context {
		return WithCacheOptGetter(ctx, func(includeAncestors bool, keys ...any) map[any]any {
			topCalls++
			return nil
		})
	}
	midCK.Exporter.(*exporter).recordCtxOpts = func(ctx context.Context) context.Context {
		return WithCacheOptGetter(ctx, func(includeAncestors bool, keys ...any) map[any]any {
			midCalls++
			return nil
		})
	}
	leafCK.Exporter.(*exporter).recordCtxOpts = func(ctx context.Context) context.Context {
		return WithCacheOptGetter(ctx, func(includeAncestors bool, keys ...any) map[any]any {
			leafCalls++
			return map[any]any{"leaf-handler": "ok"}
		})
	}

	baseCalls := 0
	exportCtx := WithCacheOptGetter(ctx, func(includeAncestors bool, keys ...any) map[any]any {
		baseCalls++
		return map[any]any{}
	})

	target := newRecordingExportTarget()
	recs, err := topCK.Exporter.ExportTo(exportCtx, target, CacheExportOpt{
		Mode:            CacheExportModeMax,
		IgnoreBacklinks: true,
	})
	require.NoError(t, err)
	require.Len(t, recs, 1)
	require.Equal(t, 1, baseCalls)
	require.Equal(t, 0, topCalls, "intermediate top recordCtxOpts must not be stacked onto child")
	require.Equal(t, 0, midCalls, "intermediate mid recordCtxOpts must not be stacked onto child")
	require.Equal(t, 1, leafCalls)
}

func TestChainCacheOptGetters(t *testing.T) {
	t.Run("skips fallback when primary resolves all keys", func(t *testing.T) {
		primaryMap := map[any]any{"a": 1, "b": 2}
		fallbackCalled := false
		g := chainCacheOptGetters(
			func(includeAncestors bool, keys ...any) map[any]any { return primaryMap },
			func(includeAncestors bool, keys ...any) map[any]any {
				fallbackCalled = true
				return map[any]any{"a": 99}
			},
		)
		got := g(true, "a", "b")
		require.False(t, fallbackCalled)
		require.Equal(t, map[any]any{"a": 1, "b": 2}, got)
	})

	t.Run("queries fallback only for missing keys without mutating primary map", func(t *testing.T) {
		primaryMap := map[any]any{"a": 1}
		var fallbackKeys []any
		g := chainCacheOptGetters(
			func(includeAncestors bool, keys ...any) map[any]any { return primaryMap },
			func(includeAncestors bool, keys ...any) map[any]any {
				fallbackKeys = append(fallbackKeys, keys...)
				return map[any]any{"a": 99, "b": 2}
			},
		)
		got := g(true, "a", "b")
		require.Equal(t, []any{"b"}, fallbackKeys)
		require.Equal(t, map[any]any{"a": 1, "b": 2}, got)
		require.Equal(t, map[any]any{"a": 1}, primaryMap, "primary map must not be mutated")
	})

	t.Run("handles nil primary or fallback", func(t *testing.T) {
		fn := func(includeAncestors bool, keys ...any) map[any]any { return map[any]any{"k": "v"} }
		require.Equal(t, map[any]any{"k": "v"}, chainCacheOptGetters(nil, fn)(true, "k"))
		require.Equal(t, map[any]any{"k": "v"}, chainCacheOptGetters(fn, nil)(true, "k"))
		require.Nil(t, chainCacheOptGetters(nil, nil))
	})
}
