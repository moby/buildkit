package bboltcachestorage

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/moby/buildkit/solver"
	"github.com/moby/buildkit/solver/testutil"
	"github.com/moby/buildkit/util/db/compaction"
	digest "github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestCompactionPolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.db")
	s, err := NewStore(path, compaction.DefaultConfig())
	require.NoError(t, err)
	require.NoError(t, s.Close())
	require.FileExists(t, path+".compact-state")
}

func TestBoltCacheStorage(t *testing.T) {
	testutil.RunCacheStorageTests(t, func() solver.CacheKeyStorage {
		return newStore(t)
	})

	testutil.RunSolverTests(t, testutil.SolverTestOptions{
		NewCacheManager: func(t *testing.T) solver.CacheManager {
			return solver.NewCacheManager(
				t.Context(),
				"local",
				newStore(t),
				solver.NewInMemoryResultStorage(),
			)
		},
	})
}

func newStore(tb testing.TB) *Store {
	tb.Helper()
	tmpDir := tb.TempDir()

	st, err := NewStore(filepath.Join(tmpDir, "cache.db"))
	require.NoError(tb, err)
	tb.Cleanup(func() {
		require.NoError(tb, st.Close())
	})
	return st
}

type walkedBacklink struct {
	id   string
	link solver.CacheInfoLink
}

func testChildID(i int) string {
	return fmt.Sprintf("child-%06d", i)
}

func seedHighFanoutParent(tb testing.TB, st *Store, parent string, count int) []solver.CacheInfoLink {
	tb.Helper()
	now := time.Now().UTC()
	require.NoError(tb, st.AddResult(parent, solver.CacheResult{ID: parent + "-res", CreatedAt: now}))
	links := make([]solver.CacheInfoLink, count)
	for i := range count {
		cid := testChildID(i)
		links[i] = solver.CacheInfoLink{
			Input:    solver.Index(i % 2),
			Output:   solver.Index(i%3 + 1),
			Digest:   digest.FromString(fmt.Sprintf("step-%d", i)),
			Selector: digest.FromString(fmt.Sprintf("sel-%d", i)),
		}
		require.NoError(tb, st.AddLink(parent, links[i], cid))
		require.NoError(tb, st.AddResult(cid, solver.CacheResult{ID: cid + "-res", CreatedAt: now}))
	}
	return links
}

func readBacklinkValue(t *testing.T, st *Store, target, parent string) []byte {
	t.Helper()
	var out []byte
	require.NoError(t, st.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(backlinksBucket)).Bucket([]byte(target))
		require.NotNil(t, b)
		v := b.Get([]byte(parent))
		require.NotNil(t, v)
		out = append([]byte(nil), v...)
		return nil
	}))
	return out
}

func putBacklinkValue(t *testing.T, st *Store, target, parent string, val []byte) {
	t.Helper()
	require.NoError(t, st.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte(backlinksBucket)).Bucket([]byte(target)).Put([]byte(parent), val)
	}))
}

func expectedBacklink(l solver.CacheInfoLink) solver.CacheInfoLink {
	l.Digest = digest.FromBytes(fmt.Appendf(nil, "%s@%d", l.Digest, l.Output))
	l.Output = 0
	return l
}

func collectBacklinks(t *testing.T, st *Store, target string) []walkedBacklink {
	t.Helper()
	var got []walkedBacklink
	require.NoError(t, st.WalkBacklinks(target, func(pid string, l solver.CacheInfoLink) error {
		got = append(got, walkedBacklink{id: pid, link: l})
		return nil
	}))
	return got
}

