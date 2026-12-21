package progressui

import (
	"bytes"
	"context"
	"io"
	"os"
	"testing"
	"time"

	"github.com/containerd/console"
	"github.com/moby/buildkit/client"
	"github.com/morikuni/aec"
	digest "github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

func mkinterval(start, stop int64) interval {
	unixStart := time.Unix(start, 0)
	unixStop := time.Unix(stop, 0)
	return interval{start: &unixStart, stop: &unixStop}
}

func mkOpenInterval(start int64) interval {
	unixStart := time.Unix(start, 0)
	return interval{start: &unixStart, stop: nil}
}

func TestMergeIntervals(t *testing.T) {
	for _, tc := range []struct {
		name     string
		input    []interval
		expected []interval
	}{
		{
			name:     "none",
			input:    nil,
			expected: nil,
		},
		{
			name: "one",
			input: []interval{
				mkinterval(0, 1),
			},
			expected: []interval{
				mkinterval(0, 1),
			},
		},
		{
			name: "unstarted",
			input: []interval{
				mkinterval(0, 1),
				{nil, nil},
			},
			expected: []interval{
				mkinterval(0, 1),
			},
		},
		{
			name: "equal",
			input: []interval{
				mkinterval(2, 4),
				mkinterval(2, 4),
			},
			expected: []interval{
				mkinterval(2, 4),
			},
		},
		{
			name: "no overlap",
			input: []interval{
				mkinterval(0, 1),
				mkinterval(2, 3),
				mkinterval(7, 8),
			},
			expected: []interval{
				mkinterval(0, 1),
				mkinterval(2, 3),
				mkinterval(7, 8),
			},
		},
		{
			name: "subsumed",
			input: []interval{
				mkinterval(0, 10),
				mkinterval(1, 2),
				mkinterval(4, 9),
				mkinterval(9, 10),
			},
			expected: []interval{
				mkinterval(0, 10),
			},
		},
		{
			name: "partial overlaps",
			input: []interval{
				mkinterval(0, 3),
				mkinterval(2, 5),
				mkinterval(4, 8),
				mkinterval(10, 12),
				mkinterval(11, 14),
			},
			expected: []interval{
				mkinterval(0, 8),
				mkinterval(10, 14),
			},
		},
		{
			name: "joined",
			input: []interval{
				mkinterval(0, 2),
				mkinterval(2, 4),
				mkinterval(4, 6),
				mkinterval(8, 10),
				mkinterval(10, 12),
				mkinterval(11, 12),
				mkinterval(11, 14),
			},
			expected: []interval{
				mkinterval(0, 6),
				mkinterval(8, 14),
			},
		},
		{
			name: "open interval",
			input: []interval{
				mkinterval(0, 5),
				mkOpenInterval(6),
			},
			expected: []interval{
				mkinterval(0, 5),
				mkOpenInterval(6),
			},
		},
		{
			name: "open interval with overlaps",
			input: []interval{
				mkOpenInterval(1),
				mkinterval(3, 5),
			},
			expected: []interval{
				mkOpenInterval(1),
			},
		},
		{
			name: "complex",
			input: []interval{
				mkinterval(0, 2),
				mkinterval(1, 4),
				mkinterval(1, 4),
				mkinterval(1, 5),
				{nil, nil},
				mkinterval(6, 20),
				mkinterval(8, 10),
				mkinterval(8, 10),
				mkinterval(9, 10),
				mkinterval(12, 14),
				mkinterval(19, 21),
				mkinterval(30, 31),
				mkinterval(32, 35),
				{nil, nil},
				mkOpenInterval(33),
			},
			expected: []interval{
				mkinterval(0, 5),
				mkinterval(6, 21),
				mkinterval(30, 31),
				mkOpenInterval(32),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.expected, mergeIntervals(tc.input))
		})
	}
}

func runDisplayEvents(t *testing.T, d Display) {
	t.Helper()
	now := time.Now()
	later := now.Add(100 * time.Millisecond)

	ch := make(chan *client.SolveStatus, 4)
	ch <- &client.SolveStatus{
		Vertexes: []*client.Vertex{
			{
				Digest:    digest.FromString("v1"),
				Name:      "RUN echo hi",
				Started:   &now,
				Completed: &later,
			},
			{
				Digest:    digest.FromString("v2"),
				Name:      "RUN fail",
				Started:   &now,
				Completed: &later,
				Error:     "exit code 1",
			},
			{
				Digest:    digest.FromString("v3"),
				Name:      "RUN skip",
				Started:   &now,
				Completed: &later,
				Skipped:   true,
			},
		},
		Warnings: []*client.VertexWarning{
			{
				Vertex: digest.FromString("v1"),
				Short:  []byte("deprecated flag"),
			},
		},
		Logs: []*client.VertexLog{
			{
				Vertex:    digest.FromString("v1"),
				Timestamp: now,
				Data:      []byte("hello\n"),
			},
		},
	}
	close(ch)

	_, err := d.UpdateFrom(context.Background(), ch)
	require.NoError(t, err)
}

func TestColorModeNonTerminal(t *testing.T) {
	var buf bytes.Buffer
	d, err := NewDisplay(&buf, ColorMode)
	require.NoError(t, err)

	runDisplayEvents(t, d)

	out := buf.String()
	require.Contains(t, out, "#1 RUN echo hi")
	require.Contains(t, out, "#1 DONE")
	require.Contains(t, out, "#2 ERROR: exit code 1")
	require.Contains(t, out, "#3 SKIPPED")
	require.NotContains(t, out, "\x1b[")
}

func TestColorModeTerminal(t *testing.T) {
	master, slavePath, err := console.NewPty()
	require.NoError(t, err)
	defer master.Close()

	slave, err := os.OpenFile(slavePath, os.O_RDWR, 0)
	require.NoError(t, err)
	defer slave.Close()

	var buf bytes.Buffer
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		_, _ = io.Copy(&buf, master)
	}()

	d, err := NewDisplay(slave, ColorMode)
	require.NoError(t, err)
	runDisplayEvents(t, d)

	_ = slave.Close()
	<-readDone

	out := buf.String()
	require.Contains(t, out, aec.Apply("#1 RUN echo hi", colorRun))
	require.Contains(t, out, aec.Apply("#1 WARN: deprecated flag", colorWarning))
	require.Contains(t, out, aec.Apply("#2 ERROR: exit code 1", colorError))
	require.Contains(t, out, aec.Apply("#3 SKIPPED", colorCancel))
}

func TestPlainDisplayColorDisabled(t *testing.T) {
	origRun, origCancel, origWarn, origErr := colorRun, colorCancel, colorWarning, colorError
	colorRun, colorCancel, colorWarning, colorError = nil, nil, nil, nil
	defer func() {
		colorRun, colorCancel, colorWarning, colorError = origRun, origCancel, origWarn, origErr
	}()

	var buf bytes.Buffer
	d := newPlainDisplay(&buf, withColor(true))
	runDisplayEvents(t, d)

	require.NotContains(t, buf.String(), "\x1b[")
}
