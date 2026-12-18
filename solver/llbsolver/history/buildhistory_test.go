package history

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/containerd/containerd/v2/core/leases"
	ctdmetadata "github.com/containerd/containerd/v2/core/metadata"
	"github.com/containerd/containerd/v2/defaults"
	"github.com/containerd/containerd/v2/plugins/content/local"
	controlapi "github.com/moby/buildkit/api/services/control"
	"github.com/moby/buildkit/client"
	"github.com/moby/buildkit/cmd/buildkitd/config"
	containerdsnapshot "github.com/moby/buildkit/snapshot/containerd"
	"github.com/moby/buildkit/solver/pb"
	"github.com/moby/buildkit/util/leaseutil"
	digest "github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
	"google.golang.org/protobuf/proto"
)

func TestQueueHistoryConfig(t *testing.T) {
	zero := int64(0)
	configured := int64(12)
	tests := []struct {
		name        string
		q           *Queue
		wantEnabled bool
		wantEntries int64
	}{
		{name: "default config", q: &Queue{}, wantEnabled: true, wantEntries: 50},
		{name: "age only", q: &Queue{opt: QueueOpt{CleanConfig: &config.HistoryConfig{}}}, wantEnabled: true},
		{name: "disabled", q: &Queue{opt: QueueOpt{CleanConfig: &config.HistoryConfig{MaxEntries: &zero}}}},
		{name: "configured", q: &Queue{opt: QueueOpt{CleanConfig: &config.HistoryConfig{MaxEntries: &configured}}}, wantEnabled: true, wantEntries: 12},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.wantEnabled, tc.q.Enabled())
			require.Equal(t, tc.wantEntries, tc.q.maxEntries())
		})
	}
}

func TestStatusSummary(t *testing.T) {
	completed := time.Now()
	first := digest.FromString("first")
	second := digest.FromString("second")
	var summary StatusSummary

	summary.Update(&client.SolveStatus{
		Vertexes: []*client.Vertex{
			{Digest: first, Cached: true},
			{Digest: second, Completed: &completed},
		},
		Warnings: []*client.VertexWarning{{}},
	})
	summary.Update(&client.SolveStatus{
		Vertexes: []*client.Vertex{
			{Digest: first, Cached: true, Completed: &completed},
		},
	})

	require.Equal(t, 1, summary.NumCachedSteps)
	require.Equal(t, 2, summary.NumCompletedSteps)
	require.Equal(t, 2, summary.NumTotalSteps)
	require.Equal(t, 1, summary.NumWarnings)
}