func TestBacklinkIndexHighFanout(t *testing.T) {
	t.Parallel()
	st := newStore(t)
	now := time.Now().UTC()

	require.NoError(t, st.AddResult("grandparent", solver.CacheResult{ID: "grandparent-res", CreatedAt: now}))
	gpLink := solver.CacheInfoLink{Input: 0, Output: 1, Digest: digest.FromString("gp-step")}
	require.NoError(t, st.AddLink("grandparent", gpLink, "parent"))
	require.NoError(t, st.AddResult("low-parent", solver.CacheResult{ID: "low-parent-res", CreatedAt: now}))

	total := backlinkFanoutThreshold + 6
	links := seedHighFanoutParent(t, st, "parent", total)

	// Exact threshold boundary: <= 16 entries stay empty, 17th entry is indexed.
	require.Empty(t, readBacklinkValue(t, st, testChildID(0), "parent"))
	require.Empty(t, readBacklinkValue(t, st, testChildID(backlinkFanoutThreshold-1), "parent"))
	require.NotEmpty(t, readBacklinkValue(t, st, testChildID(backlinkFanoutThreshold), "parent"))

	// Multiple links (plus duplicate) from the high-fanout parent and a link from a
	// low-fanout parent to the same child exercise fast and fallback paths together.
	indexedIdx := backlinkFanoutThreshold + 2
	indexedChild := testChildID(indexedIdx)
	extraLink := solver.CacheInfoLink{Input: 1, Output: 2, Digest: digest.FromString("extra-step"), Selector: digest.FromString("extra-sel")}
	lowLink := solver.CacheInfoLink{Input: 0, Output: 3, Digest: digest.FromString("low-step"), Selector: digest.FromString("low-sel")}
	require.NoError(t, st.AddLink("parent", extraLink, indexedChild))
	require.NoError(t, st.AddLink("parent", extraLink, indexedChild))
	require.NoError(t, st.AddLink("low-parent", lowLink, indexedChild))
	require.Empty(t, readBacklinkValue(t, st, indexedChild, "low-parent"))

	require.ElementsMatch(t, []walkedBacklink{
		{id: "parent", link: expectedBacklink(links[indexedIdx])},
		{id: "parent", link: expectedBacklink(extraLink)},
		{id: "low-parent", link: expectedBacklink(lowLink)},
	}, collectBacklinks(t, st, indexedChild))

	require.NoError(t, st.Release(indexedChild+"-res"))
	require.False(t, st.Exists(indexedChild))
	require.False(t, st.HasLink("parent", links[indexedIdx], indexedChild))
	require.False(t, st.HasLink("parent", extraLink, indexedChild))
	require.False(t, st.HasLink("low-parent", lowLink, indexedChild))
	require.True(t, st.HasLink("parent", links[0], testChildID(0)))

	// Releasing parent's result and all remaining children cascades cleanup up to grandparent.
	require.NoError(t, st.Release("parent-res"))
	require.True(t, st.Exists("parent"))
	for i := range total {
		if i == indexedIdx {
			continue
		}
		cid := testChildID(i)
		require.NoError(t, st.Release(cid+"-res"))
		require.False(t, st.Exists(cid))
	}
	require.False(t, st.Exists("parent"))
	require.False(t, st.HasLink("grandparent", gpLink, "parent"))
	require.True(t, st.Exists("grandparent"))
}

func TestBacklinkIndexPerPairCap(t *testing.T) {
	t.Parallel()
	st := newStore(t)
	total := backlinkFanoutThreshold + 2
	links := seedHighFanoutParent(t, st, "parent", total)

	target := testChildID(total - 1)
	pairLinks := []solver.CacheInfoLink{links[total-1]}

	// Fill up to maxBacklinkLinksPerPair distinct links; value must stay indexed,
	// and re-adding an already indexed link at the cap must not trigger fallback.
	for i := 1; i < maxBacklinkLinksPerPair; i++ {
		l := solver.CacheInfoLink{Input: solver.Index(i), Output: 1, Digest: digest.FromString(fmt.Sprintf("pair-%d", i))}
		require.NoError(t, st.AddLink("parent", l, target))
		pairLinks = append(pairLinks, l)
	}
	require.NotEmpty(t, readBacklinkValue(t, st, target, "parent"))
	require.NoError(t, st.AddLink("parent", pairLinks[len(pairLinks)-1], target))
	require.NotEmpty(t, readBacklinkValue(t, st, target, "parent"))

	// Exceeding the per-pair cap resets to an empty sentinel and stays empty.
	for i := range 2 {
		l := solver.CacheInfoLink{Input: solver.Index(maxBacklinkLinksPerPair + i), Output: 2, Digest: digest.FromString(fmt.Sprintf("overflow-%d", i))}
		require.NoError(t, st.AddLink("parent", l, target))
		pairLinks = append(pairLinks, l)
		require.Empty(t, readBacklinkValue(t, st, target, "parent"))
	}

	expected := make([]walkedBacklink, len(pairLinks))
	for i, l := range pairLinks {
		expected[i] = walkedBacklink{id: "parent", link: expectedBacklink(l)}
	}
	require.ElementsMatch(t, expected, collectBacklinks(t, st, target))

	require.NoError(t, st.Release(target+"-res"))
	require.False(t, st.Exists(target))
	for _, l := range pairLinks {
		require.False(t, st.HasLink("parent", l, target))
	}
	require.True(t, st.HasLink("parent", links[0], testChildID(0)))
}

