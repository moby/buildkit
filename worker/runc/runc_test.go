//go:build linux

package runc

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	ctdsnapshot "github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/plugins/snapshots/overlay"
	"github.com/moby/buildkit/cache"
	"github.com/moby/buildkit/client"
	"github.com/moby/buildkit/executor"
	"github.com/moby/buildkit/executor/oci"
	"github.com/moby/buildkit/identity"
	"github.com/moby/buildkit/session"
	"github.com/moby/buildkit/snapshot"
	"github.com/moby/buildkit/util/iohelper"
	"github.com/moby/buildkit/util/network/netproviders"
	"github.com/moby/buildkit/worker/base"
	"github.com/moby/buildkit/worker/tests"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	defer tests.RunMirror()()
	m.Run()
}

func newWorkerOpt(t *testing.T, processMode oci.ProcessMode) base.WorkerOpt {
	return newWorkerOptWithBinary(t, processMode, false, "")
}

func newWorkerOptWithBinary(t *testing.T, processMode oci.ProcessMode, rootless bool, binary string) base.WorkerOpt {
	tmpdir := t.TempDir()

	snFactory := SnapshotterFactory{
		Name: "overlayfs",
		New: func(root string) (ctdsnapshot.Snapshotter, error) {
			return overlay.NewSnapshotter(root)
		},
	}
	workerOpt, err := NewWorkerOpt(tmpdir, snFactory, rootless, processMode, nil, nil, netproviders.Opt{Mode: "host"}, nil, binary, "", false, nil, "", "", nil)
	require.NoError(t, err)

	return workerOpt
}

func checkRequirement(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("requires root")
	}

	if _, err := exec.LookPath("runc"); err != nil {
		if _, err := exec.LookPath("buildkit-runc"); err != nil {
			t.Skipf("no runc found: %s", err.Error())
		}
	}
}

func TestRuncWorker(t *testing.T) {
	t.Parallel()
	checkRequirement(t)

	workerOpt := newWorkerOpt(t, oci.ProcessSandbox)
	w, err := base.NewWorker(t.Context(), workerOpt)
	require.NoError(t, err)

	ctx := tests.NewCtx("buildkit-test")
	sm, err := session.NewManager()
	require.NoError(t, err)
	snap := tests.NewBusyboxSourceSnapshot(ctx, t, w, sm)

	mounts, err := snap.Mount(ctx, true, nil)
	require.NoError(t, err)

	lm := snapshot.LocalMounter(mounts)

	target, err := lm.Mount()
	require.NoError(t, err)

	f, err := os.Open(target)
	require.NoError(t, err)

	names, err := f.Readdirnames(-1)
	require.NoError(t, err)
	require.Greater(t, len(names), 5)

	err = f.Close()
	require.NoError(t, err)

	lm.Unmount()
	require.NoError(t, err)

	du, err := w.CacheMgr.DiskUsage(ctx, client.DiskUsageInfo{})
	require.NoError(t, err)

	// for _, d := range du {
	// 	t.Logf("du: %+v\n", d)
	// }

	for _, d := range du {
		require.GreaterOrEqual(t, d.Size, int64(8192))
	}

	meta := executor.Meta{
		Args: []string{"/bin/sh", "-c", "mkdir /run && echo \"foo\" > /run/bar"},
		Cwd:  "/",
	}

	stderr := bytes.NewBuffer(nil)
	_, err = w.WorkerOpt.Executor.Run(ctx, "", execMount(snap, true), nil, executor.ProcessInfo{Meta: meta, Stderr: &iohelper.NopWriteCloser{Writer: stderr}}, nil)
	require.Error(t, err) // Read-only root
	// typical error is like `mkdir /.../rootfs/proc: read-only file system`.
	// make sure the error is caused before running `echo foo > /bar`.
	require.Contains(t, stderr.String(), "read-only file system")

	root, err := w.CacheMgr.New(ctx, snap, nil, cache.CachePolicyRetain)
	require.NoError(t, err)

	_, err = w.WorkerOpt.Executor.Run(ctx, "", execMount(root, false), nil, executor.ProcessInfo{Meta: meta, Stderr: &iohelper.NopWriteCloser{Writer: stderr}}, nil)
	require.NoError(t, err)

	meta = executor.Meta{
		Args: []string{"/bin/ls", "/etc/resolv.conf"},
		Cwd:  "/",
	}

	_, err = w.WorkerOpt.Executor.Run(ctx, "", execMount(root, false), nil, executor.ProcessInfo{Meta: meta, Stderr: &iohelper.NopWriteCloser{Writer: stderr}}, nil)
	require.NoError(t, err)

	rf, err := root.Commit(ctx)
	require.NoError(t, err)

	mounts, err = rf.Mount(ctx, true, nil)
	require.NoError(t, err)

	lm = snapshot.LocalMounter(mounts)

	target, err = lm.Mount()
	require.NoError(t, err)

	// verifies fix for issue https://github.com/moby/buildkit/issues/429
	dt, err := os.ReadFile(filepath.Join(target, "run", "bar"))

	require.NoError(t, err)
	require.Equal(t, "foo\n", string(dt))

	lm.Unmount()
	require.NoError(t, err)

	err = rf.Release(ctx)
	require.NoError(t, err)

	err = snap.Release(ctx)
	require.NoError(t, err)

	retry := 0
	var du2 []*client.UsageInfo
	for {
		du2, err = w.CacheMgr.DiskUsage(ctx, client.DiskUsageInfo{})
		require.NoError(t, err)
		if len(du2)-len(du) != 1 && retry == 0 {
			t.Logf("invalid expected size: du1: %+v du2: %+v", formatDiskUsage(du), formatDiskUsage(du2))
			time.Sleep(300 * time.Millisecond) // make race non-fatal if it fixes itself
			retry++
			continue
		}
		break
	}
	require.Equal(t, 1, len(du2)-len(du), "du1: %+v du2: %+v", formatDiskUsage(du), formatDiskUsage(du2))
}