func TestOversizedStatusHistory(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		name := "import"
		if legacy {
			name = "legacy record"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			store, err := local.NewStore(filepath.Join(t.TempDir(), "content"))
			require.NoError(t, err)
			db, err := bolt.Open(filepath.Join(t.TempDir(), "metadata.db"), 0600, nil)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			mdb := ctdmetadata.NewDB(db, store, nil)
			require.NoError(t, mdb.Init(ctx))
			// Exercise persistence and replay without starting the queue's GC loop.
			h := &Queue{
				opt:           QueueOpt{DB: db},
				hContentStore: containerdsnapshot.NewContentStore(mdb.ContentStore(), "test_history"),
				hLeaseManager: leaseutil.WithNamespace(ctdmetadata.NewLeaseManager(mdb), "test_history"),
			}
			require.NoError(t, h.init())
			original := &controlapi.StatusResponse{
				Logs: []*controlapi.VertexLog{{Msg: bytes.Repeat([]byte("log\n"), 5*1024*1024)}},
			}
			// Dockerfile warnings each carry a copy of the source file.
			source := &pb.SourceInfo{Filename: "Dockerfile", Data: bytes.Repeat([]byte("# source\n"), 64*1024)}
			for range 32 {
				original.Warnings = append(original.Warnings, &controlapi.VertexWarning{Short: []byte("warning"), Info: source})
			}
			var descriptor *controlapi.Descriptor
			if legacy {
				// Older builders could persist one record larger than the RPC limit.
				encoded, err := original.MarshalVT()
				require.NoError(t, err)
				require.Greater(t, len(encoded), defaults.DefaultMaxSendMsgSize)
				w, err := h.OpenBlobWriter(ctx, "application/vnd.buildkit.status.v0")
				require.NoError(t, err)
				var header [4]byte
				binary.LittleEndian.PutUint32(header[:], uint32(len(encoded)))
				_, err = w.Write(header[:])
				require.NoError(t, err)
				_, err = w.Write(encoded)
				require.NoError(t, err)
				desc, release, err := w.Commit(ctx)
				require.NoError(t, err)
				t.Cleanup(release)
				descriptor = &controlapi.Descriptor{Digest: string(desc.Digest), Size: desc.Size, MediaType: desc.MediaType}
			} else {
				input := make(chan *client.SolveStatus, 1)
				input <- client.NewSolveStatus(original)
				close(input)
				result, release, err := h.ImportStatus(ctx, input)
				require.NoError(t, err)
				t.Cleanup(release)
				require.Equal(t, len(original.Warnings), result.NumWarnings)
				descriptor = &controlapi.Descriptor{Digest: string(result.Descriptor.Digest), Size: result.Descriptor.Size, MediaType: result.Descriptor.MediaType}
			}
			record, err := (&controlapi.BuildHistoryRecord{Ref: "oversized", Logs: descriptor}).MarshalVT()
			require.NoError(t, err)
			require.NoError(t, db.Update(func(tx *bolt.Tx) error {
				return tx.Bucket([]byte(recordsBucket)).Put([]byte("oversized"), record)
			}))
			updates := make(chan *client.SolveStatus)
			replayErr := make(chan error, 1)
			go func() {
				defer close(updates)
				replayErr <- h.Status(ctx, "oversized", updates)
			}()
			var received []byte
			var warnings []*controlapi.VertexWarning
			maxSize := 0
			for update := range updates {
				// Controller.Status marshals each replayed update before sending it.
				for _, response := range update.Marshal() {
					maxSize = max(maxSize, proto.Size(response))
					for _, log := range response.Logs {
						received = append(received, log.Msg...)
					}
					warnings = append(warnings, response.Warnings...)
				}
			}
			require.NoError(t, <-replayErr)
			require.LessOrEqual(t, maxSize, 1024*1024)
			require.Equal(t, original.Logs[0].Msg, received)
			require.Len(t, warnings, len(original.Warnings))
			for i, warning := range warnings {
				require.True(t, proto.Equal(original.Warnings[i], warning))
			}
		})
	}
}

func newTestHistoryQueue(t *testing.T) *Queue {
	t.Helper()
	openDB := func(name string) *bolt.DB {
		db, err := bolt.Open(filepath.Join(t.TempDir(), name), 0600, nil)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		return db
	}
	store, err := local.NewStore(t.TempDir())
	require.NoError(t, err)
	mdb := ctdmetadata.NewDB(openDB("metadata.db"), store, nil)
	require.NoError(t, mdb.Init(t.Context()))
	return &Queue{
		opt:           QueueOpt{DB: openDB("history.db"), GarbageCollect: func(context.Context) error { return nil }},
		hLeaseManager: leaseutil.WithNamespace(ctdmetadata.NewLeaseManager(mdb), "test_history"),
		ps:            &pubsub[*controlapi.BuildHistoryEvent]{m: map[*channel[*controlapi.BuildHistoryEvent]]struct{}{}},
		active:        map[string]*controlapi.BuildHistoryRecord{},
		refs:          map[string]map[*historyReader]struct{}{},
		deleted:       map[string]*readerLease{},
	}
}

