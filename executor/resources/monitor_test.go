package resources

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestMonitorCloseWaitsForCleanup(t *testing.T) {
	m := &Monitor{closed: make(chan struct{}), records: make(map[string]*cgroupRecord)}
	r := &cgroupRecord{done: make(chan struct{}), monitor: m}
	started := make(chan struct{})
	release := make(chan struct{})
	require.NoError(t, r.CloseAsync(func(context.Context) error {
		close(started)
		<-release
		return nil
	}))
	<-started

	done := make(chan struct{})
	go func() {
		m.Close()
		close(done)
	}()
	<-m.closed
	select {
	case <-done:
		t.Fatal("monitor closed before cleanup finished")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	<-done
}

func TestMonitorCleanupAfterClose(t *testing.T) {
	m := &Monitor{closed: make(chan struct{}), records: make(map[string]*cgroupRecord)}
	r := &cgroupRecord{done: make(chan struct{}), monitor: m}
	require.NoError(t, m.Close())

	want := errors.New("cleanup error")
	called := false
	err := r.CloseAsync(func(context.Context) error {
		called = true
		return want
	})
	require.True(t, called)
	require.ErrorIs(t, err, want)
}