func formatDiskUsage(du []*client.UsageInfo) string {
	buf := new(bytes.Buffer)
	for _, d := range du {
		fmt.Fprintf(buf, "%+v ", d)
	}
	return buf.String()
}

func TestRuncWorkerNoProcessSandbox(t *testing.T) {
	t.Parallel()
	checkRequirement(t)

	workerOpt := newWorkerOpt(t, oci.NoProcessSandbox)
	w, err := base.NewWorker(t.Context(), workerOpt)
	require.NoError(t, err)

	ctx := tests.NewCtx("buildkit-test")
	sm, err := session.NewManager()
	require.NoError(t, err)
	snap := tests.NewBusyboxSourceSnapshot(ctx, t, w, sm)
	root, err := w.CacheMgr.New(ctx, snap, nil)
	require.NoError(t, err)

	// ensure the procfs is shared
	selfPID := os.Getpid()
	selfCmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", selfPID))
	require.NoError(t, err)
	meta := executor.Meta{
		Args: []string{"/bin/cat", fmt.Sprintf("/proc/%d/cmdline", selfPID)},
		Cwd:  "/",
	}
	stdout := bytes.NewBuffer(nil)
	stderr := bytes.NewBuffer(nil)
	_, err = w.WorkerOpt.Executor.Run(ctx, "", execMount(root, false), nil, executor.ProcessInfo{Meta: meta, Stdout: &iohelper.NopWriteCloser{Writer: stdout}, Stderr: &iohelper.NopWriteCloser{Writer: stderr}}, nil)
	require.NoError(t, err, "stdout=%q, stderr=%q", stdout.String(), stderr.String())
	require.Equal(t, string(selfCmdline), stdout.String())
}