func TestDeleteAfterHistoryReaderExits(t *testing.T) {
	h := newTestHistoryQueue(t)
	ctx := t.Context()
	const ref = "build"
	require.NoError(t, h.Update(ctx, &controlapi.BuildHistoryEvent{
		Type:   controlapi.BuildHistoryEventType_COMPLETE,
		Record: &controlapi.BuildHistoryRecord{Ref: ref},
	}))
	require.NoError(t, h.Listen(ctx, &controlapi.BuildHistoryRequest{Ref: ref, EarlyExit: true}, func(*controlapi.BuildHistoryEvent) error {
		return nil
	}))
	sub := h.ps.Subscribe()
	defer sub.close()
	require.Empty(t, h.refs)
	require.NoError(t, h.Delete(ctx, ref))
	require.Empty(t, h.deleted)
	require.NoError(t, h.opt.DB.View(func(tx *bolt.Tx) error {
		require.Nil(t, tx.Bucket([]byte(recordsBucket)).Get([]byte(ref)))
		return nil
	}))
	leases, err := h.hLeaseManager.List(ctx)
	require.NoError(t, err)
	require.Empty(t, leases)
	require.Error(t, h.Delete(ctx, ref))
	require.Len(t, sub.ch, 1)
	require.Equal(t, controlapi.BuildHistoryEventType_DELETED, (<-sub.ch).Type)
}

func TestDeletedActiveBuildDoesNotReappear(t *testing.T) {
	h := newTestHistoryQueue(t)
	ctx := t.Context()
	record := &controlapi.BuildHistoryRecord{Ref: "active"}
	require.NoError(t, h.Update(ctx, &controlapi.BuildHistoryEvent{Type: controlapi.BuildHistoryEventType_STARTED, Record: record}))
	sub := h.ps.Subscribe()
	defer sub.close()
	require.NoError(t, h.Listen(ctx, &controlapi.BuildHistoryRequest{Ref: record.Ref, EarlyExit: true}, func(*controlapi.BuildHistoryEvent) error {
		return h.Delete(ctx, record.Ref)
	}))
	require.Contains(t, h.deleted, record.Ref)
	require.Equal(t, controlapi.BuildHistoryEventType_DELETED, (<-sub.ch).Type)
	require.NoError(t, h.Update(ctx, &controlapi.BuildHistoryEvent{Type: controlapi.BuildHistoryEventType_COMPLETE, Record: record}))
	require.Empty(t, sub.ch)
	require.NoError(t, h.Listen(ctx, &controlapi.BuildHistoryRequest{EarlyExit: true}, func(*controlapi.BuildHistoryEvent) error {
		t.Fatal("deleted build reappeared on completion")
		return nil
	}))
	require.Empty(t, h.deleted)
}

func TestDeleteWithHistoryReader(t *testing.T) {
	h := newTestHistoryQueue(t)
	const ref = "build"
	require.NoError(t, h.Update(t.Context(), &controlapi.BuildHistoryEvent{
		Type:   controlapi.BuildHistoryEventType_COMPLETE,
		Record: &controlapi.BuildHistoryRecord{Ref: ref},
	}))

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		var events []controlapi.BuildHistoryEventType
		done := make(chan error, 1)
		go func() {
			done <- h.Listen(ctx, &controlapi.BuildHistoryRequest{}, func(e *controlapi.BuildHistoryEvent) error {
				events = append(events, e.Type)
				return nil
			})
		}()
		synctest.Wait()
		require.Equal(t, []controlapi.BuildHistoryEventType{controlapi.BuildHistoryEventType_COMPLETE}, events)

		require.NoError(t, h.Listen(ctx, &controlapi.BuildHistoryRequest{Ref: ref, EarlyExit: true}, func(*controlapi.BuildHistoryEvent) error {
			require.NoError(t, h.Delete(ctx, ref))
			require.NoError(t, h.Delete(ctx, ref))
			require.NoError(t, h.UpdateRef(ctx, ref, func(r *controlapi.BuildHistoryRecord) error {
				r.Pinned = true
				return nil
			}))
			synctest.Wait()
			require.Equal(t, []controlapi.BuildHistoryEventType{
				controlapi.BuildHistoryEventType_COMPLETE,
				controlapi.BuildHistoryEventType_DELETED,
			}, events)
			require.NoError(t, h.Listen(ctx, &controlapi.BuildHistoryRequest{EarlyExit: true}, func(*controlapi.BuildHistoryEvent) error {
				t.Fatal("deleted record appeared in a fresh history listing")
				return nil
			}))
			// Deferred deletion must still remove the record if its lease is gone.
			return h.hLeaseManager.Delete(ctx, leases.Lease{ID: h.leaseID(ref)})
		}))
		synctest.Wait()
		require.Len(t, events, 2)
		require.Empty(t, h.refs)
		require.Empty(t, h.deleted)
		require.NoError(t, h.opt.DB.View(func(tx *bolt.Tx) error {
			require.Nil(t, tx.Bucket([]byte(recordsBucket)).Get([]byte(ref)))
			return nil
		}))
		cancel(nil)
		require.ErrorIs(t, <-done, context.Canceled)
	})
}

