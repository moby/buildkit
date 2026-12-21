package llbsolver

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/distribution/reference"
	"github.com/moby/buildkit/client"
	"github.com/moby/buildkit/frontend"
	gw "github.com/moby/buildkit/frontend/gateway/client"
	"github.com/moby/buildkit/frontend/gateway/forwarder"
	"github.com/moby/buildkit/solver"
	"github.com/moby/buildkit/worker"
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
	c := &forwarder.BridgeClient{FrontendLLBBridge: &provenanceBridge{
		llbBridge: &llbBridge{builder: j},
		req:       &frontend.SolveRequest{Frontend: "dockerfile.v0"},
	}}
	var logger gw.Logger = c
	data := []byte("first\nsecond\tline\n")
	require.NoError(t, logger.Log(t.Context(), "[internal] step", data))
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
	require.Equal(t, "[frontend dockerfile.v0] [internal] step", vertex.Name)
	require.NotNil(t, vertex.Started)
	require.NotNil(t, vertex.Completed)
	require.Len(t, logs, 1)
	require.Equal(t, vertex.Digest, logs[0].Vertex)
	require.Equal(t, 1, logs[0].Stream)
	require.Equal(t, "first\nsecond\tline\n", string(logs[0].Data))
}

func TestFrontendLogOrigin(t *testing.T) {
	s := solver.NewSolver(solver.SolverOpt{})
	defer s.Close()
	j, err := s.NewJob("frontend-origin")
	require.NoError(t, err)
	defer j.Discard()

	workers := (&worker.Controller{}).Infos()
	outer := forwarder.NewGatewayForwarder(workers, func(ctx context.Context, c gw.Client) (*gw.Result, error) {
		return c.Solve(ctx, gw.SolveRequest{
			Frontend:    "inner",
			FrontendOpt: map[string]string{frontend.KeySource: "other/image:1"},
		})
	})
	inner := forwarder.NewGatewayForwarder(workers, func(ctx context.Context, c gw.Client) (*gw.Result, error) {
		return gw.NewResult(), c.(gw.Logger).Log(ctx, "nested", nil)
	})
	b := &provenanceBridge{llbBridge: &llbBridge{
		builder:   j,
		frontends: map[string]frontend.Frontend{"outer": outer, "inner": inner},
	}}
	_, err = b.Solve(t.Context(), frontend.SolveRequest{Frontend: "outer"}, "")
	require.NoError(t, err)

	// A gateway source may be overridden by a named context. Only an
	// image resolved by the gateway should appear as an image name.
	gateway := &provenanceBridge{llbBridge: b.llbBridge, req: &frontend.SolveRequest{
		Frontend:    "gateway.v0",
		FrontendOpt: map[string]string{frontend.KeySource: "dockerfile.v0"},
	}}
	require.NoError(t, gateway.LogStep(t.Context(), nil, "named context", nil))
	ref, err := reference.ParseNormalizedNamed("docker.io/docker/dockerfile:1")
	require.NoError(t, err)
	require.NoError(t, gateway.LogStep(t.Context(), ref, "image", nil))
	j.CloseProgress()

	ch := make(chan *client.SolveStatus, 8)
	require.NoError(t, j.Status(t.Context(), ch))
	var names []string
	for st := range ch {
		for _, v := range st.Vertexes {
			if v.Completed != nil {
				names = append(names, v.Name)
			}
		}
	}
	require.ElementsMatch(t, []string{
		"[frontend inner] nested",
		"[frontend gateway.v0] named context",
		"[frontend docker/dockerfile:1] image",
	}, names)
}

func TestFrontendLogValidation(t *testing.T) {
	b := &forwarder.BridgeClient{FrontendLLBBridge: &provenanceBridge{}}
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
	b := &forwarder.BridgeClient{FrontendLLBBridge: &provenanceBridge{llbBridge: &llbBridge{builder: j}}}
	data := bytes.Repeat([]byte("x"), 128<<10-len("[frontend client] a"))
	for range 8 {
		require.NoError(t, b.Log(t.Context(), "a", data))
	}
	require.Equal(t, codes.ResourceExhausted, status.Code(b.Log(t.Context(), "b", nil)))

	b = &forwarder.BridgeClient{FrontendLLBBridge: &provenanceBridge{llbBridge: &llbBridge{builder: j}}}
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