func TestRuncWorkerNoProcessSandboxSessionKeyring(t *testing.T) {
	t.Parallel()
	checkRequirement(t)

	workerOpt := newWorkerOpt(t, oci.NoProcessSandbox)
	w, err := base.NewWorker(t.Context(), workerOpt)
	require.NoError(t, err)

	ctx := tests.NewCtx("buildkit-test")
	sm, err := session.NewManager()
	require.NoError(t, err)
	snap := tests.NewBusyboxSourceSnapshot(ctx, t, w, sm)
	root, err := w.CacheMgr.New(ctx, snap, nil)
	require.NoError(t, err)

	id := identity.NewID()
	meta := executor.Meta{
		Args: []string{"/bin/cat", "/proc/keys"},
		Cwd:  "/",
	}
	stdout := bytes.NewBuffer(nil)
	stderr := bytes.NewBuffer(nil)
	_, err = w.WorkerOpt.Executor.Run(ctx, id, execMount(root, false), nil, executor.ProcessInfo{Meta: meta, Stdout: &iohelper.NopWriteCloser{Writer: stdout}, Stderr: &iohelper.NopWriteCloser{Writer: stderr}}, nil)
	require.NoError(t, err, "stdout=%q, stderr=%q", stdout.String(), stderr.String())
	// runc names the session keyring it creates for a container "_ses.<id>".
	require.NotContains(t, stdout.String(), "_ses."+id)
}

func TestRuncWorkerExec(t *testing.T) {
	t.Parallel()
	checkRequirement(t)

	workerOpt := newWorkerOpt(t, oci.ProcessSandbox)
	w, err := base.NewWorker(t.Context(), workerOpt)
	require.NoError(t, err)

	tests.TestWorkerExec(t, w)
}

func TestRuncWorkerExecFailures(t *testing.T) {
	t.Parallel()
	checkRequirement(t)

	workerOpt := newWorkerOpt(t, oci.ProcessSandbox)
	w, err := base.NewWorker(t.Context(), workerOpt)
	require.NoError(t, err)

	tests.TestWorkerExecFailures(t, w)
}

func TestRuncWorkerCancel(t *testing.T) {
	t.Parallel()
	checkRequirement(t)

	workerOpt := newWorkerOpt(t, oci.ProcessSandbox)
	w, err := base.NewWorker(t.Context(), workerOpt)
	require.NoError(t, err)

	tests.TestWorkerCancel(t, w)
}