func TestDeleteActiveBuildWithoutReader(t *testing.T) {
	h := newTestHistoryQueue(t)
	ctx := t.Context()
	rec := &controlapi.BuildHistoryRecord{Ref: "active"}
	require.NoError(t, h.Update(ctx, &controlapi.BuildHistoryEvent{Type: controlapi.BuildHistoryEventType_STARTED, Record: rec}))
	sub := h.ps.Subscribe()
	defer sub.close()
	require.NoError(t, h.Delete(ctx, rec.Ref))
	require.NoError(t, h.Update(ctx, &controlapi.BuildHistoryEvent{Type: controlapi.BuildHistoryEventType_COMPLETE, Record: rec}))
	require.Len(t, sub.ch, 1)
	require.Equal(t, controlapi.BuildHistoryEventType_DELETED, (<-sub.ch).Type)
	require.Empty(t, h.deleted)
	require.NoError(t, h.Listen(ctx, &controlapi.BuildHistoryRequest{EarlyExit: true}, func(*controlapi.BuildHistoryEvent) error {
		t.Fatal("deleted active build reappeared")
		return nil
	}))
}

func TestReuseDeletedRef(t *testing.T) {
	for _, finishBeforeRelease := range []bool{false, true} {
		name := "reader exits before completion"
		if finishBeforeRelease {
			name = "reader exits after completion"
		}
		t.Run(name, func(t *testing.T) {
			h := newTestHistoryQueue(t)
			ctx := t.Context()
			const ref = "reused"
			old := &controlapi.BuildHistoryRecord{Ref: ref, Frontend: "old"}
			next := &controlapi.BuildHistoryRecord{Ref: ref, Frontend: "new"}
			update := func(typ controlapi.BuildHistoryEventType, rec *controlapi.BuildHistoryRecord) {
				t.Helper()
				require.NoError(t, h.Update(ctx, &controlapi.BuildHistoryEvent{Type: typ, Record: rec}))
			}
			update(controlapi.BuildHistoryEventType_COMPLETE, old)
			canonical := leases.Lease{ID: h.leaseID(ref)}
			resource := leases.Resource{Type: "content", ID: digest.FromString("old contents").String()}
			require.NoError(t, h.hLeaseManager.AddResource(ctx, canonical, resource))
			sub := h.ps.Subscribe()
			defer sub.close()
			collections := 0
			h.opt.GarbageCollect = func(context.Context) error {
				require.True(t, h.mu.TryLock(), "worker GC must run outside the history lock")
				h.mu.Unlock()
				h.ps.mu.Lock()
				defer h.ps.mu.Unlock()
				require.Len(t, h.ps.m, 1)
				require.Contains(t, h.ps.m, sub, "only the independent subscriber should remain during GC")
				collections++
				return nil
			}
			require.NoError(t, h.Listen(ctx, &controlapi.BuildHistoryRequest{Ref: ref, EarlyExit: true}, func(*controlapi.BuildHistoryEvent) error {
				require.NoError(t, h.Delete(ctx, ref))
				update(controlapi.BuildHistoryEventType_STARTED, next)
				require.NoError(t, h.Listen(ctx, &controlapi.BuildHistoryRequest{EarlyExit: true}, func(e *controlapi.BuildHistoryEvent) error {
					require.Equal(t, controlapi.BuildHistoryEventType_STARTED, e.Type)
					require.Equal(t, "new", e.Record.Frontend)
					return nil
				}))
				pins, err := h.hLeaseManager.List(ctx)
				require.NoError(t, err)
				require.Len(t, pins, 1)
				require.NotEqual(t, canonical.ID, pins[0].ID)
				resources, err := h.hLeaseManager.ListResources(ctx, pins[0])
				require.NoError(t, err)
				require.Equal(t, []leases.Resource{resource}, resources)
				if finishBeforeRelease {
					update(controlapi.BuildHistoryEventType_COMPLETE, next)
				}
				return nil
			}))
			require.Equal(t, 1, collections)
			if !finishBeforeRelease {
				update(controlapi.BuildHistoryEventType_COMPLETE, next)
			}
			require.Len(t, sub.ch, 3)
			for _, typ := range []controlapi.BuildHistoryEventType{controlapi.BuildHistoryEventType_DELETED, controlapi.BuildHistoryEventType_STARTED, controlapi.BuildHistoryEventType_COMPLETE} {
				require.Equal(t, typ, (<-sub.ch).Type)
			}
			var records []string
			require.NoError(t, h.Listen(ctx, &controlapi.BuildHistoryRequest{EarlyExit: true}, func(e *controlapi.BuildHistoryEvent) error {
				records = append(records, e.Record.Frontend)
				return nil
			}))
			require.Equal(t, []string{"new"}, records)
			remaining, err := h.hLeaseManager.List(ctx)
			require.NoError(t, err)
			require.Len(t, remaining, 1)
			require.Equal(t, canonical.ID, remaining[0].ID)
			resources, err := h.hLeaseManager.ListResources(ctx, canonical)
			require.NoError(t, err)
			require.Empty(t, resources)
		})
	}
}

