package main

import (
	"context"
	"errors"
	"net"
	"os"
	"testing"
	"time"

	"github.com/moby/buildkit/cmd/buildkitd/config"
	"github.com/moby/buildkit/util/appcontext"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"
	"google.golang.org/grpc"
)

func TestApplyMainFlagsProxyNetwork(t *testing.T) {
	cfg := config.Config{}
	err := runApplyMainFlags(t, []string{"--proxy-network"}, &cfg)
	require.NoError(t, err)
	require.True(t, cfg.ProxyNetwork)
}

func TestApplyMainFlagsProxyNetworkOverridesConfig(t *testing.T) {
	cfg := config.Config{ProxyNetwork: true}
	err := runApplyMainFlags(t, []string{"--proxy-network=false"}, &cfg)
	require.NoError(t, err)
	require.False(t, cfg.ProxyNetwork)
}

func runApplyMainFlags(t *testing.T, args []string, cfg *config.Config) error {
	t.Helper()

	cmd := &cli.Command{
		Name: "buildkitd",
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name: "proxy-network",
			},
		},
		Action: func(_ context.Context, cmd *cli.Command) error {
			return applyMainFlags(cmd, cfg, nil)
		},
	}
	return cmd.Run(t.Context(), append([]string{"buildkitd"}, args...))
}

func TestConfigFlag(t *testing.T) {
	// Clear any ambient value so the default case is deterministic.
	if v, ok := os.LookupEnv("BUILDKITD_CONFIG"); ok {
		require.NoError(t, os.Unsetenv("BUILDKITD_CONFIG"))
		t.Cleanup(func() { os.Setenv("BUILDKITD_CONFIG", v) }) //nolint:usetesting // cannot use t.Setenv for unsetting env-vars.
	}

	testCases := []struct {
		name     string
		env      string
		args     []string
		expected string
	}{
		{
			name:     "default",
			expected: defaultConfigPath(),
		},
		{
			name:     "flag",
			args:     []string{"--config", "/tmp/flag.toml"},
			expected: "/tmp/flag.toml",
		},
		{
			name:     "env",
			env:      "/tmp/env.toml",
			expected: "/tmp/env.toml",
		},
		{
			name:     "flag overrides env",
			env:      "/tmp/env.toml",
			args:     []string{"--config", "/tmp/flag.toml"},
			expected: "/tmp/flag.toml",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.env != "" {
				t.Setenv("BUILDKITD_CONFIG", tc.env)
			}
			require.Equal(t, tc.expected, runConfigFlag(t, tc.args))
		})
	}
}

func runConfigFlag(t *testing.T, args []string) string {
	t.Helper()

	var configPath string
	cmd := &cli.Command{
		Name: "buildkitd",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    "config",
				Value:   defaultConfigPath(),
				Sources: cli.EnvVars("BUILDKITD_CONFIG"),
			},
		},
		Action: func(_ context.Context, cmd *cli.Command) error {
			configPath = cmd.String("config")
			return nil
		},
	}
	require.NoError(t, cmd.Run(t.Context(), append([]string{"buildkitd"}, args...)))
	return configPath
}

func TestServeGRPCPreservesListenerError(t *testing.T) {
	t.Setenv("NOTIFY_SOCKET", "")
	ctx, timeout := context.WithTimeoutCause(t.Context(), 10*time.Second, errors.New("timed out waiting for listener shutdown"))
	defer timeout()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	var lc net.ListenConfig
	failed, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	require.NoError(t, failed.Close())
	stopped := make(chan struct{})
	healthy, err := lc.Listen(ctx, "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	// gRPC closes the failed listener after Accept returns net.ErrClosed.
	// Keep the other listener open until the simulated termination signal.
	go func() {
		select {
		case <-stopped:
			cancel(appcontext.ErrTerminated)
		case <-ctx.Done():
		}
	}()
	err = serveGRPC(ctx, cancel, grpc.NewServer(), []net.Listener{
		&notifyCloseListener{Listener: failed, closed: stopped},
		healthy,
	})
	require.ErrorIs(t, context.Cause(ctx), appcontext.ErrTerminated)
	require.ErrorIs(t, err, net.ErrClosed)
}

type notifyCloseListener struct {
	net.Listener
	closed chan struct{}
}

func (l *notifyCloseListener) Close() error {
	close(l.closed)
	return l.Listener.Close()
}
