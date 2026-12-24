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

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/content/proxy"
	controlapi "github.com/moby/buildkit/api/services/control"
	"github.com/moby/buildkit/client"
	"github.com/moby/buildkit/client/llb"
	"github.com/moby/buildkit/identity"
	"github.com/moby/buildkit/util/testutil/integration"
	digest "github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

func TestBuildkitdSignalExit(t *testing.T) {
	buildkitd := requireSignalTestBuildkitd(t)
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		t.Run(sig.String(), func(t *testing.T) {
			_, stop := startSignalTestBuildkitd(t, t.TempDir(), nil, buildkitd)
			stop(sig)
		})
	}
}

func TestBuildkitdRootlessSignalExit(t *testing.T) {
	buildkitd := requireSignalTestBuildkitd(t)
	idpair := os.Getenv("BUILDKIT_INTEGRATION_ROOTLESS_IDPAIR")
	if idpair == "" {
		t.Skip("requires a configured rootless user")
	}
	var uid, gid uint32
	_, err := fmt.Sscanf(idpair, "%d:%d", &uid, &gid)
	require.NoError(t, err)
	require.NotZero(t, uid)
	require.NotZero(t, gid)
	if _, err := exec.LookPath("rootlesskit"); err != nil {
		t.Skip("requires rootlesskit")
	}
	if !integration.RootlessSupported(int(uid)) {
		t.Skip("requires unprivileged user namespaces")
	}

	// The rootless user cannot traverse the parent of t.TempDir().
	dir, err := os.MkdirTemp("", "buildkitd-rootless") //nolint:usetesting
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	require.NoError(t, os.Chown(dir, int(uid), int(gid)))

	attrs := &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: gid}}
	_, stop := startSignalTestBuildkitd(t, dir, attrs, "rootlesskit", buildkitd, "--oci-worker-no-process-sandbox")
	stop(syscall.SIGTERM)
}

func TestBuildkitdHistoryTraceOnShutdown(t *testing.T) {
	buildkitd := requireSignalTestBuildkitd(t)
	dir := t.TempDir()
	ctx := t.Context()
	ref := identity.NewID()
	def, err := llb.Scratch().File(llb.Mkfile("file", 0o644, nil)).Marshal(ctx)
	require.NoError(t, err)

	c, stop := startSignalTestBuildkitd(t, dir, nil, buildkitd)
	_, err = c.Solve(ctx, def, client.SolveOpt{Ref: ref}, nil)
	require.NoError(t, err)
	// Stop immediately, without requesting trace finalization from the client.
	stop(syscall.SIGTERM)

	c, stop = startSignalTestBuildkitd(t, dir, nil, buildkitd)
	defer stop(syscall.SIGTERM)
	stream, err := c.ControlClient().ListenBuildHistory(ctx, &controlapi.BuildHistoryRequest{
		Ref:       ref,
		EarlyExit: true,
	})
	require.NoError(t, err)
	event, err := stream.Recv()
	require.NoError(t, err)
	trace := event.GetRecord().GetTrace()
	require.NotNil(t, trace)
	dt, err := content.ReadBlob(ctx, proxy.NewContentStore(c.ContentClient()), ocispecs.Descriptor{
		Digest: digest.Digest(trace.Digest),
		Size:   trace.Size,
	})
	require.NoError(t, err)
	require.NotEmpty(t, dt)
	require.Equal(t, trace.Digest, digest.FromBytes(dt).String())
}

func requireSignalTestBuildkitd(t *testing.T) string {
	t.Helper()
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
	return buildkitd
}

func startSignalTestBuildkitd(t *testing.T, dir string, attrs *syscall.SysProcAttr, command ...string) (*client.Client, func(syscall.Signal)) {
	t.Helper()
	addr := "unix://" + filepath.Join(dir, "buildkitd.sock")

	ctx, cancel := context.WithTimeoutCause(t.Context(), 30*time.Second, errors.New("timed out waiting for buildkitd signal test"))
	t.Cleanup(cancel)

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
	}
	coverDir := os.Getenv("GOCOVERDIR")
	if profile := os.Getenv("GO_TEST_COVERPROFILE"); profile != "" {
		coverDir = filepath.Join(filepath.Dir(profile), "helpers")
	}
	if coverDir != "" {
		// Only the rootless daemon needs a writable staging directory.
		output := coverDir
		if attrs != nil {
			output = dir
		}
		cmd.Env = append(cmd.Env, "GOCOVERDIR="+output)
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
	t.Cleanup(func() { c.Close() })
	require.NoError(t, c.Wait(ctx))
	return c, func(sig syscall.Signal) {
		t.Helper()
		require.NoError(t, cmd.Process.Signal(sig))
		require.NoError(t, cmd.Wait())
		if coverDir != "" && attrs != nil {
			merge := exec.CommandContext(t.Context(), "go", "tool", "covdata", "merge", "-i="+dir, "-o="+coverDir) //nolint:gosec // Paths come from the test harness.
			out, err := merge.CombinedOutput()
			require.NoError(t, err, "%s", out)
		}
	}
}