func TestListenSnapshotsHistoryBeforeSending(t *testing.T) {
	h := newTestHistoryQueue(t)
	ctx := t.Context()
	active := &controlapi.BuildHistoryRecord{Ref: "running"}
	require.NoError(t, h.Update(ctx, &controlapi.BuildHistoryEvent{Type: controlapi.BuildHistoryEventType_STARTED, Record: active}))
	// Complete the build while the initial STARTED is being sent. The completion
	// belongs to the event stream and must not also appear in its snapshot.
	var events []controlapi.BuildHistoryEventType
	require.NoError(t, h.Listen(ctx, &controlapi.BuildHistoryRequest{EarlyExit: true}, func(e *controlapi.BuildHistoryEvent) error {
		events = append(events, e.Type)
		if e.Type == controlapi.BuildHistoryEventType_STARTED {
			return h.Update(ctx, &controlapi.BuildHistoryEvent{Type: controlapi.BuildHistoryEventType_COMPLETE, Record: active})
		}
		return nil
	}))
	require.Equal(t, []controlapi.BuildHistoryEventType{controlapi.BuildHistoryEventType_STARTED}, events)
}

func TestClearReaderLeases(t *testing.T) {
	h := newTestHistoryQueue(t)
	ctx := t.Context()
	first, err := h.createReaderLease(ctx)
	require.NoError(t, err)
	_, err = h.createReaderLease(ctx)
	require.NoError(t, err)
	// Simulate a crash after the lease was released but before the history
	// database recorded its removal. An unrelated lease must survive recovery.
	require.NoError(t, h.hLeaseManager.Delete(ctx, first))
	other, err := h.hLeaseManager.Create(ctx, leases.WithRandomID())
	require.NoError(t, err)
	require.NoError(t, h.loadPendingReaderLeases())
	h.retryReaderLeases(ctx)
	remaining, err := h.hLeaseManager.List(ctx)
	require.NoError(t, err)
	require.Len(t, remaining, 1)
	require.Equal(t, other.ID, remaining[0].ID)
	require.NoError(t, h.opt.DB.View(func(tx *bolt.Tx) error {
		k, _ := tx.Bucket([]byte(readerLeasesBucket)).Cursor().First()
		require.Nil(t, k)
		return nil
	}))
}