func TestBacklinkLegacyCompatibility(t *testing.T) {
	t.Parallel()
	st := newStore(t)
	links := seedHighFanoutParent(t, st, "parent", backlinkFanoutThreshold+4)

	// Downgrade write (empty sentinel) followed by re-upgrade AddLink must keep
	// the empty sentinel so the unindexed older link is not shadowed.
	downgradeIdx := backlinkFanoutThreshold + 1
	target := testChildID(downgradeIdx)
	putBacklinkValue(t, st, target, "parent", []byte{})
	l2 := solver.CacheInfoLink{Input: 1, Output: 2, Digest: digest.FromString("second-link")}
	require.NoError(t, st.AddLink("parent", l2, target))
	require.Empty(t, readBacklinkValue(t, st, target, "parent"))
	require.ElementsMatch(t, []walkedBacklink{
		{id: "parent", link: expectedBacklink(links[downgradeIdx])},
		{id: "parent", link: expectedBacklink(l2)},
	}, collectBacklinks(t, st, target))
	require.NoError(t, st.Release(target+"-res"))
	require.False(t, st.Exists(target))
	require.False(t, st.HasLink("parent", links[downgradeIdx], target))
	require.False(t, st.HasLink("parent", l2, target))

	// Unknown future encoding prefix must fall back safely on Walk/Release
	// and downgrade to an empty sentinel on AddLink.
	futureIdx := backlinkFanoutThreshold + 2
	futureTarget := testChildID(futureIdx)
	putBacklinkValue(t, st, futureTarget, "parent", []byte{0x01, 0x02})
	require.ElementsMatch(t, []walkedBacklink{
		{id: "parent", link: expectedBacklink(links[futureIdx])},
	}, collectBacklinks(t, st, futureTarget))

	futureRelIdx := backlinkFanoutThreshold + 3
	futureRelTarget := testChildID(futureRelIdx)
	putBacklinkValue(t, st, futureRelTarget, "parent", []byte{0x01, 0x02})
	require.NoError(t, st.Release(futureRelTarget+"-res"))
	require.False(t, st.Exists(futureRelTarget))
	require.False(t, st.HasLink("parent", links[futureRelIdx], futureRelTarget))

	l3 := solver.CacheInfoLink{Input: 2, Output: 1, Digest: digest.FromString("third-link")}
	require.NoError(t, st.AddLink("parent", l3, futureTarget))
	require.Empty(t, readBacklinkValue(t, st, futureTarget, "parent"))
	require.ElementsMatch(t, []walkedBacklink{
		{id: "parent", link: expectedBacklink(links[futureIdx])},
		{id: "parent", link: expectedBacklink(l3)},
	}, collectBacklinks(t, st, futureTarget))
	require.NoError(t, st.Release(futureTarget+"-res"))
	require.False(t, st.Exists(futureTarget))
	require.False(t, st.HasLink("parent", links[futureIdx], futureTarget))
	require.False(t, st.HasLink("parent", l3, futureTarget))
}

func BenchmarkReleaseHighFanout(b *testing.B) {
	const batchSize = 64
	now := time.Now().UTC()
	for _, fanout := range []int{1000, 10000} {
		b.Run(fmt.Sprintf("fanout=%d", fanout), func(b *testing.B) {
			st := newStore(b)
			seedHighFanoutParent(b, st, "parent", fanout)
			ids := make([]string, batchSize)
			links := make([]solver.CacheInfoLink, batchSize)
			results := make([]solver.CacheResult, batchSize)
			for i := range batchSize {
				ids[i] = fmt.Sprintf("bench-child-%03d", i)
				links[i] = solver.CacheInfoLink{
					Digest:   digest.FromString(fmt.Sprintf("bench-step-%d", i)),
					Selector: digest.FromString(fmt.Sprintf("bench-sel-%d", i)),
				}
				results[i] = solver.CacheResult{ID: ids[i] + "-res", CreatedAt: now}
			}
			refill := func() {
				for i := range batchSize {
					require.NoError(b, st.AddLink("parent", links[i], ids[i]))
					require.NoError(b, st.AddResult(ids[i], results[i]))
				}
			}
			refill()
			idx := 0
			b.ReportAllocs()
			for b.Loop() {
				if idx == batchSize {
					b.StopTimer()
					refill()
					idx = 0
					b.StartTimer()
				}
				if err := st.Release(results[idx].ID); err != nil {
					b.Fatal(err)
				}
				idx++
			}
		})
	}
}

func BenchmarkWalkBacklinksHighFanout(b *testing.B) {
	for _, fanout := range []int{1000, 10000} {
		b.Run(fmt.Sprintf("fanout=%d", fanout), func(b *testing.B) {
			st := newStore(b)
			seedHighFanoutParent(b, st, "parent", fanout)
			target := testChildID(fanout - 1)
			b.ReportAllocs()
			for b.Loop() {
				if err := st.WalkBacklinks(target, func(string, solver.CacheInfoLink) error {
					return nil
				}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
