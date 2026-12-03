package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/moby/buildkit/util/testutil/integration"
	"github.com/stretchr/testify/require"
)

func TestGracefulTermination(t *testing.T) {
	const daemonRootEnv = "BUILDKIT_TEST_SHUTDOWN_ROOT"
	if root := os.Getenv(daemonRootEnv); root != "" {
		os.Args = []string{"buildkitd", "--config", "/dev/null", "--root", filepath.Join(root, "state"),
			"--addr", "unix://" + filepath.Join(root, "buildkitd.sock"), "--oci-worker=true",
			"--oci-worker-snapshotter=native", "--oci-worker-net=host", "--containerd-worker=false", "--cdi-disabled"}
		main()
		return
	}
	if os.Geteuid() != 0 || !validOCIBinary() {
		t.Skip("requires mapped root and an OCI runtime")
	}

	root := t.TempDir()
	ctx, cancel := context.WithTimeoutCause(t.Context(), 20*time.Second, context.DeadlineExceeded)
	defer cancel()
	executable, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestGracefulTermination$")
	cmd.Env = append(cmd.Environ(), daemonRootEnv+"="+root)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	require.NoError(t, cmd.Start())
	done := make(chan struct{})
	var exitErr error
	go func() {
		exitErr = cmd.Wait()
		close(done)
	}()
	defer func() {
		cancel()
		<-done
		if t.Failed() {
			t.Log(output.String())
		}
	}()

	require.NoError(t, integration.WaitSocket(filepath.Join(root, "buildkitd.sock"), 10*time.Second, nil, done))
	require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
	<-done
	require.NoError(t, exitErr)
	require.Contains(t, output.String(), "stopping server")
}