func TestRuncWorkerCancelSubprocesses(t *testing.T) {
	t.Parallel()
	checkRequirement(t)

	testCases := []struct {
		name         string
		exec         bool
		killAtStart  bool
		script       string
		expectedErr  string
		expectedLeft int
	}{
		{
			name: "run with ongoing forks",
			script: `
				setsid sh -c 'touch /forks; for i in $(seq 1000); do sleep 600 & done' >/dev/null 2>&1 &
				until [ -e /forks ]; do sleep 0.01; done
				echo ready
				exec sleep 600
			`,
			expectedErr: "exit code: 137",
		},
		{
			name:        "run with exited init",
			script:      "(sleep 0.5; echo ready; sleep 600) &",
			expectedErr: "context canceled",
		},
		{
			name:        "run with SIGKILL at start",
			killAtStart: true,
			script:      "sleep 600",
			expectedErr: "exit code: 137",
		},
		{
			name:        "exec",
			exec:        true,
			script:      "setsid sleep 600 & (sleep 600 &); sleep 0.5; echo ready; wait",
			expectedErr: "exit code: 137",
		},
		{
			name:        "exec with SIGKILL at start",
			exec:        true,
			killAtStart: true,
			script:      "sleep 600",
			expectedErr: "exit code: 137",
		},
		{
			// the daemon is a child of the init process and ends with the container
			name:         "exec with daemon",
			exec:         true,
			script:       "(setsid sleep 600 &); sleep 0.5; echo ready; sleep 600 & wait",
			expectedErr:  "context canceled",
			expectedLeft: 1,
		},
	}

	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			workerOpt := newWorkerOpt(t, oci.ProcessSandbox)
			if !tt.exec {
				workerOpt = newWorkerOptWithBinary(t, oci.NoProcessSandbox, true, runcWithoutCgroups(t))
			}

			w, err := base.NewWorker(t.Context(), workerOpt)
			require.NoError(t, err)

			ctx := tests.NewCtx("buildkit-test")
			sm, err := session.NewManager()
			require.NoError(t, err)
			snap := tests.NewBusyboxSourceSnapshot(ctx, t, w, sm)
			root, err := w.CacheMgr.New(ctx, snap, nil)
			require.NoError(t, err)

			id := identity.NewID()
			env := "TEST_ID=" + identity.NewID()
			stdoutR, stdoutW := io.Pipe()
			signals := make(chan syscall.Signal, 1)
			process := executor.ProcessInfo{
				Meta: executor.Meta{
					Args: []string{"/bin/sh", "-c", tt.script},
					Cwd:  "/",
					Env:  []string{"PATH=/bin", env},
				},
				Stdout: stdoutW,
				Signal: signals,
			}

			start := func(ctx context.Context) error {
				_, err := w.WorkerOpt.Executor.Run(ctx, id, execMount(root, false), nil, process, nil)
				return err
			}

			if tt.exec {
				containerCtx, stopContainer := context.WithCancelCause(ctx)
				started := make(chan struct{})
				stopped := make(chan struct{})
				container := executor.ProcessInfo{
					Meta: executor.Meta{
						Args: []string{"/bin/sleep", "600"},
						Cwd:  "/",
					},
				}
				go func() {
					defer close(stopped)
					w.WorkerOpt.Executor.Run(containerCtx, id, execMount(root, false), nil, container, started)
				}()
				defer func() {
					stopContainer(errors.WithStack(context.Canceled))
					<-stopped
				}()
				<-started

				start = func(ctx context.Context) error {
					return w.WorkerOpt.Executor.Exec(ctx, id, process)
				}
			}

			if tt.killAtStart {
				signals <- syscall.SIGKILL
			}

			ctx, cancel := context.WithCancelCause(ctx)
			defer cancel(errors.WithStack(context.Canceled))
			done := make(chan error, 1)
			go func() {
				err := start(ctx)
				stdoutW.CloseWithError(err)
				done <- err
			}()
			if !tt.killAtStart {
				_, err = bufio.NewReader(stdoutR).ReadString('\n')
				require.NoError(t, err)
				cancel(errors.WithStack(context.Canceled))
			}

			select {
			case err := <-done:
				require.ErrorContains(t, err, tt.expectedErr)
			case <-time.After(30 * time.Second):
				t.Fatal("timeout waiting for the process to return after kill")
			}

			require.Eventually(t, func() bool {
				return countProcesses(env) == tt.expectedLeft
			}, 10*time.Second, 10*time.Millisecond)
		})
	}
}

// runcWithoutCgroups returns the path of a runc that can not write to cgroups,
// as in rootless mode. With them `runc kill` alone ends all processes
func runcWithoutCgroups(t *testing.T) string {
	script := `#!/bin/sh
exec unshare -m sh -c '
mount -o remount,bind,ro none /sys/fs/cgroup &&
exec "$(command -v buildkit-runc || command -v runc)" --rootless=true "$@"
' sh "$@"
`
	path := filepath.Join(t.TempDir(), "runc")
	err := os.WriteFile(path, []byte(script), 0o755) //nolint:gosec // it gets executed
	require.NoError(t, err)
	return path
}

// countProcesses returns how many processes have env in their environment
func countProcesses(env string) (count int) {
	paths, _ := filepath.Glob("/proc/[0-9]*/environ")
	for _, path := range paths {
		dt, err := os.ReadFile(path)
		if err == nil && bytes.Contains(dt, []byte(env)) {
			count++
		}
	}

	return count
}

func execMount(m cache.Mountable, readonly bool) executor.Mount {
	return executor.Mount{Src: &mountable{m: m}, Readonly: readonly}
}

type mountable struct {
	m cache.Mountable
}

func (m *mountable) Mount(ctx context.Context, readonly bool) (snapshot.Mountable, error) {
	return m.m.Mount(ctx, readonly, nil)
}