func TestHistoryCleanupSkipsReusedActiveRef(t *testing.T) {
	h := newTestHistoryQueue(t)
	h.opt.CleanConfig = &config.HistoryConfig{}
	ctx := t.Context()
	old := &controlapi.BuildHistoryRecord{Ref: "build", Frontend: "old"}
	next := &controlapi.BuildHistoryRecord{Ref: old.Ref, Frontend: "new"}
	require.NoError(t, h.Update(ctx, &controlapi.BuildHistoryEvent{Type: controlapi.BuildHistoryEventType_COMPLETE, Record: old}))
	require.NoError(t, h.Update(ctx, &controlapi.BuildHistoryEvent{Type: controlapi.BuildHistoryEventType_STARTED, Record: next}))
	require.NoError(t, h.gc())
	require.NoError(t, h.clearOrphans())
	require.Empty(t, h.deleted)
	require.NoError(t, h.Update(ctx, &controlapi.BuildHistoryEvent{Type: controlapi.BuildHistoryEventType_COMPLETE, Record: next}))
	require.NoError(t, h.deleteCandidate(old))
	var got []string
	require.NoError(t, h.Listen(ctx, &controlapi.BuildHistoryRequest{EarlyExit: true}, func(e *controlapi.BuildHistoryEvent) error {
		got = append(got, e.Record.Frontend)
		return nil
	}))
	require.Equal(t, []string{"new"}, got)
}

func TestDeleteWithTwoHistoryReaders(t *testing.T) {
	h := newTestHistoryQueue(t)
	ctx := t.Context()
	const ref = "build"
	require.NoError(t, h.Update(ctx, &controlapi.BuildHistoryEvent{
		Type:   controlapi.BuildHistoryEventType_COMPLETE,
		Record: &controlapi.BuildHistoryRecord{Ref: ref},
	}))

	var firstReaderExited bool
	req := &controlapi.BuildHistoryRequest{Ref: ref, EarlyExit: true}
	require.NoError(t, h.Listen(ctx, req, func(*controlapi.BuildHistoryEvent) error {
		require.NoError(t, h.Listen(ctx, req, func(*controlapi.BuildHistoryEvent) error {
			require.Len(t, h.refs[ref], 2)
			return h.Delete(ctx, ref)
		}))

		firstReaderExited = true
		require.Len(t, h.refs[ref], 1)
		require.Contains(t, h.deleted, ref)
		require.NoError(t, h.opt.DB.View(func(tx *bolt.Tx) error {
			require.NotNil(t, tx.Bucket([]byte(recordsBucket)).Get([]byte(ref)))
			return nil
		}))
		leases, err := h.hLeaseManager.List(ctx)
		require.NoError(t, err)
		require.Len(t, leases, 1)
		require.Equal(t, h.leaseID(ref), leases[0].ID)
		return nil
	}))

	require.True(t, firstReaderExited, "expected the build to reach both readers")
	require.NotContains(t, h.refs, ref)
	require.NotContains(t, h.deleted, ref)
	require.NoError(t, h.opt.DB.View(func(tx *bolt.Tx) error {
		require.Nil(t, tx.Bucket([]byte(recordsBucket)).Get([]byte(ref)))
		return nil
	}))
	leases, err := h.hLeaseManager.List(ctx)
	require.NoError(t, err)
	require.Empty(t, leases)
}

type failOnceLeaseManager struct {
	leases.Manager
	failID string
}

