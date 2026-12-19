package llbsolver

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/moby/buildkit/client"
	gw "github.com/moby/buildkit/frontend/gateway/client"
	"github.com/moby/buildkit/frontend/gateway/forwarder"
	"github.com/moby/buildkit/solver"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestFrontendLog(t *testing.T) {
	s := solver.NewSolver(solver.SolverOpt{})
	defer s.Close()
	j, err := s.NewJob("frontend-log")
	require.NoError(t, err)
	defer j.Discard()

	// Use the same in-process client and bridge as a built-in frontend.
	c := &forwarder.BridgeClient{FrontendLLBBridge: &provenanceBridge{llbBridge: &llbBridge{builder: j}}}
	var logger gw.Logger = c
	data := []byte("first\nsecond\tline\n")
	require.NoError(t, logger.Log(t.Context(), "frontend", data))
	clear(data) // A frontend may reuse its buffer as soon as Log returns.
	j.CloseProgress()

	ch := make(chan *client.SolveStatus, 4)
	require.NoError(t, j.Status(t.Context(), ch))
	var vertex *client.Vertex
	var logs []*client.VertexLog
	for st := range ch {
		for _, v := range st.Vertexes {
			vertex = v
		}
		logs = append(logs, st.Logs...)
	}
	require.NotNil(t, vertex)
	require.Equal(t, "frontend", vertex.Name)
	require.NotNil(t, vertex.Started)
	require.NotNil(t, vertex.Completed)
	require.Len(t, logs, 1)
	require.Equal(t, vertex.Digest, logs[0].Vertex)
	require.Equal(t, 1, logs[0].Stream)
	require.Equal(t, "first\nsecond\tline\n", string(logs[0].Data))
}

func TestFrontendLogValidation(t *testing.T) {
	b := &llbBridge{}
	for _, name := range []string{"", " ", "two\nlines", "escape\x1b", "\xff"} {
		err := b.Log(t.Context(), name, []byte("message"))
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	}
	for _, data := range []string{"\r", "\x1b[2J", "\xff", "\u202e"} {
		err := b.Log(t.Context(), "step", []byte(data))
		require.Equal(t, codes.InvalidArgument, status.Code(err))
	}
	err := b.Log(t.Context(), strings.Repeat("x", 1025), nil)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	err = b.Log(t.Context(), "step", make([]byte, 128<<10+1))
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(context.Canceled)
	require.ErrorIs(t, b.Log(ctx, "step", nil), context.Canceled)
}

func TestFrontendLogLimits(t *testing.T) {
	s := solver.NewSolver(solver.SolverOpt{})
	defer s.Close()
	j, err := s.NewJob("log-limits")
	require.NoError(t, err)
	defer j.Discard()
	defer j.CloseProgress()
	b := &llbBridge{builder: j}
	data := bytes.Repeat([]byte("x"), 128<<10-1)
	for range 8 {
		require.NoError(t, b.Log(t.Context(), "a", data))
	}
	require.Equal(t, codes.ResourceExhausted, status.Code(b.Log(t.Context(), "b", nil)))

	b = &llbBridge{builder: j}
	errs := make(chan error, maxFrontendLogSteps+1)
	for range cap(errs) {
		go func() { errs <- b.Log(t.Context(), "step", nil) }()
	}
	var rejected int
	for range cap(errs) {
		if err := <-errs; err != nil {
			require.Equal(t, codes.ResourceExhausted, status.Code(err))
			rejected++
		}
	}
	require.Equal(t, 1, rejected)
}
