package dockerfile

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/containerd/continuity/fs/fstest"
	"github.com/moby/buildkit/client"
	"github.com/moby/buildkit/frontend/dockerui"
	"github.com/moby/buildkit/util/testutil/integration"
	digest "github.com/opencontainers/go-digest"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	"github.com/tonistiigi/fsutil"
	"golang.org/x/sync/errgroup"
)

func testDockerignore(t *testing.T, sb integration.Sandbox) {
	f := getFrontend(t, sb)

	dockerfile := []byte(integration.UnixOrWindows(
		`
FROM scratch
COPY . .
`,
		`
FROM nanoserver
COPY . .
`,
	))

	dockerignore := []byte(`
ba*
Dockerfile
!bay
.dockerignore
`)

	dir := integration.Tmpdir(
		t,
		fstest.CreateFile("Dockerfile", dockerfile, 0600),
		fstest.CreateFile("foo", []byte(`foo-contents`), 0600),
		fstest.CreateFile("bar", []byte(`bar-contents`), 0600),
		fstest.CreateFile("baz", []byte(`baz-contents`), 0600),
		fstest.CreateFile("bay", []byte(`bay-contents`), 0600),
		fstest.CreateFile(".dockerignore", dockerignore, 0600),
	)

	c, err := client.New(sb.Context(), sb.Address())
	require.NoError(t, err)
	defer c.Close()

	destDir := t.TempDir()

	_, err = f.Solve(sb.Context(), c, client.SolveOpt{
		Exports: []client.ExportEntry{
			{
				Type:      client.ExporterLocal,
				OutputDir: destDir,
			},
		},
		LocalMounts: map[string]fsutil.FS{
			dockerui.DefaultLocalNameDockerfile: dir,
			dockerui.DefaultLocalNameContext:    dir,
		},
	}, nil)
	require.NoError(t, err)

	dt, err := os.ReadFile(filepath.Join(destDir, "foo"))
	require.NoError(t, err)
	require.Equal(t, "foo-contents", string(dt))

	_, err = os.Stat(filepath.Join(destDir, ".dockerignore"))
	require.Error(t, err)
	require.True(t, errors.Is(err, os.ErrNotExist))

	_, err = os.Stat(filepath.Join(destDir, "Dockerfile"))
	require.Error(t, err)
	require.True(t, errors.Is(err, os.ErrNotExist))

	_, err = os.Stat(filepath.Join(destDir, "bar"))
	require.Error(t, err)
	require.True(t, errors.Is(err, os.ErrNotExist))

	_, err = os.Stat(filepath.Join(destDir, "baz"))
	require.Error(t, err)
	require.True(t, errors.Is(err, os.ErrNotExist))

	dt, err = os.ReadFile(filepath.Join(destDir, "bay"))
	require.NoError(t, err)
	require.Equal(t, "bay-contents", string(dt))
}

func testDockerignoreProgress(t *testing.T, sb integration.Sandbox) {
	integration.SkipOnPlatform(t, "windows")
	if sb.DockerAddress() != "" {
		t.Skip("requires a daemon with frontend logging support")
	}
	f := getFrontend(t, sb)
	var prefix string
	switch f := f.(type) {
	case *builtinFrontend:
		prefix = "[frontend dockerfile.v0] "
	case *clientFrontend:
		prefix = "[frontend client] "
	case *gatewayFrontend:
		prefix = "[frontend " + f.gw + "] "
	}
	c, err := client.New(sb.Context(), sb.Address())
	require.NoError(t, err)
	defer c.Close()

	dockerfile := []byte("FROM scratch\nCOPY . /src/\nCOPY --from=assets . /assets/\n")
	dir := integration.Tmpdir(t,
		fstest.CreateFile("Dockerfile", dockerfile, 0600),
		fstest.CreateFile(".dockerignore", []byte("# comment\r\n\r\n/tmp/\r\n!tmp/keep\r\n"), 0600),
		fstest.CreateDir("sub", 0700),
		fstest.CreateFile("sub/alt.Dockerfile", dockerfile, 0600),
		fstest.CreateFile("sub/alt.Dockerfile.dockerignore", []byte("*.log\n"), 0600),
		fstest.CreateFile("empty.Dockerfile", dockerfile, 0600),
		fstest.CreateFile("empty.Dockerfile.dockerignore", []byte("# no rules\n"), 0600),
		fstest.CreateFile("linked.Dockerfile", dockerfile, 0600),
		fstest.Symlink("private", "linked.Dockerfile.dockerignore"),
		fstest.CreateFile("private", []byte("do-not-log\n"), 0600),
		fstest.CreateFile("do-not-log", nil, 0600),
	)
	assets := integration.Tmpdir(t,
		fstest.CreateFile(".dockerignore", []byte("*.bak\n"), 0600),
		fstest.CreateFile("logo", nil, 0600),
	)

	for _, tc := range []struct {
		filename string
		patterns string
	}{
		{
			filename: "Dockerfile",
			patterns: "patterns from .dockerignore\ntmp\n!tmp/keep\n",
		},
		{
			filename: "sub/alt.Dockerfile",
			patterns: "patterns from sub/alt.Dockerfile.dockerignore\n*.log\n",
		},
		{
			filename: "empty.Dockerfile",
		},
		{
			filename: "linked.Dockerfile",
		},
	} {
		t.Run(tc.filename, func(t *testing.T) {
			dest := t.TempDir()
			ch := make(chan *client.SolveStatus)
			eg, ctx := errgroup.WithContext(sb.Context())
			eg.Go(func() error {
				_, err := f.Solve(ctx, c, client.SolveOpt{
					FrontendAttrs: map[string]string{
						"filename":       tc.filename,
						"context:assets": "local:assets",
					},
					LocalMounts: map[string]fsutil.FS{
						dockerui.DefaultLocalNameDockerfile: dir,
						dockerui.DefaultLocalNameContext:    dir,
						"assets":                            assets,
					},
					Exports: []client.ExportEntry{{Type: client.ExporterLocal, OutputDir: dest}},
				}, ch)
				return err
			})
			names := map[digest.Digest]string{}
			logs := map[digest.Digest]string{}
			for st := range ch {
				for _, v := range st.Vertexes {
					if strings.Contains(v.Name, "patterns from ") {
						names[v.Digest] = v.Name
					}
				}
				for _, l := range st.Logs {
					logs[l.Vertex] += string(l.Data)
				}
			}
			require.NoError(t, eg.Wait())
			var got []string
			for id, name := range names {
				got = append(got, name+"\n"+logs[id])
			}
			want := []string{prefix + "patterns from .dockerignore for context assets\n*.bak\n"}
			if tc.patterns != "" {
				want = append(want, prefix+tc.patterns)
			}
			require.ElementsMatch(t, want, got)
			if tc.filename == "linked.Dockerfile" {
				require.NoFileExists(t, filepath.Join(dest, "src", "do-not-log"))
			} else {
				require.FileExists(t, filepath.Join(dest, "src", "do-not-log"))
			}
		})
	}
}