func (m *failOnceLeaseManager) Delete(ctx context.Context, l leases.Lease, opts ...leases.DeleteOpt) error {
	if l.ID == m.failID {
		m.failID = ""
		return errors.New("temporary lease delete failure")
	}
	return m.Manager.Delete(ctx, l, opts...)
}

func TestRetryReaderLeases(t *testing.T) {
	h := newTestHistoryQueue(t)
	ctx := t.Context()
	makePin := func() leases.Lease {
		t.Helper()
		pin, err := h.createReaderLease(ctx)
		require.NoError(t, err)
		return pin
	}
	live, first, second, failed := makePin(), makePin(), makePin(), makePin()
	manager := &failOnceLeaseManager{Manager: h.hLeaseManager, failID: failed.ID}
	h.hLeaseManager = leaseutil.WithNamespace(manager, h.hLeaseManager.Namespace())

	collections := 0
	h.opt.GarbageCollect = func(ctx context.Context) error {
		require.NoError(t, context.Cause(ctx))
		collections++
		return nil
	}
	readerCtx, cancel := context.WithCancelCause(ctx)
	cancel(context.Canceled)
	h.releaseReaderLeases(readerCtx, []leases.Lease{first, failed, second})
	require.Equal(t, 1, collections)
	require.Equal(t, []leases.Lease{failed}, h.pendingReaderLeases)
	h.retryReaderLeases(ctx)
	require.Equal(t, 2, collections)
	h.retryReaderLeases(ctx)
	require.Equal(t, 2, collections)
	remaining, err := h.hLeaseManager.List(ctx)
	require.NoError(t, err)
	require.Len(t, remaining, 1)
	require.Equal(t, live.ID, remaining[0].ID)
}

func TestRetireRecordReusesPinAfterFailure(t *testing.T) {
	h := newTestHistoryQueue(t)
	ctx := t.Context()
	rec := &controlapi.BuildHistoryRecord{Ref: "reused"}
	require.NoError(t, h.Update(ctx, &controlapi.BuildHistoryEvent{Type: controlapi.BuildHistoryEventType_COMPLETE, Record: rec}))
	canonical := leases.Lease{ID: h.leaseID(rec.Ref)}
	old := leases.Resource{Type: "content", ID: digest.FromString("old").String()}
	later := leases.Resource{Type: "content", ID: digest.FromString("later").String()}
	require.NoError(t, h.hLeaseManager.AddResource(ctx, canonical, old))
	manager := &failOnceLeaseManager{Manager: h.hLeaseManager}
	h.hLeaseManager = leaseutil.WithNamespace(manager, h.hLeaseManager.Namespace())

	require.NoError(t, h.Listen(ctx, &controlapi.BuildHistoryRequest{Ref: rec.Ref, EarlyExit: true}, func(*controlapi.BuildHistoryEvent) error {
		require.NoError(t, h.Delete(ctx, rec.Ref))
		start := &controlapi.BuildHistoryEvent{Type: controlapi.BuildHistoryEventType_STARTED, Record: rec}
		for range 2 {
			manager.failID = canonical.ID
			require.Error(t, h.Update(ctx, start))
			all, err := h.hLeaseManager.List(ctx)
			require.NoError(t, err)
			require.Len(t, all, 2, "one canonical lease and one reader pin")
		}
		require.NoError(t, h.hLeaseManager.AddResource(ctx, canonical, later))
		manager.failID = canonical.ID
		require.Error(t, h.Update(ctx, start))
		// The backend may complete a failed delete before the next retry.
		require.NoError(t, h.hLeaseManager.Delete(ctx, canonical))
		require.NoError(t, h.Update(ctx, start))
		all, err := h.hLeaseManager.List(ctx)
		require.NoError(t, err)
		require.Len(t, all, 1)
		resources, err := h.hLeaseManager.ListResources(ctx, all[0])
		require.NoError(t, err)
		require.ElementsMatch(t, []leases.Resource{old, later}, resources)
		return nil
	}))
	all, err := h.hLeaseManager.List(ctx)
	require.NoError(t, err)
	require.Empty(t, all)
}
