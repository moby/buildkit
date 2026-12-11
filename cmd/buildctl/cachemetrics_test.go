package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moby/buildkit/client"
	digest "github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

func TestCacheMetricsSkipped(t *testing.T) {
	now := time.Now()
	ch := make(chan *client.SolveStatus, 1)
	ch <- &client.SolveStatus{Vertexes: []*client.Vertex{
		{Digest: digest.FromString("from"), Name: "[1/4] FROM busybox", Started: &now, Completed: &now},
		{Digest: digest.FromString("cached"), Name: "[2/4] RUN cached", Started: &now, Completed: &now, Cached: true},
		{Digest: digest.FromString("skipped"), Name: "[3/4] RUN skipped", Started: &now, Completed: &now, Cached: true, Skipped: true},
		{Digest: digest.FromString("failed"), Name: "[4/4] COPY failed", Started: &now, Completed: &now, Error: "failed"},
	}}
	close(ch)

	f, err := os.Create(filepath.Join(t.TempDir(), "metrics"))
	require.NoError(t, err)
	defer f.Close()
	outputCacheMetrics(f, now, tailVTXInfo(ch))
	dt, err := os.ReadFile(f.Name())
	require.NoError(t, err)

	lines := strings.Split(strings.TrimSpace(string(dt)), "\n")
	require.Equal(t, []string{"cache miss: [4/4] COPY failed"}, lines[:len(lines)-1])
	var metrics map[string]int64
	require.NoError(t, json.Unmarshal([]byte(lines[len(lines)-1]), &metrics))
	delete(metrics, "client_duration_ms")
	require.Equal(t, map[string]int64{
		"total":          4,
		"completed":      4,
		"user_total":     4,
		"user_cached":    1,
		"user_completed": 4,
		"user_cacheable": 2,
		"from":           1,
		"miss":           1,
	}, metrics)
}