func testDockerignoreInvalid(t *testing.T, sb integration.Sandbox) {
	f := getFrontend(t, sb)

	dockerfile := []byte(integration.UnixOrWindows(
		`
FROM scratch
COPY . .
`,
		`
FROM nanoserver
COPY . .
`,
	))

	dir := integration.Tmpdir(
		t,
		fstest.CreateFile("Dockerfile", dockerfile, 0600),
		fstest.CreateFile(".dockerignore", []byte("!\n"), 0600),
	)

	ctx, cancel := context.WithCancelCause(sb.Context())
	ctx, _ = context.WithTimeoutCause(ctx, 15*time.Second, errors.WithStack(context.DeadlineExceeded)) //nolint:govet
	defer func() { cancel(errors.WithStack(context.Canceled)) }()

	c, err := client.New(ctx, sb.Address())
	require.NoError(t, err)
	defer c.Close()

	_, err = f.Solve(ctx, c, client.SolveOpt{
		LocalMounts: map[string]fsutil.FS{
			dockerui.DefaultLocalNameDockerfile: dir,
			dockerui.DefaultLocalNameContext:    dir,
		},
	}, nil)
	// err is either the expected error due to invalid dockerignore or error from the timeout
	require.Error(t, err)
	select {
	case <-ctx.Done():
		t.Fatal("timed out")
	default:
	}
}

func testDockerignoreOverride(t *testing.T, sb integration.Sandbox) {
	f := getFrontend(t, sb)
	dockerfile := []byte(integration.UnixOrWindows(
		`
FROM busybox
COPY . .
RUN [ -f foo ] && [ ! -f bar ]
`,
		`
FROM nanoserver
COPY . .
RUN if exist foo (if not exist bar (exit 0) else (exit 1))
`,
	))

	ignore := []byte(`
bar
`)

	dockerfile2 := []byte(integration.UnixOrWindows(
		`
FROM busybox
COPY . .
RUN [ ! -f foo ] && [ -f bar ]
`,
		`
FROM nanoserver
COPY . .
RUN if not exist foo (if exist bar (exit 0) else (exit 1))
`,
	))

	ignore2 := []byte(`
foo
`)

	dir := integration.Tmpdir(
		t,
		fstest.CreateFile("Dockerfile", dockerfile, 0600),
		fstest.CreateFile("Dockerfile.dockerignore", ignore, 0600),
		fstest.CreateFile("Dockerfile2", dockerfile2, 0600),
		fstest.CreateFile("Dockerfile2.dockerignore", ignore2, 0600),
		fstest.CreateFile("foo", []byte("contents0"), 0600),
		fstest.CreateFile("bar", []byte("contents0"), 0600),
	)

	c, err := client.New(sb.Context(), sb.Address())
	require.NoError(t, err)
	defer c.Close()

	_, err = f.Solve(sb.Context(), c, client.SolveOpt{
		LocalMounts: map[string]fsutil.FS{
			dockerui.DefaultLocalNameDockerfile: dir,
			dockerui.DefaultLocalNameContext:    dir,
		},
	}, nil)
	require.NoError(t, err)

	_, err = f.Solve(sb.Context(), c, client.SolveOpt{
		FrontendAttrs: map[string]string{
			"filename": "Dockerfile2",
		},
		LocalMounts: map[string]fsutil.FS{
			dockerui.DefaultLocalNameDockerfile: dir,
			dockerui.DefaultLocalNameContext:    dir,
		},
	}, nil)
	require.NoError(t, err)
}
