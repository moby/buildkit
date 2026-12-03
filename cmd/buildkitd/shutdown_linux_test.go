package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/moby/buildkit/client"
	"github.com/stretchr/testify/require"
)

func TestBuildkitdSignalExit(t *testing.T) {
	if testing.Short() || os.Getenv("SKIP_INTEGRATION_TESTS") == "1" {
		t.Skip("skipping integration test")
	}
	if os.Geteuid() != 0 {
		t.Skip("requires root")
	}
	buildkitd, err := exec.LookPath("buildkitd")
	if err != nil {
		t.Skip("requires buildkitd")
	}
	if _, err := exec.LookPath("buildkit-runc"); err != nil {
		if _, err := exec.LookPath("runc"); err != nil {
			t.Skip("requires buildkit-runc or runc")
		}
	}

	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		t.Run(sig.String(), func(t *testing.T) {
			testBuildkitdSignalExit(t, t.TempDir(), sig, nil, buildkitd)
		})
	}

	t.Run("rootless", func(t *testing.T) {
		idpair := os.Getenv("BUILDKIT_INTEGRATION_ROOTLESS_IDPAIR")
		if idpair == "" {
			t.Skip("requires a configured rootless user")
		}
		var uid, gid uint32
		_, err := fmt.Sscanf(idpair, "%d:%d", &uid, &gid)
		require.NoError(t, err)
		require.NotZero(t, uid)
		require.NotZero(t, gid)

		// The rootless user cannot traverse the parent of t.TempDir().
		dir, err := os.MkdirTemp("", "buildkitd-rootless") //nolint:usetesting
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
		require.NoError(t, os.Chown(dir, int(uid), int(gid)))

		attrs := &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: gid}}
		testBuildkitdSignalExit(t, dir, syscall.SIGTERM, attrs, "rootlesskit", buildkitd, "--oci-worker-no-process-sandbox")
	})
}

func testBuildkitdSignalExit(t *testing.T, dir string, sig syscall.Signal, attrs *syscall.SysProcAttr, command ...string) {
	t.Helper()
	addr := "unix://" + filepath.Join(dir, "buildkitd.sock")

	ctx, cancel := context.WithTimeoutCause(t.Context(), 30*time.Second, errors.New("timed out waiting for buildkitd signal test"))
	defer cancel()

	cmd := exec.CommandContext(ctx, command[0], command[1:]...) //nolint:gosec // Test commands are buildkitd and rootlesskit.
	cmd.Args = append(cmd.Args,
		"--config", os.DevNull,
		"--root", filepath.Join(dir, "root"),
		"--addr", addr,
		"--otel-socket-path", filepath.Join(dir, "otel.sock"),
		"--oci-worker=true",
		"--oci-worker-snapshotter=native",
		"--containerd-worker=false",
	)
	cmd.WaitDelay = 5 * time.Second
	cmd.SysProcAttr = attrs
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + dir,
		"XDG_RUNTIME_DIR=" + dir,
		"GOCOVERDIR=" + os.Getenv("GOCOVERDIR"),
	}
	cmd.Stdout = t.Output()
	cmd.Stderr = cmd.Stdout
	require.NoError(t, cmd.Start())

	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})

	c, err := client.New(ctx, addr)
	require.NoError(t, err)
	defer c.Close()
	require.NoError(t, c.Wait(ctx))
	require.NoError(t, cmd.Process.Signal(sig))
	require.NoError(t, cmd.Wait())
}
