package git

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/diff/apply"
	ctdmetadata "github.com/containerd/containerd/v2/core/metadata"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/plugins/content/local"
	"github.com/containerd/containerd/v2/plugins/diff/walking"
	"github.com/containerd/containerd/v2/plugins/snapshots/native"
	"github.com/moby/buildkit/cache"
	"github.com/moby/buildkit/cache/metadata"
	"github.com/moby/buildkit/client"
	"github.com/moby/buildkit/session"
	"github.com/moby/buildkit/snapshot"
	containerdsnapshot "github.com/moby/buildkit/snapshot/containerd"
	"github.com/moby/buildkit/solver"
	"github.com/moby/buildkit/solver/llbsolver/compat"
	"github.com/moby/buildkit/util/gitutil"
	"github.com/moby/buildkit/util/gitutil/gitobject"
	"github.com/moby/buildkit/util/gitutil/gitsign"
	"github.com/moby/buildkit/util/leaseutil"
	"github.com/moby/buildkit/util/progress"
	"github.com/moby/buildkit/util/progress/logs"
	"github.com/moby/buildkit/util/winlayers"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

const signFixturesPathEnv = "BUILDKIT_TEST_SIGN_FIXTURES"

func TestRepeatedFetchSHA1(t *testing.T) {
	testRepeatedFetch(t, false, "sha1")
}
func TestRepeatedFetchKeepGitDirSHA1(t *testing.T) {
	testRepeatedFetch(t, true, "sha1")
}

func TestRepeatedFetchSHA256(t *testing.T) {
	testRepeatedFetch(t, false, "sha256")
}
func TestRepeatedFetchKeepGitDirSHA256(t *testing.T) {
	testRepeatedFetch(t, true, "sha256")
}

func TestGitDefaultObjectFormat(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}

	// Simulate Git 3.0's default without overriding the format selected by BuildKit.
	gitPath, err := exec.LookPath("git")
	require.NoError(t, err)
	binDir := t.TempDir()
	wrapper := fmt.Sprintf("#!/bin/sh\nexec '%s' -c init.defaultObjectFormat=sha256 \"$@\"\n", gitPath)
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "git"), []byte(wrapper), 0700)) //nolint:gosec // the wrapper must be executable
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	for _, format := range []string{"sha1", "sha256"} {
		t.Run(format, func(t *testing.T) {
			ctx := logProgressStreams(t.Context(), t)
			gs := setupGitSource(t, t.TempDir())
			dir := t.TempDir()
			runShell(t, dir,
				"git init -b master --object-format="+format,
				"git -c user.name=test -c user.email=test@example.com commit --allow-empty -m initial",
			)
			remote := serveGitRepo(t, dir)
			out, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "HEAD").Output()
			require.NoError(t, err)
			commit := strings.TrimSpace(string(out))

			for _, bundle := range []bool{false, true} {
				t.Run(fmt.Sprintf("bundle=%t", bundle), func(t *testing.T) {
					id := &GitIdentifier{
						Remote:         remote,
						Ref:            "master",
						Checksum:       commit,
						KeepGitDir:     !bundle,
						CheckoutBundle: bundle,
					}
					g, err := gs.Resolve(ctx, id, nil, nil)
					require.NoError(t, err)
					ref, err := g.Snapshot(ctx, nil)
					require.NoError(t, err)
					defer ref.Release(t.Context())
				})
			}
		})
	}
}

func TestFetchAfterSubmoduleRemovalSHA1(t *testing.T) {
	testFetchAfterSubmoduleRemoval(t, "sha1")
}

func TestFetchAfterSubmoduleRemovalSHA256(t *testing.T) {
	testFetchAfterSubmoduleRemoval(t, "sha256")
}

func TestDebugCommandsSHA1(t *testing.T) {
	testDebugCommands(t, "sha1")
}

func TestDebugCommandsSHA256(t *testing.T) {
	testDebugCommands(t, "sha256")
}

func testRepeatedFetch(t *testing.T, keepGitDir bool, format string) {
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}

	t.Parallel()
	ctx := logProgressStreams(t.Context(), t)

	gs := setupGitSource(t, t.TempDir())

	repo := setupGitRepo(t, format)

	id := &GitIdentifier{Remote: repo.mainURL, KeepGitDir: keepGitDir}

	g, err := gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	key1, pin1, _, done, err := g.CacheKey(ctx, nil, 0)
	require.NoError(t, err)
	require.True(t, done)

	expLen := 40
	if format == "sha256" {
		expLen = 64
	}
	expPinLen := expLen
	if keepGitDir {
		expLen += 4
		require.GreaterOrEqual(t, len(key1), expLen)
	} else {
		require.Equal(t, expLen, len(key1))
	}
	require.Equal(t, expPinLen, len(pin1))

	ref1, err := g.Snapshot(ctx, nil)
	require.NoError(t, err)
	defer ref1.Release(t.Context())

	mount, err := ref1.Mount(ctx, true, nil)
	require.NoError(t, err)

	lm := snapshot.LocalMounter(mount)
	dir, err := lm.Mount()
	require.NoError(t, err)
	defer lm.Unmount()

	dt, err := os.ReadFile(filepath.Join(dir, "def"))
	require.NoError(t, err)

	require.Equal(t, "bar\n", string(dt))

	_, err = os.Lstat(filepath.Join(dir, "ghi"))
	require.ErrorIs(t, err, os.ErrNotExist)

	_, err = os.Lstat(filepath.Join(dir, "sub/subfile"))
	require.ErrorIs(t, err, os.ErrNotExist)

	// second fetch returns same dir
	id = &GitIdentifier{Remote: repo.mainURL, Ref: "master", KeepGitDir: keepGitDir}

	g, err = gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	key2, pin2, _, _, err := g.CacheKey(ctx, nil, 0)
	require.NoError(t, err)

	require.Equal(t, key1, key2)
	require.Equal(t, pin1, pin2)

	ref2, err := g.Snapshot(ctx, nil)
	require.NoError(t, err)
	defer ref2.Release(t.Context())

	require.Equal(t, ref1.ID(), ref2.ID())

	id = &GitIdentifier{Remote: repo.mainURL, Ref: "feature", KeepGitDir: keepGitDir}

	g, err = gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	key3, pin3, _, _, err := g.CacheKey(ctx, nil, 0)
	require.NoError(t, err)
	require.NotEqual(t, key1, key3)
	require.NotEqual(t, pin1, pin3)

	ref3, err := g.Snapshot(ctx, nil)
	require.NoError(t, err)
	defer ref3.Release(t.Context())

	mount, err = ref3.Mount(ctx, true, nil)
	require.NoError(t, err)

	lm = snapshot.LocalMounter(mount)
	dir, err = lm.Mount()
	require.NoError(t, err)
	defer lm.Unmount()

	dt, err = os.ReadFile(filepath.Join(dir, "ghi"))
	require.NoError(t, err)

	require.Equal(t, "baz\n", string(dt))

	dt, err = os.ReadFile(filepath.Join(dir, "sub/subfile"))
	require.NoError(t, err)

	require.Equal(t, "subcontents\n", string(dt))

	// The key should not change regardless to the existence of Checksum
	// https://github.com/moby/buildkit/pull/5975#discussion_r2092206059
	id.Checksum = pin3
	g, err = gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)
	key4, pin4, _, _, err := g.CacheKey(ctx, nil, 0)
	require.NoError(t, err)
	require.Equal(t, key3, key4)
	require.Equal(t, pin3, pin4)
}

func testFetchAfterSubmoduleRemoval(t *testing.T, format string) {
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}

	t.Parallel()
	ctx := logProgressStreams(t.Context(), t)

	gs := setupGitSource(t, t.TempDir())
	repo := setupGitRepo(t, format)

	id := &GitIdentifier{Remote: repo.mainURL, Ref: "feature"}

	g, err := gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	key1, pin1, _, done, err := g.CacheKey(ctx, nil, 0)
	require.NoError(t, err)
	require.True(t, done)

	ref1, err := g.Snapshot(ctx, nil)
	require.NoError(t, err)
	defer ref1.Release(t.Context())

	runShell(t, repo.mainPath,
		"git checkout feature",
		"git submodule deinit -f sub",
		"git rm sub",
		"git commit -m removesub",
	)

	g, err = gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	key2, pin2, _, done, err := g.CacheKey(ctx, nil, 0)
	require.NoError(t, err)
	require.True(t, done)
	require.NotEqual(t, key1, key2)
	require.NotEqual(t, pin1, pin2)

	ref2, err := g.Snapshot(ctx, nil)
	require.NoError(t, err)
	defer ref2.Release(t.Context())

	mount, err := ref2.Mount(ctx, true, nil)
	require.NoError(t, err)

	lm := snapshot.LocalMounter(mount)
	dir, err := lm.Mount()
	require.NoError(t, err)
	defer lm.Unmount()

	dt, err := os.ReadFile(filepath.Join(dir, "ghi"))
	require.NoError(t, err)
	require.Equal(t, "baz\n", string(dt))

	_, err = os.Lstat(filepath.Join(dir, "sub"))
	require.ErrorIs(t, err, os.ErrNotExist)
}

func testDebugCommands(t *testing.T, format string) {
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}

	t.Parallel()
	ctx, logs := captureProgressLogs(t.Context(), t)

	gs := setupGitSource(t, t.TempDir())
	repo := setupGitRepo(t, format)

	id := &GitIdentifier{Remote: repo.mainURL, Ref: "feature", KeepGitDir: true, DebugCommands: true}
	g, err := gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	ref, err := g.Snapshot(ctx, nil)
	require.NoError(t, err)
	defer ref.Release(t.Context())

	_ = mountRef(ctx, t, ref)

	require.Eventually(t, func() bool {
		out := logs.String()
		return strings.Contains(out, "+ git ") && strings.Contains(out, " fetch ") && strings.Contains(out, " checkout ")
	}, 5*time.Second, 50*time.Millisecond)
}

func TestMaintenanceNoDetachSHA1(t *testing.T) {
	testMaintenanceNoDetach(t, "sha1")
}

func TestMaintenanceNoDetachSHA256(t *testing.T) {
	testMaintenanceNoDetach(t, "sha256")
}

// testMaintenanceNoDetach checks that automatic maintenance started by Git
// commands runs in the foreground, so it can not keep writing to a snapshot
// after the command returns. Not parallel: it puts a tracing git wrapper
// first in PATH.
func testMaintenanceNoDetach(t *testing.T, format string) {
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}

	for _, keepGitDir := range []bool{false, true} {
		t.Run(fmt.Sprintf("keepGitDir=%t", keepGitDir), func(t *testing.T) {
			ctx := logProgressStreams(t.Context(), t)

			gs := setupGitSource(t, t.TempDir())
			repo := setupGitRepo(t, format)

			gitPath, err := exec.LookPath("git")
			require.NoError(t, err)
			tracePath := filepath.Join(t.TempDir(), "trace.json")
			binDir := t.TempDir()
			wrapper := fmt.Sprintf("#!/bin/sh\nGIT_TRACE2_EVENT='%s' exec '%s' \"$@\"\n", tracePath, gitPath)
			require.NoError(t, os.WriteFile(filepath.Join(binDir, "git"), []byte(wrapper), 0700)) //nolint:gosec // the wrapper must be executable
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

			id := &GitIdentifier{Remote: repo.mainURL, Ref: "feature", KeepGitDir: keepGitDir}
			g, err := gs.Resolve(ctx, id, nil, nil)
			require.NoError(t, err)

			ref, err := g.Snapshot(ctx, nil)
			require.NoError(t, err)
			defer ref.Release(t.Context())

			f, err := os.Open(tracePath)
			require.NoError(t, err)
			defer f.Close()

			var runs int
			scanner := bufio.NewScanner(f)
			for scanner.Scan() {
				var ev struct {
					Event string   `json:"event"`
					Argv  []string `json:"argv"`
				}
				require.NoError(t, json.Unmarshal(scanner.Bytes(), &ev))
				if ev.Event != "start" || len(ev.Argv) < 3 || ev.Argv[1] != "maintenance" || ev.Argv[2] != "run" {
					continue
				}
				runs++
				require.NotContains(t, ev.Argv, "--detach")
			}
			require.NoError(t, scanner.Err())
			// fetch and the submodule clone start auto maintenance
			require.NotZero(t, runs)
		})
	}
}

func mountRef(ctx context.Context, t *testing.T, ref cache.ImmutableRef) string {
	t.Helper()

	mount, err := ref.Mount(ctx, true, nil)
	require.NoError(t, err)

	lm := snapshot.LocalMounter(mount)
	dir, err := lm.Mount()
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, lm.Unmount())
	})
	return dir
}

func TestFetchBySHA1(t *testing.T) {
	testFetchBySHA(t, "sha1", false)
}
func TestFetchBySHA1KeepGitDir(t *testing.T) {
	testFetchBySHA(t, "sha1", true)
}
func TestFetchBySHA256(t *testing.T) {
	testFetchBySHA(t, "sha256", false)
}
func TestFetchBySHA256KeepGitDir(t *testing.T) {
	testFetchBySHA(t, "sha256", true)
}

func testFetchBySHA(t *testing.T, format string, keepGitDir bool) {
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}

	t.Parallel()
	ctx := namespaces.WithNamespace(t.Context(), "buildkit-test")
	ctx = logProgressStreams(ctx, t)

	gs := setupGitSource(t, t.TempDir())

	repo := setupGitRepo(t, format)

	cmd := exec.CommandContext(t.Context(), "git", "rev-parse", "feature")
	cmd.Dir = repo.mainPath

	out, err := cmd.Output()
	require.NoError(t, err)

	var shaLen int
	switch format {
	case "sha1":
		shaLen = 40
	case "sha256":
		shaLen = 64
	default:
		t.Fatalf("unexpected format: %q", format)
	}

	sha := strings.TrimSpace(string(out))
	require.Equal(t, shaLen, len(sha))

	id := &GitIdentifier{Remote: repo.mainURL, Ref: sha, KeepGitDir: keepGitDir}

	g, err := gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	key1, pin1, _, done, err := g.CacheKey(ctx, nil, 0)
	require.NoError(t, err)
	require.True(t, done)

	expLen := shaLen
	if keepGitDir {
		expLen += 4
		require.GreaterOrEqual(t, len(key1), expLen)
	} else {
		require.Equal(t, expLen, len(key1))
	}
	require.Equal(t, shaLen, len(pin1))

	ref1, err := g.Snapshot(ctx, nil)
	require.NoError(t, err)
	defer ref1.Release(t.Context())

	mount, err := ref1.Mount(ctx, true, nil)
	require.NoError(t, err)

	lm := snapshot.LocalMounter(mount)
	dir, err := lm.Mount()
	require.NoError(t, err)
	defer lm.Unmount()

	dt, err := os.ReadFile(filepath.Join(dir, "ghi"))
	require.NoError(t, err)

	require.Equal(t, "baz\n", string(dt))

	dt, err = os.ReadFile(filepath.Join(dir, "sub/subfile"))
	require.NoError(t, err)

	require.Equal(t, "subcontents\n", string(dt))
}

func TestFetchUnreferencedTagShaSHA1(t *testing.T) {
	testFetchUnreferencedRefSha(t, "v1.2.3-special", false, "sha1")
}

func TestFetchUnreferencedTagShaKeepGitDirSHA1(t *testing.T) {
	testFetchUnreferencedRefSha(t, "v1.2.3-special", true, "sha1")
}

func TestFetchUnreferencedRefShaSHA1(t *testing.T) {
	testFetchUnreferencedRefSha(t, "refs/special", false, "sha1")
}

func TestFetchUnreferencedRefShaKeepGitDirSHA1(t *testing.T) {
	testFetchUnreferencedRefSha(t, "refs/special", true, "sha1")
}

func TestFetchUnadvertisedRefShaSHA1(t *testing.T) {
	testFetchUnreferencedRefSha(t, "refs/special~", false, "sha1")
}

func TestFetchUnadvertisedRefShaKeepGitDirSHA1(t *testing.T) {
	testFetchUnreferencedRefSha(t, "refs/special~", true, "sha1")
}

func TestFetchUnreferencedTagShaSHA256(t *testing.T) {
	testFetchUnreferencedRefSha(t, "v1.2.3-special", false, "sha256")
}

func TestFetchUnreferencedTagShaKeepGitDirSHA256(t *testing.T) {
	testFetchUnreferencedRefSha(t, "v1.2.3-special", true, "sha256")
}

func TestFetchUnreferencedRefShaSHA256(t *testing.T) {
	testFetchUnreferencedRefSha(t, "refs/special", false, "sha256")
}

func TestFetchUnreferencedRefShaKeepGitDirSHA256(t *testing.T) {
	testFetchUnreferencedRefSha(t, "refs/special", true, "sha256")
}

func TestFetchUnadvertisedRefShaSHA256(t *testing.T) {
	testFetchUnreferencedRefSha(t, "refs/special~", false, "sha256")
}

func TestFetchUnadvertisedRefShaKeepGitDirSHA256(t *testing.T) {
	testFetchUnreferencedRefSha(t, "refs/special~", true, "sha256")
}

// testFetchUnreferencedRefSha tests fetching a SHA that points to a ref that is not reachable from any branch.
func testFetchUnreferencedRefSha(t *testing.T, ref string, keepGitDir bool, format string) {
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}

	t.Parallel()
	ctx := namespaces.WithNamespace(t.Context(), "buildkit-test")
	ctx = logProgressStreams(ctx, t)

	gs := setupGitSource(t, t.TempDir())

	repo := setupGitRepo(t, format)

	cmd := exec.CommandContext(t.Context(), "git", "rev-parse", ref)
	cmd.Dir = repo.mainPath

	out, err := cmd.Output()
	require.NoError(t, err)

	expSHALen := 40
	if format == "sha256" {
		expSHALen = 64
	}

	sha := strings.TrimSpace(string(out))
	require.Equal(t, expSHALen, len(sha))

	id := &GitIdentifier{Remote: repo.mainURL, Ref: sha, KeepGitDir: keepGitDir}

	g, err := gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	key1, pin1, _, done, err := g.CacheKey(ctx, nil, 0)
	require.NoError(t, err)
	require.True(t, done)

	expLen := 40
	if format == "sha256" {
		expLen = 64
	}
	expPinLen := expLen
	if keepGitDir {
		expLen += 4
		require.GreaterOrEqual(t, len(key1), expLen)
	} else {
		require.Equal(t, expLen, len(key1))
	}
	require.Equal(t, expPinLen, len(pin1))

	ref1, err := g.Snapshot(ctx, nil)
	require.NoError(t, err)
	defer ref1.Release(t.Context())

	mount, err := ref1.Mount(ctx, true, nil)
	require.NoError(t, err)

	lm := snapshot.LocalMounter(mount)
	dir, err := lm.Mount()
	require.NoError(t, err)
	defer lm.Unmount()

	dt, err := os.ReadFile(filepath.Join(dir, "bar"))
	require.NoError(t, err)

	require.Equal(t, "foo\n", string(dt))
}

func TestFetchByCommitSHA1(t *testing.T) {
	testFetchByCommit(t, "sha1", false)
}

func TestFetchByCommitKeepGitDirSHA1(t *testing.T) {
	testFetchByCommit(t, "sha1", true)
}

func TestFetchByCommitSHA256(t *testing.T) {
	testFetchByCommit(t, "sha256", false)
}

func TestFetchByCommitKeepGitDirSHA256(t *testing.T) {
	testFetchByCommit(t, "sha256", true)
}

// testFetchByCommit exercises the FetchByCommit mode: the branch points to
// commit A initially, then it is moved to commit B on the remote. A second
// fetch that asks for commit A via FetchByCommit with the branch ref must
// still match the first cache key and produce identical content.
func testFetchByCommit(t *testing.T, format string, keepGitDir bool) {
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}

	t.Parallel()
	ctx := logProgressStreams(t.Context(), t)

	gs := setupGitSource(t, t.TempDir())
	repo := setupGitRepo(t, format)

	// Capture the SHA of the current master branch (points at "third").
	cmd := exec.CommandContext(t.Context(), "git", "rev-parse", "refs/heads/master")
	cmd.Dir = repo.mainPath
	out, err := cmd.Output()
	require.NoError(t, err)
	firstSha := strings.TrimSpace(string(out))

	// First fetch: branch "master" at commit firstSha.
	id := &GitIdentifier{Remote: repo.mainURL, Ref: "master", KeepGitDir: keepGitDir}
	g, err := gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	key1, pin1, _, _, err := g.CacheKey(ctx, nil, 0)
	require.NoError(t, err)
	require.Equal(t, firstSha, pin1)

	ref1, err := g.Snapshot(ctx, nil)
	require.NoError(t, err)
	defer ref1.Release(t.Context())

	mount, err := ref1.Mount(ctx, true, nil)
	require.NoError(t, err)
	lm := snapshot.LocalMounter(mount)
	dir, err := lm.Mount()
	require.NoError(t, err)
	dt1, err := os.ReadFile(filepath.Join(dir, "def"))
	require.NoError(t, err)
	require.Equal(t, "bar\n", string(dt1))
	if keepGitDir {
		require.Equal(t, firstSha, gitRevParse(t, dir, "refs/heads/master"))
	}
	require.NoError(t, lm.Unmount())

	// Move master on the remote to a different commit.
	runShell(t, repo.mainPath,
		"git checkout master",
		"echo moved > newfile",
		"git add newfile",
		"git commit -m moved",
	)
	cmd = exec.CommandContext(t.Context(), "git", "rev-parse", "refs/heads/master")
	cmd.Dir = repo.mainPath
	out, err = cmd.Output()
	require.NoError(t, err)
	secondSha := strings.TrimSpace(string(out))
	require.NotEqual(t, firstSha, secondSha)

	// Sanity check: without FetchByCommit, resolving "master" now returns the
	// new commit, which yields a different cache key.
	idMoved := &GitIdentifier{Remote: repo.mainURL, Ref: "master", KeepGitDir: keepGitDir}
	gMoved, err := gs.Resolve(ctx, idMoved, nil, nil)
	require.NoError(t, err)
	keyMoved, pinMoved, _, _, err := gMoved.CacheKey(ctx, nil, 0)
	require.NoError(t, err)
	require.Equal(t, secondSha, pinMoved)
	require.NotEqual(t, key1, keyMoved)

	// Without FetchByCommit, passing the old checksum for the now-moved ref
	// is rejected because the ref resolves to a different commit.
	idStale := &GitIdentifier{
		Remote:     repo.mainURL,
		Ref:        "refs/heads/master",
		Checksum:   firstSha,
		KeepGitDir: keepGitDir,
	}
	gStale, err := gs.Resolve(ctx, idStale, nil, nil)
	require.NoError(t, err)
	_, _, _, _, err = gStale.CacheKey(ctx, nil, 0)
	require.Error(t, err)
	require.ErrorContains(t, err, "expected checksum to match")

	// Fetch the old commit by checksum with FetchByCommit and the same
	// fully-qualified ref name that was originally produced. The cache key
	// and pin should match the first fetch.
	idFbc := &GitIdentifier{
		Remote:        repo.mainURL,
		Ref:           "refs/heads/master",
		Checksum:      firstSha,
		KeepGitDir:    keepGitDir,
		FetchByCommit: true,
	}
	gFbc, err := gs.Resolve(ctx, idFbc, nil, nil)
	require.NoError(t, err)

	key2, pin2, _, _, err := gFbc.CacheKey(ctx, nil, 0)
	require.NoError(t, err)
	require.Equal(t, key1, key2)
	require.Equal(t, pin1, pin2)

	ref2, err := gFbc.Snapshot(ctx, nil)
	require.NoError(t, err)
	defer ref2.Release(t.Context())

	// Snapshot is reused from the first fetch since the cache key matches.
	require.Equal(t, ref1.ID(), ref2.ID())

	// Unqualified short refs must be canonicalized to refs/heads/<name> so
	// that FetchByCommit produces the same cache key as the original fetch,
	// which used ls-remote-driven normalization. See discussion around
	// shaToCacheKey and the partialRef/headRef resolution in resolveMetadata.
	idFbcShort := &GitIdentifier{
		Remote:        repo.mainURL,
		Ref:           "master",
		Checksum:      firstSha,
		KeepGitDir:    keepGitDir,
		FetchByCommit: true,
	}
	gFbcShort, err := gs.Resolve(ctx, idFbcShort, nil, nil)
	require.NoError(t, err)
	keyShort, pinShort, _, _, err := gFbcShort.CacheKey(ctx, nil, 0)
	require.NoError(t, err)
	require.Equal(t, key1, keyShort)
	require.Equal(t, pin1, pinShort)

	// A fresh git source (empty cache) fetching the same commit via
	// FetchByCommit must produce the same cache key and identical content,
	// even though no prior snapshot exists to reuse.
	gsFresh := setupGitSource(t, t.TempDir())
	gFresh, err := gsFresh.Resolve(ctx, idFbc, nil, nil)
	require.NoError(t, err)

	key3, pin3, _, _, err := gFresh.CacheKey(ctx, nil, 0)
	require.NoError(t, err)
	require.Equal(t, key1, key3)
	require.Equal(t, pin1, pin3)

	ref3, err := gFresh.Snapshot(ctx, nil)
	require.NoError(t, err)
	defer ref3.Release(t.Context())

	require.NotEqual(t, ref1.ID(), ref3.ID())

	mount, err = ref3.Mount(ctx, true, nil)
	require.NoError(t, err)
	lm = snapshot.LocalMounter(mount)
	dir, err = lm.Mount()
	require.NoError(t, err)
	defer lm.Unmount()

	dt3, err := os.ReadFile(filepath.Join(dir, "def"))
	require.NoError(t, err)
	require.Equal(t, "bar\n", string(dt3))
	// File added by the "moved" commit must not be present, since we fetched
	// the original firstSha rather than the new tip of master.
	_, err = os.Lstat(filepath.Join(dir, "newfile"))
	require.ErrorIs(t, err, os.ErrNotExist)
	if keepGitDir {
		require.Equal(t, firstSha, gitRevParse(t, dir, "refs/heads/master"))
	}
}

func gitRevParse(t *testing.T, workDir, rev string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", "rev-parse", rev)
	cmd.Dir = workDir
	out, err := cmd.Output()
	require.NoError(t, err, "git rev-parse %s in %s", rev, workDir)
	return strings.TrimSpace(string(out))
}

func TestFetchByCommitRequiresChecksumSHA1(t *testing.T) {
	testFetchByCommitRequiresChecksum(t, "sha1")
}

func testFetchByCommitRequiresChecksum(t *testing.T, format string) {
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}

	t.Parallel()
	ctx := logProgressStreams(t.Context(), t)
	gs := setupGitSource(t, t.TempDir())
	repo := setupGitRepo(t, format)

	id := &GitIdentifier{Remote: repo.mainURL, Ref: "refs/heads/master", FetchByCommit: true}
	g, err := gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)
	_, _, _, _, err = g.CacheKey(ctx, nil, 0)
	require.Error(t, err)
	require.ErrorContains(t, err, "fetch-by-commit")
}

func TestFetchByTagSHA1(t *testing.T) {
	testFetchByTag(t, "lightweight-tag", "third", false, true, false, testChecksumModeNone, "sha1")
}

func TestFetchByTagKeepGitDirSHA1(t *testing.T) {
	testFetchByTag(t, "lightweight-tag", "third", false, true, true, testChecksumModeNone, "sha1")
}

func TestFetchByTagFullSHA1(t *testing.T) {
	testFetchByTag(t, "refs/tags/lightweight-tag", "third", false, true, true, testChecksumModeNone, "sha1")
}

func TestFetchByAnnotatedTagSHA1(t *testing.T) {
	testFetchByTag(t, "v1.2.3", "second", true, false, false, testChecksumModeNone, "sha1")
}

func TestFetchByAnnotatedTagKeepGitDirSHA1(t *testing.T) {
	testFetchByTag(t, "v1.2.3", "second", true, false, true, testChecksumModeNone, "sha1")
}

func TestFetchByAnnotatedTagFullSHA1(t *testing.T) {
	testFetchByTag(t, "refs/tags/v1.2.3", "second", true, false, true, testChecksumModeNone, "sha1")
}

func TestFetchByBranchSHA1(t *testing.T) {
	testFetchByTag(t, "feature", "withsub", false, true, false, testChecksumModeNone, "sha1")
}

func TestFetchByBranchKeepGitDirSHA1(t *testing.T) {
	testFetchByTag(t, "feature", "withsub", false, true, true, testChecksumModeNone, "sha1")
}

func TestFetchByBranchFullSHA1(t *testing.T) {
	testFetchByTag(t, "refs/heads/feature", "withsub", false, true, true, testChecksumModeNone, "sha1")
}

func TestFetchByRefSHA1(t *testing.T) {
	testFetchByTag(t, "test", "feature", false, true, false, testChecksumModeNone, "sha1")
}

func TestFetchByRefKeepGitDirSHA1(t *testing.T) {
	testFetchByTag(t, "test", "feature", false, true, true, testChecksumModeNone, "sha1")
}

func TestFetchByRefFullSHA1(t *testing.T) {
	testFetchByTag(t, "refs/test", "feature", false, true, true, testChecksumModeNone, "sha1")
}

func TestFetchByTagWithChecksumSHA1(t *testing.T) {
	testFetchByTag(t, "lightweight-tag", "third", false, true, false, testChecksumModeValid, "sha1")
}

func TestFetchByTagWithChecksumPartialSHA1(t *testing.T) {
	testFetchByTag(t, "lightweight-tag", "third", false, true, false, testChecksumModeValidPartial, "sha1")
}

func TestFetchByTagWithChecksumInvalidSHA1(t *testing.T) {
	testFetchByTag(t, "lightweight-tag", "third", false, true, false, testChecksumModeInvalid, "sha1")
}

func TestFetchByTagSHA256(t *testing.T) {
	testFetchByTag(t, "lightweight-tag", "third", false, true, false, testChecksumModeNone, "sha256")
}

func TestFetchByTagKeepGitDirSHA256(t *testing.T) {
	testFetchByTag(t, "lightweight-tag", "third", false, true, true, testChecksumModeNone, "sha256")
}

func TestFetchByTagFullSHA256(t *testing.T) {
	testFetchByTag(t, "refs/tags/lightweight-tag", "third", false, true, true, testChecksumModeNone, "sha256")
}

func TestFetchByAnnotatedTagSHA256(t *testing.T) {
	testFetchByTag(t, "v1.2.3", "second", true, false, false, testChecksumModeNone, "sha256")
}

func TestFetchByAnnotatedTagKeepGitDirSHA256(t *testing.T) {
	testFetchByTag(t, "v1.2.3", "second", true, false, true, testChecksumModeNone, "sha256")
}

func TestFetchByAnnotatedTagFullSHA256(t *testing.T) {
	testFetchByTag(t, "refs/tags/v1.2.3", "second", true, false, true, testChecksumModeNone, "sha256")
}

func TestFetchByBranchSHA256(t *testing.T) {
	testFetchByTag(t, "feature", "withsub", false, true, false, testChecksumModeNone, "sha256")
}

func TestFetchByBranchKeepGitDirSHA256(t *testing.T) {
	testFetchByTag(t, "feature", "withsub", false, true, true, testChecksumModeNone, "sha256")
}

func TestFetchByBranchFullSHA256(t *testing.T) {
	testFetchByTag(t, "refs/heads/feature", "withsub", false, true, true, testChecksumModeNone, "sha256")
}

func TestFetchByRefSHA256(t *testing.T) {
	testFetchByTag(t, "test", "feature", false, true, false, testChecksumModeNone, "sha256")
}

func TestFetchByRefKeepGitDirSHA256(t *testing.T) {
	testFetchByTag(t, "test", "feature", false, true, true, testChecksumModeNone, "sha256")
}

func TestFetchByRefFullSHA256(t *testing.T) {
	testFetchByTag(t, "refs/test", "feature", false, true, true, testChecksumModeNone, "sha256")
}

func TestFetchByTagWithChecksumSHA256(t *testing.T) {
	testFetchByTag(t, "lightweight-tag", "third", false, true, false, testChecksumModeValid, "sha256")
}

func TestFetchByTagWithChecksumPartialSHA256(t *testing.T) {
	testFetchByTag(t, "lightweight-tag", "third", false, true, false, testChecksumModeValidPartial, "sha256")
}

func TestFetchByTagWithChecksumInvalidSHA256(t *testing.T) {
	testFetchByTag(t, "lightweight-tag", "third", false, true, false, testChecksumModeInvalid, "sha256")
}

type testChecksumMode int

const (
	testChecksumModeNone testChecksumMode = iota
	testChecksumModeValid
	testChecksumModeValidPartial
	testChecksumModeInvalid
)

func testFetchByTag(t *testing.T, tag, expectedCommitSubject string, isAnnotatedTag, hasFoo13File, keepGitDir bool, checksumMode testChecksumMode, format string) {
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}

	t.Parallel()
	ctx := namespaces.WithNamespace(t.Context(), "buildkit-test")
	ctx = logProgressStreams(ctx, t)

	gs := setupGitSource(t, t.TempDir())

	repo := setupGitRepo(t, format)

	id := &GitIdentifier{Remote: repo.mainURL, Ref: tag, KeepGitDir: keepGitDir}

	if checksumMode != testChecksumModeNone {
		cmd := exec.CommandContext(t.Context(), "git", "rev-parse", tag)
		cmd.Dir = repo.mainPath

		out, err := cmd.Output()
		require.NoError(t, err)

		expLen := 40
		if format == "sha256" {
			expLen = 64
		}
		sha := strings.TrimSpace(string(out))
		require.Equal(t, expLen, len(sha))

		switch checksumMode {
		case testChecksumModeValid:
			id.Checksum = sha
		case testChecksumModeValidPartial:
			id.Checksum = sha[:8]
		case testChecksumModeInvalid:
			id.Checksum = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
			if format == "sha256" {
				id.Checksum = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
			}
		default:
			// NOTREACHED
		}
	}

	g, err := gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	key1, pin1, _, done, err := g.CacheKey(ctx, nil, 0)
	if checksumMode == testChecksumModeInvalid {
		require.ErrorContains(t, err, "expected checksum to match "+id.Checksum)
		return
	}
	require.NoError(t, err)
	require.True(t, done)

	expLen := 40
	if format == "sha256" {
		expLen = 64
	}
	expPinLen := expLen
	if keepGitDir {
		expLen += 4
		require.GreaterOrEqual(t, len(key1), expLen)
	} else {
		require.Equal(t, expLen, len(key1))
	}
	require.Equal(t, expPinLen, len(pin1))

	ref1, err := g.Snapshot(ctx, nil)
	require.NoError(t, err)
	defer ref1.Release(t.Context())

	mount, err := ref1.Mount(ctx, true, nil)
	require.NoError(t, err)

	lm := snapshot.LocalMounter(mount)
	dir, err := lm.Mount()
	require.NoError(t, err)
	defer lm.Unmount()

	st, err := os.Lstat(filepath.Join(dir, "subdir"))
	require.NoError(t, err)

	require.True(t, st.IsDir())
	require.Equal(t, strconv.FormatInt(0755, 8), strconv.FormatInt(int64(st.Mode()&os.ModePerm), 8))

	dt, err := os.ReadFile(filepath.Join(dir, "def"))
	require.NoError(t, err)
	require.Equal(t, "bar\n", string(dt))

	st, err = os.Lstat(filepath.Join(dir, "def"))
	require.NoError(t, err)

	require.Equal(t, strconv.FormatInt(0644, 8), strconv.FormatInt(int64(st.Mode()&os.ModePerm), 8))

	dt, err = os.ReadFile(filepath.Join(dir, "foo13"))
	if hasFoo13File {
		require.NoError(t, err)
		require.Equal(t, "sbb\n", string(dt))
	} else {
		require.ErrorIs(t, err, os.ErrNotExist)
	}

	if keepGitDir {
		git := gitutil.NewGitCLI(
			gitutil.WithExec(runWithStandardUmask),
			gitutil.WithStreams(func(ctx context.Context) (stdout, stderr io.WriteCloser, flush func()) {
				return logs.NewLogStreams(ctx, false)
			}),
			gitutil.WithWorkTree(dir),
		)

		// get current commit sha
		headCommit, err := git.Run(ctx, "rev-parse", "HEAD")
		require.NoError(t, err)

		if isAnnotatedTag {
			// get commit sha that the annotated tag points to
			annotatedTagCommit, err := git.Run(ctx, "rev-list", "-n", "1", tag)
			require.NoError(t, err)

			// HEAD should match the actual commit sha (and not the sha of the annotated tag,
			// since it's not possible to checkout a non-commit object)
			require.Equal(t, string(annotatedTagCommit), string(headCommit))

			annotatedTagSHA, err := git.Run(ctx, "rev-parse", tag)
			require.NoError(t, err)

			require.Equal(t, strings.TrimSpace(string(annotatedTagSHA)), pin1)
		} else {
			// ensure that we checked out the same commit as was in the cache key
			require.Equal(t, strings.TrimSpace(string(headCommit)), pin1)
		}

		// test that we checked out the correct commit
		// (in the case of an annotated tag, this message is of the commit the annotated tag points to
		// and not the message of the tag)
		gitLogOutput, err := git.Run(ctx, "log", "-n", "1", "--format=%s")
		require.NoError(t, err)
		require.Contains(t, strings.TrimSpace(string(gitLogOutput)), expectedCommitSubject)
	}
}

func TestFetchForgedTagPeelSHA1(t *testing.T) {
	testFetchForgedTagPeel(t, "sha1")
}

func TestFetchForgedTagPeelSHA256(t *testing.T) {
	testFetchForgedTagPeel(t, "sha256")
}

// testFetchForgedTagPeel checks that a remote advertising a false peeled
// commit for a tag (refs/tags/<tag>^{} in ls-remote) can not get the real tag
// target stored under the advertised commit's cache key, and can not make
// signature verification check the advertised commit instead of the real
// target.
func testFetchForgedTagPeel(t *testing.T, format string) {
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}
	t.Parallel()

	// setup returns a repo where tag peels are advertised as commit
	// "initial" (a/v1.2.3), which contains only the file "abc".
	setup := func(t *testing.T, tags ...string) (context.Context, *Source, gitRepoFixture, string) {
		ctx := namespaces.WithNamespace(t.Context(), "buildkit-test")
		ctx = logProgressStreams(ctx, t)
		gs := setupGitSource(t, t.TempDir())
		repo := setupGitRepo(t, format)

		forged := revParse(t, repo, "a/v1.2.3")

		for _, tag := range tags {
			forgeTagPeel(t, repo, tag, forged)
		}
		return ctx, gs, repo, forged
	}

	// snapshotCommit returns the snapshot for commit sha.
	snapshotCommit := func(ctx context.Context, t *testing.T, gs *Source, repo gitRepoFixture, sha string) cache.ImmutableRef {
		g, err := gs.Resolve(ctx, &GitIdentifier{Remote: repo.mainURL, Ref: sha}, nil, nil)
		require.NoError(t, err)
		key, _, _, _, err := g.CacheKey(ctx, nil, 0)
		require.NoError(t, err)
		require.Equal(t, sha, key)

		ref, err := g.Snapshot(ctx, nil)
		require.NoError(t, err)
		return ref
	}

	// requireNotPoisoned checks that the snapshot for commit sha has the
	// contents of that commit and not of the tag's real target.
	requireNotPoisoned := func(ctx context.Context, t *testing.T, gs *Source, repo gitRepoFixture, sha string) {
		ref := snapshotCommit(ctx, t, gs, repo, sha)
		defer ref.Release(context.WithoutCancel(ctx))

		mount, err := ref.Mount(ctx, true, nil)
		require.NoError(t, err)
		lm := snapshot.LocalMounter(mount)
		dir, err := lm.Mount()
		require.NoError(t, err)
		defer lm.Unmount()

		_, err = os.Lstat(filepath.Join(dir, "abc"))
		require.NoError(t, err)
		_, err = os.Lstat(filepath.Join(dir, "def"))
		require.ErrorIs(t, err, os.ErrNotExist)
	}

	for _, tag := range []string{"v1.2.3", "lightweight-tag"} {
		t.Run(tag, func(t *testing.T) {
			t.Parallel()
			ctx, gs, repo, forged := setup(t, tag)

			g, err := gs.Resolve(ctx, &GitIdentifier{Remote: repo.mainURL, Ref: tag}, nil, nil)
			require.NoError(t, err)

			// the cache key is the advertised commit, so ls-remote alone
			// is enough for cache hits
			key, _, _, _, err := g.CacheKey(ctx, nil, 0)
			require.NoError(t, err)
			require.Equal(t, forged, key)

			_, err = g.Snapshot(ctx, nil)
			require.ErrorContains(t, err, "but the remote advertised "+forged)

			requireNotPoisoned(ctx, t, gs, repo, forged)
		})
	}

	// a checksum pin on the tag must not be satisfied by a cache hit for
	// the advertised commit
	t.Run("pinned", func(t *testing.T) {
		t.Parallel()
		ctx, gs, repo, forged := setup(t, "v1.2.3", "lightweight-tag")

		ref := snapshotCommit(ctx, t, gs, repo, forged)
		defer ref.Release(context.WithoutCancel(ctx))

		for _, tag := range []string{"v1.2.3", "lightweight-tag"} {
			g, err := gs.Resolve(ctx, &GitIdentifier{Remote: repo.mainURL, Ref: tag, Checksum: revParse(t, repo, tag)}, nil, nil)
			require.NoError(t, err)
			_, _, _, _, err = g.CacheKey(ctx, nil, 0)
			require.ErrorContains(t, err, "but the remote advertised "+forged, tag)
		}
	})

	// with KeepGitDir the cache key is the tag, so a pin on the advertised
	// commit must not be satisfied by a cache hit for the tag
	t.Run("keep-git-dir", func(t *testing.T) {
		t.Parallel()
		ctx, gs, repo, forged := setup(t, "v1.2.3")

		g, err := gs.Resolve(ctx, &GitIdentifier{Remote: repo.mainURL, Ref: "v1.2.3", KeepGitDir: true}, nil, nil)
		require.NoError(t, err)
		ref, err := g.Snapshot(ctx, nil)
		require.NoError(t, err)
		defer ref.Release(context.WithoutCancel(ctx))

		g, err = gs.Resolve(ctx, &GitIdentifier{Remote: repo.mainURL, Ref: "v1.2.3", KeepGitDir: true, Checksum: forged}, nil, nil)
		require.NoError(t, err)
		_, _, _, _, err = g.CacheKey(ctx, nil, 0)
		require.ErrorContains(t, err, "expected checksum to match "+forged)
	})

	t.Run("signature", func(t *testing.T) {
		t.Parallel()
		requireSignFixtures(t)
		ctx, gs, repo, forged := setup(t, "v1.2.3")

		// the advertised commit is signed by user1 gpg; v1.2.3 is a tag
		// signed by user2 ssh pointing to a commit not signed by user1 gpg
		fixturesRoot, err := os.OpenRoot(os.Getenv(signFixturesPathEnv))
		require.NoError(t, err)
		defer fixturesRoot.Close()
		pubKey, err := fixturesRoot.ReadFile("user1.gpg.pub")
		require.NoError(t, err)

		// fetch the advertised commit into the shared repo first
		g, err := gs.Resolve(ctx, &GitIdentifier{
			Remote:          repo.mainURL,
			Ref:             "a/v1.2.3",
			VerifySignature: &GitSignatureVerifyOptions{PubKey: pubKey},
		}, nil, nil)
		require.NoError(t, err)
		_, _, _, _, err = g.CacheKey(ctx, nil, 0)
		require.NoError(t, err)

		g, err = gs.Resolve(ctx, &GitIdentifier{
			Remote:          repo.mainURL,
			Ref:             "v1.2.3",
			VerifySignature: &GitSignatureVerifyOptions{PubKey: pubKey},
		}, nil, nil)
		require.NoError(t, err)
		_, _, _, _, err = g.CacheKey(ctx, nil, 0)
		require.ErrorContains(t, err, "but the remote advertised "+forged)

		requireNotPoisoned(ctx, t, gs, repo, forged)

		// with KeepGitDir, a validly signed tag must still peel to a pin on
		// the advertised commit
		tagPubKey, err := fixturesRoot.ReadFile("user2.ssh.pub")
		require.NoError(t, err)
		g, err = gs.Resolve(ctx, &GitIdentifier{
			Remote:          repo.mainURL,
			Ref:             "v1.2.3",
			KeepGitDir:      true,
			Checksum:        forged,
			VerifySignature: &GitSignatureVerifyOptions{PubKey: tagPubKey},
		}, nil, nil)
		require.NoError(t, err)
		_, _, _, _, err = g.CacheKey(ctx, nil, 0)
		require.ErrorContains(t, err, "expected checksum to match "+forged)
	})

	// with KeepGitDir, a validly signed tag pinned to its real target passes
	t.Run("signature-keep-git-dir", func(t *testing.T) {
		t.Parallel()
		requireSignFixtures(t)
		ctx, gs, repo, _ := setup(t)

		fixturesRoot, err := os.OpenRoot(os.Getenv(signFixturesPathEnv))
		require.NoError(t, err)
		defer fixturesRoot.Close()
		tagPubKey, err := fixturesRoot.ReadFile("user2.ssh.pub")
		require.NoError(t, err)

		g, err := gs.Resolve(ctx, &GitIdentifier{
			Remote:          repo.mainURL,
			Ref:             "v1.2.3",
			KeepGitDir:      true,
			Checksum:        revParse(t, repo, "v1.2.3^{}"),
			VerifySignature: &GitSignatureVerifyOptions{PubKey: tagPubKey},
		}, nil, nil)
		require.NoError(t, err)
		key, _, _, _, err := g.CacheKey(ctx, nil, 0)
		require.NoError(t, err)
		require.Equal(t, revParse(t, repo, "v1.2.3")+".git#refs/tags/v1.2.3", key)
	})
}

func TestFetchTreeTagSHA1(t *testing.T) {
	testFetchTreeTag(t, "sha1")
}

func TestFetchTreeTagSHA256(t *testing.T) {
	testFetchTreeTag(t, "sha256")
}

// testFetchTreeTag checks that an annotated tag pointing to a tree can be
// built: its advertised peel is the tree, not a commit.
func testFetchTreeTag(t *testing.T, format string) {
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}
	t.Parallel()
	ctx := namespaces.WithNamespace(t.Context(), "buildkit-test")
	ctx = logProgressStreams(ctx, t)
	gs := setupGitSource(t, t.TempDir())
	repo := setupGitRepo(t, format)
	runShell(t, repo.mainPath, `git tag -a -m "tree tag" tree-tag "a/v1.2.3^{tree}"`)
	tagSha := revParse(t, repo, "tree-tag")
	treeSha := revParse(t, repo, "tree-tag^{}")

	for _, tc := range []struct {
		id  *GitIdentifier
		key string
	}{
		{&GitIdentifier{Remote: repo.mainURL, Ref: "tree-tag"}, treeSha},
		{&GitIdentifier{Remote: repo.mainURL, Ref: "tree-tag", Checksum: tagSha}, treeSha},
		{&GitIdentifier{Remote: repo.mainURL, Ref: "tree-tag", Checksum: treeSha}, treeSha},
		{&GitIdentifier{Remote: repo.mainURL, Ref: "tree-tag", KeepGitDir: true, Checksum: treeSha}, tagSha + ".git#refs/tags/tree-tag"},
	} {
		g, err := gs.Resolve(ctx, tc.id, nil, nil)
		require.NoError(t, err)
		key, _, _, _, err := g.CacheKey(ctx, nil, 0)
		require.NoError(t, err)
		require.Equal(t, tc.key, key)
		if tc.id.KeepGitDir {
			continue // a tree can not be checked out with KeepGitDir
		}

		ref, err := g.Snapshot(ctx, nil)
		require.NoError(t, err)
		mount, err := ref.Mount(ctx, true, nil)
		require.NoError(t, err)
		lm := snapshot.LocalMounter(mount)
		dir, err := lm.Mount()
		require.NoError(t, err)
		_, err = os.Lstat(filepath.Join(dir, "abc"))
		require.NoError(t, err)
		require.NoError(t, lm.Unmount())
		require.NoError(t, ref.Release(context.WithoutCancel(ctx)))
	}
}

func revParse(t *testing.T, repo gitRepoFixture, rev string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", "rev-parse", rev)
	cmd.Dir = repo.mainPath
	out, err := cmd.Output()
	require.NoError(t, err)
	return strings.TrimSpace(string(out))
}

// forgeTagPeel makes the served repo advertise peel as the commit that tag
// points to (refs/tags/<tag>^{}), without changing the tag itself. A Git
// server takes the peeled value from packed-refs without checking it.
func forgeTagPeel(t *testing.T, repo gitRepoFixture, tag, peel string) {
	t.Helper()
	runShell(t, repo.mainPath, "git pack-refs --all")

	root, err := os.OpenRoot(repo.mainPath)
	require.NoError(t, err)
	defer root.Close()
	const packedRefs = ".git/packed-refs"
	dt, err := root.ReadFile(packedRefs)
	require.NoError(t, err)
	lines := strings.Split(string(dt), "\n")
	var out []string
	found := false
	for i := 0; i < len(lines); i++ {
		out = append(out, lines[i])
		if !strings.HasSuffix(lines[i], " refs/tags/"+tag) {
			continue
		}
		found = true
		if i+1 < len(lines) && strings.HasPrefix(lines[i+1], "^") {
			i++ // replace the existing peeled line
		}
		out = append(out, "^"+peel)
	}
	require.True(t, found, "tag %s not in packed-refs:\n%s", tag, dt)
	require.NoError(t, root.WriteFile(packedRefs, []byte(strings.Join(out, "\n")), 0644))
}

func TestFetchShadowedRefSHA1(t *testing.T) {
	testFetchShadowedRef(t, "sha1")
}

func TestFetchShadowedRefSHA256(t *testing.T) {
	testFetchShadowedRef(t, "sha256")
}

// testFetchShadowedRef checks that a build checks out the object its cache key
// names when the short ref name resolves to another ref left in the shared
// repo by an earlier build of the same remote. The "fork" remote is a copy of
// "upstream" with an extra commit (file f = "other") on refs/heads/other.
func testFetchShadowedRef(t *testing.T, format string) {
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}
	t.Parallel()
	const gitEnv = "git -c user.name=t -c user.email=t@x "

	type env struct {
		gs                   *Source
		root, upstream, fork string
		commit, other        string
		revParse             func(dir, ref string) string
	}
	setup := func(t *testing.T, annotated bool) env {
		gs := setupGitSource(t, t.TempDir())
		root := t.TempDir()
		srv := serveGitRepo(t, root)
		tagCmd := "git tag v1"
		if annotated {
			tagCmd = gitEnv + "tag -a -m rel v1"
		}
		runShell(t, root,
			"git init -q -b main --object-format="+format+" upstream",
			"cd upstream && echo good > f && git add f && GIT_COMMITTER_DATE=2002-02-02T00:00:00Z "+gitEnv+"commit -qm good && "+tagCmd,
			gitEnv+"clone -q --bare upstream fork.git",
			"git init -q -b main --object-format="+format+" otherwt && cd otherwt && echo other > f && git add f && GIT_COMMITTER_DATE=2001-01-01T00:00:00Z "+gitEnv+"commit -qm other && git push -q ../fork.git main:refs/heads/other",
		)
		revParse := func(dir, ref string) string {
			cmd := exec.CommandContext(t.Context(), "git", "rev-parse", ref)
			cmd.Dir = filepath.Join(root, dir)
			out, err := cmd.Output()
			require.NoError(t, err)
			return strings.TrimSpace(string(out))
		}
		return env{
			gs:       gs,
			root:     root,
			upstream: srv + "/upstream",
			fork:     srv + "/fork.git",
			commit:   revParse("upstream", "HEAD"),
			other:    revParse("fork.git", "refs/heads/other"),
			revParse: revParse,
		}
	}
	// inFork runs commands in the fork remote
	inFork := func(t *testing.T, e env, cmds ...string) {
		runShell(t, filepath.Join(e.root, "fork.git"), cmds...)
	}
	// snapshot builds id and returns the snapshot dir
	snapshot := func(t *testing.T, e env, id *GitIdentifier) string {
		ctx := namespaces.WithNamespace(t.Context(), "buildkit-test")
		ctx = logProgressStreams(ctx, t)
		g, err := e.gs.Resolve(ctx, id, nil, nil)
		require.NoError(t, err)
		_, _, _, _, err = g.CacheKey(ctx, nil, 0)
		require.NoError(t, err)
		ref, err := g.Snapshot(ctx, nil)
		require.NoError(t, err)
		t.Cleanup(func() { ref.Release(context.WithoutCancel(ctx)) })
		return mountRef(ctx, t, ref)
	}
	// read builds id and returns the contents of file f
	read := func(t *testing.T, e env, id *GitIdentifier) string {
		dt, err := os.ReadFile(filepath.Join(snapshot(t, e, id), "f"))
		require.NoError(t, err)
		return string(dt)
	}

	// The tag moves between two builds: "v1" while the tag points to the
	// other commit, then "tags/v1" after it points back. The local
	// refs/tags/v1 from the first build shadows tags/v1.
	t.Run("tag-moved", func(t *testing.T) {
		t.Parallel()
		e := setup(t, false)
		inFork(t, e, "git update-ref refs/tags/v1 "+e.other)
		require.Equal(t, "other\n", read(t, e, &GitIdentifier{Remote: e.fork, Ref: "v1"}))
		inFork(t, e, "git update-ref refs/tags/v1 "+e.commit)
		require.Equal(t, "good\n", read(t, e, &GitIdentifier{Remote: e.fork, Ref: "tags/v1"}))

		require.Equal(t, "good\n", read(t, e, &GitIdentifier{Remote: e.upstream, Ref: e.commit}))
		require.Equal(t, "good\n", read(t, e, &GitIdentifier{Remote: e.upstream, Ref: "main", Checksum: e.commit}))
	})

	// As above, with a checksum pin and commit mtimes, which must come from
	// the pinned commit.
	t.Run("tag-moved-pinned", func(t *testing.T) {
		t.Parallel()
		e := setup(t, false)
		inFork(t, e, "git update-ref refs/tags/v1 "+e.other)
		require.Equal(t, "other\n", read(t, e, &GitIdentifier{Remote: e.fork, Ref: "v1"}))
		inFork(t, e, "git update-ref refs/tags/v1 "+e.commit)
		dir := snapshot(t, e, &GitIdentifier{Remote: e.fork, Ref: "tags/v1", Checksum: e.commit, MTime: "commit"})
		dt, err := os.ReadFile(filepath.Join(dir, "f"))
		require.NoError(t, err)
		require.Equal(t, "good\n", string(dt))

		fi, err := os.Lstat(filepath.Join(dir, "f"))
		require.NoError(t, err)
		require.Equal(t, time.Date(2002, 2, 2, 0, 0, 0, 0, time.UTC).Unix(), fi.ModTime().Unix())
	})

	// With KeepGitDir, a short name that names the fetched object is fetched
	// as-is, so the tag git auto-follows to the same name does not conflict.
	// The first build is without KeepGitDir so the second misses its cache.
	t.Run("keep-git-dir-short-name-matches", func(t *testing.T) {
		t.Parallel()
		e := setup(t, false)
		require.Equal(t, "good\n", read(t, e, &GitIdentifier{Remote: e.fork, Ref: "v1"}))
		require.Equal(t, "good\n", read(t, e, &GitIdentifier{Remote: e.fork, Ref: "tags/v1", KeepGitDir: true}))
	})

	// Branch v1 points to the other commit and tag v1 to the commit. Building
	// "v1" gives the branch and leaves refs/tags/v1 pointing to it, which
	// shadows tags/v1 in the next build.
	for _, keep := range []bool{false, true} {
		name := "branch-and-tag"
		if keep {
			name += "-keep-git-dir"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := setup(t, false)
			inFork(t, e, "git update-ref refs/heads/v1 refs/heads/other")
			require.Equal(t, "other\n", read(t, e, &GitIdentifier{Remote: e.fork, Ref: "v1", KeepGitDir: keep}))
			require.Equal(t, "good\n", read(t, e, &GitIdentifier{Remote: e.fork, Ref: "tags/v1", KeepGitDir: keep}))

			require.Equal(t, "good\n", read(t, e, &GitIdentifier{Remote: e.upstream, Ref: "v1", Checksum: e.commit, KeepGitDir: keep}))
			if !keep {
				require.Equal(t, "good\n", read(t, e, &GitIdentifier{Remote: e.upstream, Ref: e.commit}))
			}
		})
	}

	// With KeepGitDir the cache key includes the resolved ref, so builds of
	// the same tag name share it.
	for _, annotated := range []bool{false, true} {
		name := "keep-git-dir-lightweight-tag"
		if annotated {
			name = "keep-git-dir-annotated-tag"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := setup(t, annotated)
			tagSha := e.revParse("fork.git", "refs/tags/v1")
			inFork(t, e, "git update-ref refs/tags/v1 refs/heads/other")
			require.Equal(t, "other\n", read(t, e, &GitIdentifier{Remote: e.fork, Ref: "v1", KeepGitDir: true}))
			inFork(t, e, "git update-ref refs/tags/v1 "+tagSha)
			dir := snapshot(t, e, &GitIdentifier{Remote: e.fork, Ref: "tags/v1", KeepGitDir: true})
			dt, err := os.ReadFile(filepath.Join(dir, "f"))
			require.NoError(t, err)
			require.Equal(t, "good\n", string(dt))
			if annotated {
				// the tag is stored under the name a fresh shared repo
				// gives it, without the stale refs/tags/v1
				cmd := exec.CommandContext(t.Context(), "git", "for-each-ref", "--format=%(refname) %(objecttype) %(objectname)")
				cmd.Dir = filepath.Join(dir, ".git")
				out, err := cmd.Output()
				require.NoError(t, err)
				require.Equal(t, "refs/tags/tags/v1 tag "+tagSha+"\n", string(out))
			}

			require.Equal(t, "good\n", read(t, e, &GitIdentifier{Remote: e.upstream, Ref: e.commit, KeepGitDir: true}))
			require.Equal(t, "good\n", read(t, e, &GitIdentifier{Remote: e.upstream, Ref: "v1", KeepGitDir: true}))
			require.Equal(t, "good\n", read(t, e, &GitIdentifier{Remote: e.upstream, Ref: "refs/tags/v1", KeepGitDir: true}))
		})
	}

	// With fetch-by-commit and a checksum that names an annotated tag object
	// already in the shared repo, the fetch is skipped and refs/tags/v1 left
	// by an earlier build still points to the other commit.
	t.Run("fetch-by-commit-annotated-tag-keep-git-dir", func(t *testing.T) {
		t.Parallel()
		e := setup(t, true)
		tagSha := e.revParse("fork.git", "refs/tags/v1")
		require.Equal(t, "good\n", read(t, e, &GitIdentifier{Remote: e.fork, Ref: "v1"}))
		inFork(t, e, "git update-ref refs/tags/v1 refs/heads/other")
		require.Equal(t, "other\n", read(t, e, &GitIdentifier{Remote: e.fork, Ref: "v1"}))

		dir := snapshot(t, e, &GitIdentifier{Remote: e.fork, Ref: "refs/tags/v1", Checksum: tagSha, FetchByCommit: true, KeepGitDir: true})
		dt, err := os.ReadFile(filepath.Join(dir, "f"))
		require.NoError(t, err)
		require.Equal(t, "good\n", string(dt))
		cmd := exec.CommandContext(t.Context(), "git", "for-each-ref", "--format=%(refname) %(objecttype) %(objectname)")
		cmd.Dir = filepath.Join(dir, ".git")
		out, err := cmd.Output()
		require.NoError(t, err)
		require.Equal(t, "refs/tags/v1 tag "+tagSha+"\n", string(out))
	})

	// With fetch-by-commit, the first build of an annotated tag fetches it by
	// the name tryRemoteFetch stored it under, so the tag git auto-follows to
	// that name does not conflict. A short name is stored under
	// refs/tags/refs/heads/<name>.
	for _, ref := range []string{"refs/tags/v1", "v1"} {
		name := "fetch-by-commit-annotated-tag-cold"
		wantRef := "refs/tags/v1"
		if ref == "v1" {
			name += "-short-name"
			wantRef = "refs/tags/refs/heads/v1"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := setup(t, true)
			tagSha := e.revParse("fork.git", "refs/tags/v1")
			dir := snapshot(t, e, &GitIdentifier{Remote: e.fork, Ref: ref, Checksum: tagSha, FetchByCommit: true, KeepGitDir: true})
			dt, err := os.ReadFile(filepath.Join(dir, "f"))
			require.NoError(t, err)
			require.Equal(t, "good\n", string(dt))
			cmd := exec.CommandContext(t.Context(), "git", "for-each-ref", "--format=%(refname) %(objecttype) %(objectname)")
			cmd.Dir = filepath.Join(dir, ".git")
			out, err := cmd.Output()
			require.NoError(t, err)
			require.Equal(t, wantRef+" tag "+tagSha+"\n", string(out))
		})
	}

	// A branch and a tag with the same name alone: the short name gives the
	// branch.
	t.Run("branch-and-tag-same-build", func(t *testing.T) {
		t.Parallel()
		e := setup(t, false)
		inFork(t, e, "git branch X main", "git tag X other")
		require.Equal(t, "good\n", read(t, e, &GitIdentifier{Remote: e.fork, Ref: "X"}))
	})
}

func TestFetchAnnotatedTagAfterCloneSHA1(t *testing.T) {
	testFetchAnnotatedTagAfterClone(t, "sha1")
}

func TestFetchAnnotatedTagAfterCloneSHA256(t *testing.T) {
	testFetchAnnotatedTagAfterClone(t, "sha256")
}

func testFetchAnnotatedTagAfterClone(t *testing.T, format string) {
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}

	t.Parallel()
	ctx := namespaces.WithNamespace(t.Context(), "buildkit-test")
	ctx = logProgressStreams(ctx, t)

	repo := setupGitRepo(t, format)
	cmd := exec.CommandContext(t.Context(), "git", "rev-parse", "HEAD")
	cmd.Dir = repo.mainPath

	out, err := cmd.Output()
	require.NoError(t, err)

	expLen := 40
	if format == "sha256" {
		expLen = 64
	}
	sha := strings.TrimSpace(string(out))
	require.Equal(t, expLen, len(sha))

	gs := setupGitSource(t, t.TempDir())

	id := &GitIdentifier{Remote: repo.mainURL, Ref: sha, KeepGitDir: true}

	g, err := gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	key1, pin1, _, done, err := g.CacheKey(ctx, nil, 0)
	require.NoError(t, err)
	require.True(t, done)

	require.GreaterOrEqual(t, len(key1), expLen+4)
	require.Equal(t, expLen, len(pin1))

	ref, err := g.Snapshot(ctx, nil)
	require.NoError(t, err)
	ref.Release(t.Context())

	id = &GitIdentifier{Remote: repo.mainURL, Ref: "refs/tags/v1.2.3", KeepGitDir: true}
	g, err = gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	key1, pin1, _, done, err = g.CacheKey(ctx, nil, 0)
	require.NoError(t, err)
	require.True(t, done)

	require.GreaterOrEqual(t, len(key1), expLen+4)
	require.Equal(t, expLen, len(pin1))

	ref, err = g.Snapshot(ctx, nil)
	require.NoError(t, err)
	ref.Release(t.Context())
}

func TestFetchAnnotatedTagChecksumsSHA1(t *testing.T) {
	testFetchAnnotatedTagChecksums(t, "sha1", false)
}

func TestFetchAnnotatedTagChecksumsSHA256(t *testing.T) {
	testFetchAnnotatedTagChecksums(t, "sha256", false)
}

func TestFetchAnnotatedTagChecksumsKeepGitDirSHA1(t *testing.T) {
	testFetchAnnotatedTagChecksums(t, "sha1", true)
}

func TestFetchAnnotatedTagChecksumsKeepGitDirSHA256(t *testing.T) {
	testFetchAnnotatedTagChecksums(t, "sha256", true)
}

func testFetchAnnotatedTagChecksums(t *testing.T, format string, keepGitDir bool) {
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}

	t.Parallel()
	ctx := namespaces.WithNamespace(t.Context(), "buildkit-test")
	ctx = logProgressStreams(ctx, t)

	repo := setupGitRepo(t, format)
	cmd := exec.CommandContext(t.Context(), "git", "rev-parse", "v1.2.3")
	cmd.Dir = repo.mainPath

	out, err := cmd.Output()
	require.NoError(t, err)

	expLen := 40
	if format == "sha256" {
		expLen = 64
	}
	shaTag := strings.TrimSpace(string(out))
	require.Equal(t, expLen, len(shaTag))

	// make sure this is an annotated tag
	cmd = exec.CommandContext(t.Context(), "git", "cat-file", "-t", shaTag)
	cmd.Dir = repo.mainPath

	out, err = cmd.Output()
	require.NoError(t, err)
	require.Equal(t, "tag\n", string(out))

	// get commit that the tag points to
	cmd = exec.CommandContext(t.Context(), "git", "rev-parse", "v1.2.3^{}")
	cmd.Dir = repo.mainPath

	out, err = cmd.Output()
	require.NoError(t, err)

	shaCommit := strings.TrimSpace(string(out))
	require.Equal(t, expLen, len(shaCommit))

	require.NotEqual(t, shaTag, shaCommit)

	gs := setupGitSource(t, t.TempDir())

	tcases := []*GitIdentifier{
		{Remote: repo.mainURL, Ref: "v1.2.3", KeepGitDir: keepGitDir},
		{Remote: repo.mainURL, Ref: "refs/tags/v1.2.3", KeepGitDir: keepGitDir},
		{Remote: repo.mainURL, Ref: "v1.2.3", KeepGitDir: keepGitDir, Checksum: shaTag},
		{Remote: repo.mainURL, Ref: "v1.2.3", KeepGitDir: keepGitDir, Checksum: shaCommit},
	}

	for _, id := range tcases {
		g, err := gs.Resolve(ctx, id, nil, nil)
		require.NoError(t, err)

		key, pin, _, done, err := g.CacheKey(ctx, nil, 0)
		require.NoError(t, err)
		require.True(t, done)

		if keepGitDir {
			require.GreaterOrEqual(t, len(key), expLen+4)
		} else {
			require.Equal(t, expLen, len(key))
		}
		require.Equal(t, expLen, len(pin))

		require.Equal(t, shaTag, pin)

		// key is based on commit sha if keepGitDir is false
		if keepGitDir {
			require.Equal(t, shaTag+".git#refs/tags/v1.2.3", key)
		} else {
			require.Equal(t, shaCommit, key)
		}

		ref, err := g.Snapshot(ctx, nil)
		require.NoError(t, err)
		ref.Release(t.Context())

		if keepGitDir {
			mountable, err := ref.Mount(ctx, true, nil)
			require.NoError(t, err)

			lm1 := snapshot.LocalMounter(mountable)
			dir, err := lm1.Mount()
			require.NoError(t, err)
			defer lm1.Unmount()

			cmd = exec.CommandContext(t.Context(), "git", "tag", "--points-at", "HEAD")
			cmd.Dir = dir

			out, err = cmd.Output()
			require.NoError(t, err)
			require.Equal(t, "v1.2.3\n", string(out))

			cmd = exec.CommandContext(t.Context(), "git", "rev-parse", "v1.2.3")
			cmd.Dir = dir

			out, err = cmd.Output()
			require.NoError(t, err)
			require.Equal(t, shaTag, strings.TrimSpace(string(out)))
		}
	}
}

func TestFetchTagChangeRaceSHA1(t *testing.T) {
	testFetchTagChangeRace(t, "sha1", false)
}

func TestFetchTagChangeRaceKeepGitDirSHA1(t *testing.T) {
	testFetchTagChangeRace(t, "sha1", true)
}

func TestFetchTagChangeRaceSHA256(t *testing.T) {
	testFetchTagChangeRace(t, "sha256", false)
}

func TestFetchTagChangeRaceKeepGitDirSHA256(t *testing.T) {
	testFetchTagChangeRace(t, "sha256", true)
}

// testFetchTagChangeRace tests case where tag is change in between cache key and snapshot calls.
func testFetchTagChangeRace(t *testing.T, format string, keepGitDir bool) {
	ctx := t.Context()
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}
	repo := setupGitRepo(t, format)
	cmd := exec.CommandContext(t.Context(), "git", "rev-parse", "v1.2.3")
	cmd.Dir = repo.mainPath

	out, err := cmd.Output()
	require.NoError(t, err)

	expLen := 40
	if format == "sha256" {
		expLen = 64
	}
	shaTag := strings.TrimSpace(string(out))
	require.Equal(t, expLen, len(shaTag))

	cmd = exec.CommandContext(t.Context(), "git", "rev-parse", "v1.2.3^{}")
	cmd.Dir = repo.mainPath

	out, err = cmd.Output()
	require.NoError(t, err)
	shaTagCommit := strings.TrimSpace(string(out))
	require.Equal(t, expLen, len(shaTagCommit))

	id := &GitIdentifier{Remote: repo.mainURL, Ref: "v1.2.3", KeepGitDir: keepGitDir}
	gs := setupGitSource(t, t.TempDir())

	g, err := gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	key1, pin1, _, done, err := g.CacheKey(ctx, nil, 0)
	require.NoError(t, err)
	require.True(t, done)

	require.Equal(t, shaTag, pin1)
	if keepGitDir {
		require.Equal(t, shaTag+".git#refs/tags/v1.2.3", key1)
	} else {
		require.Equal(t, shaTagCommit, key1)
	}

	cmd = exec.CommandContext(t.Context(), "git", "rev-parse", "v1.2.3-special")
	cmd.Dir = repo.mainPath
	out, err = cmd.Output()
	require.NoError(t, err)
	shaTagNew := strings.TrimSpace(string(out))
	require.NotEqual(t, shaTag, shaTagNew)

	// delete tag v1.2.3
	cmd = exec.CommandContext(t.Context(), "git", "tag", "-d", "v1.2.3")
	cmd.Dir = repo.mainPath
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, string(out))

	// recreate tag v1.2.3 to point to another commit
	cmd = exec.CommandContext(t.Context(), "git", "tag", "v1.2.3", shaTagNew)
	cmd.Dir = repo.mainPath
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, string(out))

	ref, err := g.Snapshot(ctx, nil)
	require.NoError(t, err)
	ref.Release(t.Context())

	mount, err := ref.Mount(ctx, true, nil)
	require.NoError(t, err)

	lm := snapshot.LocalMounter(mount)
	dir, err := lm.Mount()
	require.NoError(t, err)
	defer lm.Unmount()

	// bar only exists in the new commit
	_, err = os.ReadFile(filepath.Join(dir, "bar"))
	require.Error(t, err)
	require.True(t, os.IsNotExist(err))

	if keepGitDir {
		// read current HEAD commit
		cmd = exec.CommandContext(t.Context(), "git", "rev-parse", "HEAD")
		cmd.Dir = dir

		out, err = cmd.Output()
		require.NoError(t, err)
		shaHead := strings.TrimSpace(string(out))
		require.Equal(t, shaTagCommit, shaHead)
	}
}

func TestFetchBranchChangeRaceSHA1(t *testing.T) {
	testFetchBranchChangeRace(t, "sha1", false)
}

func TestFetchBranchChangeRaceKeepGitDirSHA1(t *testing.T) {
	testFetchBranchChangeRace(t, "sha1", true)
}

func TestFetchBranchChangeRaceSHA256(t *testing.T) {
	testFetchBranchChangeRace(t, "sha256", false)
}

func TestFetchBranchChangeRaceKeepGitDirSHA256(t *testing.T) {
	testFetchBranchChangeRace(t, "sha256", true)
}

func testFetchBranchChangeRace(t *testing.T, format string, keepGitDir bool) {
	ctx := t.Context()
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}
	repo := setupGitRepo(t, format)
	cmd := exec.CommandContext(t.Context(), "git", "rev-parse", "master")
	cmd.Dir = repo.mainPath

	out, err := cmd.Output()
	require.NoError(t, err)

	expLen := 40
	if format == "sha256" {
		expLen = 64
	}
	shaMaster := strings.TrimSpace(string(out))
	require.Equal(t, expLen, len(shaMaster))

	id := &GitIdentifier{Remote: repo.mainURL, KeepGitDir: keepGitDir}
	gs := setupGitSource(t, t.TempDir())

	g, err := gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	key1, pin1, _, done, err := g.CacheKey(ctx, nil, 0)
	require.NoError(t, err)
	require.True(t, done)

	require.Equal(t, shaMaster, pin1)
	if keepGitDir {
		require.Equal(t, shaMaster+".git#refs/heads/master", key1)
	} else {
		require.Equal(t, shaMaster, key1)
	}

	cmd = exec.CommandContext(t.Context(), "git", "rev-parse", "feature")
	cmd.Dir = repo.mainPath
	out, err = cmd.Output()
	require.NoError(t, err)
	shaFeature := strings.TrimSpace(string(out))
	require.NotEqual(t, shaMaster, shaFeature)

	// checkout feature as master
	cmd = exec.CommandContext(t.Context(), "git", "checkout", "-B", "master", "feature")
	cmd.Dir = repo.mainPath
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, string(out))

	ref, err := g.Snapshot(ctx, nil)
	require.NoError(t, err)
	ref.Release(t.Context())

	mount, err := ref.Mount(ctx, true, nil)
	require.NoError(t, err)

	lm := snapshot.LocalMounter(mount)
	dir, err := lm.Mount()
	require.NoError(t, err)
	defer lm.Unmount()

	// ghi only exists in the feature branch
	_, err = os.ReadFile(filepath.Join(dir, "ghi"))
	require.Error(t, err)
	require.True(t, os.IsNotExist(err))

	if keepGitDir {
		// read current HEAD commit
		cmd = exec.CommandContext(t.Context(), "git", "rev-parse", "HEAD")
		cmd.Dir = dir

		out, err = cmd.Output()
		require.NoError(t, err)
		shaHead := strings.TrimSpace(string(out))
		require.Equal(t, shaMaster, shaHead)
	}
}

func TestFetchBranchRemoveRaceSHA1(t *testing.T) {
	testFetchBranchRemoveRace(t, "sha1", false)
}

func TestFetchBranchRemoveRaceKeepGitDirSHA1(t *testing.T) {
	testFetchBranchRemoveRace(t, "sha1", true)
}

func TestFetchBranchRemoveRaceSHA256(t *testing.T) {
	testFetchBranchRemoveRace(t, "sha256", false)
}

func TestFetchBranchRemoveRaceKeepGitDirSHA256(t *testing.T) {
	testFetchBranchRemoveRace(t, "sha256", true)
}

func testFetchBranchRemoveRace(t *testing.T, format string, keepGitDir bool) {
	ctx := t.Context()
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}
	repo := setupGitRepo(t, format)
	cmd := exec.CommandContext(t.Context(), "git", "rev-parse", "feature")
	cmd.Dir = repo.mainPath

	out, err := cmd.Output()
	require.NoError(t, err)

	expLen := 40
	if format == "sha256" {
		expLen = 64
	}
	shaFeature := strings.TrimSpace(string(out))
	require.Equal(t, expLen, len(shaFeature))

	id := &GitIdentifier{Remote: repo.mainURL, Ref: "feature", KeepGitDir: keepGitDir}
	gs := setupGitSource(t, t.TempDir())

	g, err := gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	key1, pin1, _, done, err := g.CacheKey(ctx, nil, 0)
	require.NoError(t, err)
	require.True(t, done)

	require.Equal(t, shaFeature, pin1)
	if keepGitDir {
		require.Equal(t, shaFeature+".git#refs/heads/feature", key1)
	} else {
		require.Equal(t, shaFeature, key1)
	}

	cmd = exec.CommandContext(t.Context(), "git", "rev-parse", "master")
	cmd.Dir = repo.mainPath
	out, err = cmd.Output()
	require.NoError(t, err)
	shaMaster := strings.TrimSpace(string(out))
	require.NotEqual(t, shaMaster, shaFeature)

	// change feature to point to master
	cmd = exec.CommandContext(t.Context(), "git", "branch", "-f", "feature", "master")
	cmd.Dir = repo.mainPath
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, string(out))

	cmd = exec.CommandContext(t.Context(), "git", "reflog", "expire", "--expire-unreachable=now", "--expire=now", "--all")
	cmd.Dir = repo.mainPath
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, string(out))

	cmd = exec.CommandContext(t.Context(), "git", "gc", "--prune=now", "--aggressive")
	cmd.Dir = repo.mainPath
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, string(out))

	cmd = exec.CommandContext(t.Context(), "git", "cat-file", "-t", shaFeature)
	cmd.Dir = repo.mainPath
	out, err = cmd.CombinedOutput()
	require.Error(t, err, string(out))

	_, err = g.Snapshot(ctx, nil)
	require.Error(t, err)
	require.ErrorContains(t, err, "fetched ref feature does not match expected commit "+shaFeature)
}

func TestFetchMutatedTagSHA1(t *testing.T) {
	testFetchMutatedTag(t, "sha1", false)
}

func TestFetchMutatedTagKeepGitDirSHA1(t *testing.T) {
	testFetchMutatedTag(t, "sha1", true)
}

func TestFetchMutatedTagSHA256(t *testing.T) {
	testFetchMutatedTag(t, "sha256", false)
}

func TestFetchMutatedTagKeepGitDirSHA256(t *testing.T) {
	testFetchMutatedTag(t, "sha256", true)
}

func testFetchMutatedTag(t *testing.T, format string, keepGitDir bool) {
	ctx := t.Context()
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}
	repo := setupGitRepo(t, format)
	cmd := exec.CommandContext(t.Context(), "git", "rev-parse", "v1.2.3")
	cmd.Dir = repo.mainPath

	out, err := cmd.Output()
	require.NoError(t, err)

	expLen := 40
	if format == "sha256" {
		expLen = 64
	}
	shaTag := strings.TrimSpace(string(out))
	require.Equal(t, expLen, len(shaTag))

	id := &GitIdentifier{Remote: repo.mainURL, Ref: shaTag, KeepGitDir: keepGitDir}
	gs := setupGitSource(t, t.TempDir())

	g, err := gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	key1, pin1, _, done, err := g.CacheKey(ctx, nil, 0)
	require.NoError(t, err)
	require.True(t, done)

	ref, err := g.Snapshot(ctx, nil)
	require.NoError(t, err)
	ref.Release(t.Context())

	// mutate the tag to point to another commit
	cmd = exec.CommandContext(t.Context(), "git", "tag", "-f", "v1.2.3", "feature")
	cmd.Dir = repo.mainPath
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, string(out))

	// verify that the tag now points to a different commit
	cmd = exec.CommandContext(t.Context(), "git", "rev-parse", "v1.2.3")
	cmd.Dir = repo.mainPath

	out, err = cmd.Output()
	require.NoError(t, err)

	shaTagMutated := strings.TrimSpace(string(out))
	require.Equal(t, expLen, len(shaTagMutated))
	require.NotEqual(t, shaTag, shaTagMutated)

	id = &GitIdentifier{Remote: repo.mainURL, Ref: shaTagMutated, KeepGitDir: keepGitDir}

	// fetching the original tag should still return the original commit because of caching
	g, err = gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	key2, pin2, _, done, err := g.CacheKey(ctx, nil, 0)
	require.NoError(t, err)
	require.True(t, done)

	require.NotEqual(t, key1, key2)
	require.NotEqual(t, pin1, pin2)

	ref, err = g.Snapshot(ctx, nil)
	require.NoError(t, err)
	ref.Release(t.Context())
}

func TestFetchMutatedBranchSHA1(t *testing.T) {
	testFetchMutatedBranch(t, "sha1", false)
}

func TestFetchMutatedBranchKeepGitDirSHA1(t *testing.T) {
	testFetchMutatedBranch(t, "sha1", true)
}

func TestFetchMutatedBranchSHA256(t *testing.T) {
	testFetchMutatedBranch(t, "sha256", false)
}

func TestFetchMutatedBranchKeepGitDirSHA256(t *testing.T) {
	testFetchMutatedBranch(t, "sha256", true)
}

// testFetchMutatedBranch tests that if a branch is mutated in a way that previous
// ref becomes parent directory of new ref, causing collision to existing checkouts
func testFetchMutatedBranch(t *testing.T, format string, keepGitDir bool) {
	ctx := t.Context()
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}
	repo := setupGitRepo(t, format)
	cmd := exec.CommandContext(t.Context(), "git", "rev-parse", "feature")
	cmd.Dir = repo.mainPath

	out, err := cmd.Output()
	require.NoError(t, err)

	expLen := 40
	if format == "sha256" {
		expLen = 64
	}
	shaBranch := strings.TrimSpace(string(out))
	require.Equal(t, expLen, len(shaBranch))

	id := &GitIdentifier{Remote: repo.mainURL, Ref: "feature", KeepGitDir: keepGitDir}
	gs := setupGitSource(t, t.TempDir())

	g, err := gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	key1, pin1, _, done, err := g.CacheKey(ctx, nil, 0)
	require.NoError(t, err)
	require.True(t, done)

	ref, err := g.Snapshot(ctx, nil)
	require.NoError(t, err)
	ref.Release(t.Context())

	// mutate the branch to point to become parent dir
	cmd = exec.CommandContext(t.Context(), "git", "branch", "-D", "feature")
	cmd.Dir = repo.mainPath
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, string(out))

	cmd = exec.CommandContext(t.Context(), "git", "branch", "feature/new", shaBranch)
	cmd.Dir = repo.mainPath
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, string(out))

	id = &GitIdentifier{Remote: repo.mainURL, Ref: "feature/new", KeepGitDir: keepGitDir}

	g, err = gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	key2, pin2, _, done, err := g.CacheKey(ctx, nil, 0)
	require.NoError(t, err)
	require.True(t, done)

	if keepGitDir {
		require.NotEqual(t, key1, key2) // key contains new ref
	} else {
		require.Equal(t, key1, key2)
	}
	require.Equal(t, pin1, pin2)

	ref, err = g.Snapshot(ctx, nil)
	require.NoError(t, err)
	ref.Release(t.Context())
}

func TestMultipleTagAccessKeepGitDirSHA1(t *testing.T) {
	testMultipleTagAccess(t, true, "sha1")
}

func TestMultipleTagAccessSHA1(t *testing.T) {
	testMultipleTagAccess(t, false, "sha1")
}

func TestMultipleTagAccessKeepGitDirSHA256(t *testing.T) {
	testMultipleTagAccess(t, true, "sha256")
}

func TestMultipleTagAccessSHA256(t *testing.T) {
	testMultipleTagAccess(t, false, "sha256")
}

func testMultipleTagAccess(t *testing.T, keepGitDir bool, format string) {
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}

	t.Parallel()
	ctx := namespaces.WithNamespace(t.Context(), "buildkit-test")
	ctx = logProgressStreams(ctx, t)

	gs := setupGitSource(t, t.TempDir())

	repo := setupGitRepo(t, format)

	id := &GitIdentifier{Remote: repo.mainURL, KeepGitDir: keepGitDir, Ref: "a/v1.2.3"}

	g, err := gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	expLen := 40
	if format == "sha256" {
		expLen = 64
	}
	expPinLen := expLen
	if keepGitDir {
		expLen += 4
	}

	key1, pin1, _, _, err := g.CacheKey(ctx, nil, 0)
	require.NoError(t, err)
	if keepGitDir {
		require.GreaterOrEqual(t, len(key1), expLen)
	} else {
		require.Equal(t, expLen, len(key1))
	}
	require.Equal(t, expPinLen, len(pin1))

	ref1, err := g.Snapshot(ctx, nil)
	require.NoError(t, err)
	defer ref1.Release(t.Context())

	id2 := &GitIdentifier{Remote: repo.mainURL, KeepGitDir: keepGitDir, Ref: "a/v1.2.3-same"}
	g2, err := gs.Resolve(ctx, id2, nil, nil)
	require.NoError(t, err)

	key2, pin2, _, _, err := g2.CacheKey(ctx, nil, 0)
	require.NoError(t, err)
	if keepGitDir {
		require.GreaterOrEqual(t, len(key1), expLen)
	} else {
		require.Equal(t, expLen, len(key1))
	}
	require.Equal(t, expPinLen, len(pin2))

	require.Equal(t, pin1, pin2)
	if !keepGitDir {
		require.Equal(t, key1, key2)
		return
	}
	// key should be different because of the ref
	require.NotEqual(t, key1, key2)

	ref2, err := g2.Snapshot(ctx, nil)
	require.NoError(t, err)
	defer ref1.Release(t.Context())

	mount1, err := ref2.Mount(ctx, true, nil)
	require.NoError(t, err)

	lm1 := snapshot.LocalMounter(mount1)
	dir1, err := lm1.Mount()
	require.NoError(t, err)
	defer lm1.Unmount()

	workDir := t.TempDir()

	runShell(t, dir1, fmt.Sprintf(`git rev-parse a/v1.2.3 > %s/ref1`, workDir))

	dt1, err := os.ReadFile(filepath.Join(workDir, "ref1"))
	require.NoError(t, err)

	mount2, err := ref2.Mount(ctx, true, nil)
	require.NoError(t, err)

	lm2 := snapshot.LocalMounter(mount2)
	dir2, err := lm2.Mount()
	require.NoError(t, err)
	defer lm2.Unmount()

	runShell(t, dir2, fmt.Sprintf(`git rev-parse a/v1.2.3-same > %s/ref2`, workDir))

	dt2, err := os.ReadFile(filepath.Join(workDir, "ref2"))
	require.NoError(t, err)
	require.Equal(t, string(dt1), string(dt2))
}

func TestResolveMetadataObjectSHA1(t *testing.T) {
	testResolveMetadataObject(t, false, "sha1")
}

func TestResolveMetadataObjectKeepGitDirSHA1(t *testing.T) {
	testResolveMetadataObject(t, true, "sha1")
}

func TestResolveMetadataObjectSHA256(t *testing.T) {
	testResolveMetadataObject(t, false, "sha256")
}

func TestResolveMetadataObjectKeepGitDirSHA256(t *testing.T) {
	testResolveMetadataObject(t, true, "sha256")
}

func testResolveMetadataObject(t *testing.T, keepGitDir bool, format string) {
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}

	t.Parallel()
	ctx := namespaces.WithNamespace(t.Context(), "buildkit-test")
	ctx = logProgressStreams(ctx, t)

	gs := setupGitSource(t, t.TempDir())

	repo := setupGitRepo(t, format)

	id := &GitIdentifier{Remote: repo.mainURL, KeepGitDir: keepGitDir, Ref: "v1.2.3"}

	md, err := gs.ResolveMetadata(ctx, id, nil, nil, MetadataOpts{
		ReturnObject: true,
	})
	require.NoError(t, err)

	expLen := 40
	if format == "sha256" {
		expLen = 64
	}
	require.Len(t, md.Checksum, expLen)
	require.Len(t, md.CommitChecksum, expLen)

	tagObject, err := gitobject.Parse(md.TagObject)
	require.NoError(t, err)

	err = tagObject.VerifyChecksum(md.Checksum)
	require.NoError(t, err)

	tag, err := tagObject.ToTag()
	require.NoError(t, err)

	require.Equal(t, "v1.2.3", tag.Tag)
	require.Equal(t, "this is an annotated tag", tag.Message)
	require.Equal(t, "test-user", tag.Tagger.Name)
	require.Equal(t, "test-user@example.com", tag.Tagger.Email)

	tagTime := tag.Tagger.When
	require.NotNil(t, tagTime)
	require.WithinDuration(t, time.Now(), *tagTime, 5*time.Minute)

	require.Equal(t, "commit", tag.Type)
	require.Equal(t, md.CommitChecksum, tag.Object)

	commitObject, err := gitobject.Parse(md.CommitObject)
	require.NoError(t, err)

	err = commitObject.VerifyChecksum(md.CommitChecksum)
	require.NoError(t, err)

	commit, err := commitObject.ToCommit()
	require.NoError(t, err)

	require.Equal(t, "second", commit.Message)
	require.Equal(t, "test-user", commit.Author.Name)
	require.Equal(t, "test-user@example.com", commit.Author.Email)
	require.Equal(t, "test-user", commit.Committer.Name)
	require.Equal(t, "test-user@example.com", commit.Committer.Email)
	commitTime := commit.Committer.When
	require.NotNil(t, commitTime)
	require.WithinDuration(t, time.Now(), *commitTime, 5*time.Minute)

	require.Equal(t, 1, len(commit.Parents))
	require.Len(t, commit.Tree, len(md.Checksum))
}

func TestMultipleReposSHA1(t *testing.T) {
	testMultipleRepos(t, false, "sha1")
}

func TestMultipleReposKeepGitDir(t *testing.T) {
	testMultipleRepos(t, true, "sha1")
}

func TestMultipleReposSHA256(t *testing.T) {
	testMultipleRepos(t, false, "sha256")
}

func TestMultipleReposKeepGitDirSHA256(t *testing.T) {
	testMultipleRepos(t, true, "sha256")
}

func testMultipleRepos(t *testing.T, keepGitDir bool, format string) {
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}

	t.Parallel()
	ctx := namespaces.WithNamespace(t.Context(), "buildkit-test")
	ctx = logProgressStreams(ctx, t)

	gs := setupGitSource(t, t.TempDir())

	repo := setupGitRepo(t, format)

	repodir2 := t.TempDir()

	runShell(t, repodir2,
		"git -c init.defaultBranch=master init --object-format=sha1",
		"git config --local user.email test",
		"git config --local user.name test",
		"echo xyz > xyz",
		"git add xyz",
		"git commit -m initial",
	)
	repoURL2 := serveGitRepo(t, repodir2)

	id := &GitIdentifier{Remote: repo.mainURL, KeepGitDir: keepGitDir}
	id2 := &GitIdentifier{Remote: repoURL2, KeepGitDir: keepGitDir}

	g, err := gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	g2, err := gs.Resolve(ctx, id2, nil, nil)
	require.NoError(t, err)

	expLen := 40
	expLen2 := expLen
	if format == "sha256" {
		expLen = 64
	}
	expPinLen := expLen
	if keepGitDir {
		expLen += 4
		expLen2 += 4
	}

	key1, pin1, _, _, err := g.CacheKey(ctx, nil, 0)
	require.NoError(t, err)
	if keepGitDir {
		require.GreaterOrEqual(t, len(key1), expLen)
	} else {
		require.Equal(t, expLen, len(key1))
	}
	require.Equal(t, expPinLen, len(pin1))

	key2, pin2, _, _, err := g2.CacheKey(ctx, nil, 0)
	require.NoError(t, err)
	if keepGitDir {
		require.GreaterOrEqual(t, len(key2), expLen2)
	} else {
		require.Equal(t, expLen2, len(key2))
	}
	require.Equal(t, 40, len(pin2))

	require.NotEqual(t, key1, key2)
	require.NotEqual(t, pin1, pin2)

	ref1, err := g.Snapshot(ctx, nil)
	require.NoError(t, err)
	defer ref1.Release(t.Context())

	mount, err := ref1.Mount(ctx, true, nil)
	require.NoError(t, err)

	lm := snapshot.LocalMounter(mount)
	dir, err := lm.Mount()
	require.NoError(t, err)
	defer lm.Unmount()

	ref2, err := g2.Snapshot(ctx, nil)
	require.NoError(t, err)
	defer ref2.Release(t.Context())

	mount, err = ref2.Mount(ctx, true, nil)
	require.NoError(t, err)

	lm = snapshot.LocalMounter(mount)
	dir2, err := lm.Mount()
	require.NoError(t, err)
	defer lm.Unmount()

	dt, err := os.ReadFile(filepath.Join(dir, "def"))
	require.NoError(t, err)

	require.Equal(t, "bar\n", string(dt))

	dt, err = os.ReadFile(filepath.Join(dir2, "xyz"))
	require.NoError(t, err)

	require.Equal(t, "xyz\n", string(dt))
}

func TestCredentialRedaction(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}

	t.Parallel()
	ctx := namespaces.WithNamespace(t.Context(), "buildkit-test")
	ctx = logProgressStreams(ctx, t)

	gs := setupGitSource(t, t.TempDir())

	url := "https://user:keepthissecret@non-existant-host/user/private-repo.git"
	id := &GitIdentifier{Remote: url}

	g, err := gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	_, _, _, _, err = g.CacheKey(ctx, nil, 0)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "keepthissecret")
}

func TestSubmoduleSubdirSHA1(t *testing.T) {
	testSubmoduleSubdir(t, false, "sha1")
}

func TestSubmoduleSubdirKeepGitDirSHA1(t *testing.T) {
	testSubmoduleSubdir(t, true, "sha1")
}

func TestSubmoduleSubdirSHA256(t *testing.T) {
	testSubmoduleSubdir(t, false, "sha256")
}

func TestSubmoduleSubdirKeepGitDirSHA256(t *testing.T) {
	testSubmoduleSubdir(t, true, "sha256")
}

func testSubmoduleSubdir(t *testing.T, keepGitDir bool, format string) {
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}
	t.Parallel()
	ctx := namespaces.WithNamespace(t.Context(), "buildkit-test")
	ctx = logProgressStreams(ctx, t)

	gs := setupGitSource(t, t.TempDir())

	repo := setupGitRepo(t, format)

	id := &GitIdentifier{Remote: repo.mainURL, KeepGitDir: keepGitDir, Ref: "feature", Subdir: "sub"}

	g, err := gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	key1, pin1, _, done, err := g.CacheKey(ctx, nil, 0)
	require.NoError(t, err)
	require.True(t, done)

	expLen := 44
	expPinLen := 40
	if format == "sha256" {
		expLen = 68
		expPinLen = 64
	}
	require.GreaterOrEqual(t, len(key1), expLen)
	require.Equal(t, expPinLen, len(pin1))

	ref1, err := g.Snapshot(ctx, nil)
	require.NoError(t, err)
	defer ref1.Release(t.Context())

	mount, err := ref1.Mount(ctx, true, nil)
	require.NoError(t, err)

	lm := snapshot.LocalMounter(mount)
	dir, err := lm.Mount()
	require.NoError(t, err)
	defer lm.Unmount()

	dt, err := os.ReadFile(filepath.Join(dir, "subfile"))
	require.NoError(t, err)

	require.Equal(t, "subcontents\n", string(dt))
}

func TestCheckSignaturesSHA1(t *testing.T) {
	testCheckSignatures(t, false, "sha1")
}

func TestCheckSignaturesKeepGitDirSHA1(t *testing.T) {
	testCheckSignatures(t, true, "sha1")
}

func TestCheckSignaturesSHA256(t *testing.T) {
	testCheckSignatures(t, false, "sha256")
}

func TestCheckSignaturesKeepGitDirSHA256(t *testing.T) {
	testCheckSignatures(t, true, "sha256")
}

func testCheckSignatures(t *testing.T, keepGitDir bool, format string) {
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}
	t.Parallel()
	requireSignFixtures(t)
	ctx := namespaces.WithNamespace(t.Context(), "buildkit-test")
	ctx = logProgressStreams(ctx, t)

	gs := setupGitSource(t, t.TempDir())

	repo := setupGitRepo(t, format)

	id := &GitIdentifier{Remote: repo.mainURL, KeepGitDir: keepGitDir, Ref: "a/v1.2.3"}

	md, err := gs.ResolveMetadata(ctx, id, nil, nil, MetadataOpts{
		ReturnObject: true,
	})
	require.NoError(t, err)

	ob, err := gitobject.Parse(md.CommitObject)
	require.NoError(t, err)
	require.Greater(t, len(ob.Signature), 50)

	fixturesBase := os.Getenv("BUILDKIT_TEST_SIGN_FIXTURES")

	fixturesRoot, err := os.OpenRoot(fixturesBase)
	require.NoError(t, err)
	defer fixturesRoot.Close()

	user1GPGPub, err := fixturesRoot.ReadFile("user1.gpg.pub")
	require.NoError(t, err)

	err = gitsign.VerifySignature(ob, user1GPGPub, nil)
	require.NoError(t, err)

	user2GPGPub, err := fixturesRoot.ReadFile("user2.gpg.pub")
	require.NoError(t, err)

	err = gitsign.VerifySignature(ob, user2GPGPub, nil)
	require.ErrorContains(t, err, "signature made by unknown entity")
	require.ErrorContains(t, err, "signature by")

	mergedWrongFirst := append(append([]byte{}, user2GPGPub...), '\n')
	mergedWrongFirst = append(mergedWrongFirst, user1GPGPub...)

	err = gitsign.VerifySignature(ob, mergedWrongFirst, nil)
	require.NoError(t, err)

	mergedRightFirst := append(append([]byte{}, user1GPGPub...), '\n')
	mergedRightFirst = append(mergedRightFirst, user2GPGPub...)

	err = gitsign.VerifySignature(ob, mergedRightFirst, nil)
	require.NoError(t, err)

	id = &GitIdentifier{Remote: repo.mainURL, KeepGitDir: keepGitDir, Ref: "v1.2.3"}

	md, err = gs.ResolveMetadata(ctx, id, nil, nil, MetadataOpts{
		ReturnObject: true,
	})
	require.NoError(t, err)

	ob, err = gitobject.Parse(md.TagObject)
	require.NoError(t, err)
	require.Greater(t, len(ob.Signature), 50)

	sshkey1, err := fixturesRoot.ReadFile("user1.ssh.pub")
	require.NoError(t, err)

	sshkey2, err := fixturesRoot.ReadFile("user2.ssh.pub")
	require.NoError(t, err)

	err = gitsign.VerifySignature(ob, sshkey2, nil)
	require.NoError(t, err)

	err = gitsign.VerifySignature(ob, sshkey1, nil)
	require.ErrorContains(t, err, "failed to verify ssh signature")
	require.ErrorContains(t, err, "public key does not match")

	cob, err := gitobject.Parse(md.CommitObject)
	require.NoError(t, err)

	err = gitsign.VerifySignature(cob, sshkey1, nil)
	require.NoError(t, err)

	err = gitsign.VerifySignature(cob, sshkey2, nil)
	require.ErrorContains(t, err, "failed to verify ssh signature")
	require.ErrorContains(t, err, "public key does not match")
}

func TestVerifySignaturesSHA1(t *testing.T) {
	testVerifySignatures(t, false, "sha1")
}

func TestVerifySignaturesKeepGitDirSHA1(t *testing.T) {
	testVerifySignatures(t, true, "sha1")
}

func TestVerifySignaturesSHA256(t *testing.T) {
	testVerifySignatures(t, false, "sha256")
}

func TestVerifySignaturesKeepGitDirSHA256(t *testing.T) {
	testVerifySignatures(t, true, "sha256")
}

func testVerifySignatures(t *testing.T, keepGitDir bool, format string) {
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}
	t.Parallel()
	requireSignFixtures(t)
	ctx := namespaces.WithNamespace(t.Context(), "buildkit-test")
	ctx = logProgressStreams(ctx, t)

	gs := setupGitSource(t, t.TempDir())

	repo := setupGitRepo(t, format)

	fixturesBase := os.Getenv("BUILDKIT_TEST_SIGN_FIXTURES")

	fixturesRoot, err := os.OpenRoot(fixturesBase)
	require.NoError(t, err)
	defer fixturesRoot.Close()

	user1GPGPub, err := fixturesRoot.ReadFile("user1.gpg.pub")
	require.NoError(t, err)

	user2GPGPub, err := fixturesRoot.ReadFile("user2.gpg.pub")
	require.NoError(t, err)

	user1SSHPub, err := fixturesRoot.ReadFile("user1.ssh.pub")
	require.NoError(t, err)

	user2SSHPub, err := fixturesRoot.ReadFile("user2.ssh.pub")
	require.NoError(t, err)

	// a/v1.2.3 commit is signed by user1 gpg
	// v1.2.3 commit is signed by user1 ssh
	// v1.2.3 is a signed tag by user2 ssh
	// v1.2.3-special is not signed

	id := &GitIdentifier{
		Remote:     repo.mainURL,
		KeepGitDir: keepGitDir,
		Ref:        "a/v1.2.3",
		VerifySignature: &GitSignatureVerifyOptions{
			PubKey: user2GPGPub, // wrong key
		},
	}

	gsi, err := gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	_, _, _, _, err = gsi.CacheKey(ctx, nil, 0)
	require.ErrorContains(t, err, "signature made by unknown entity")
	require.ErrorContains(t, err, "signature by")

	id = &GitIdentifier{
		Remote:     repo.mainURL,
		KeepGitDir: keepGitDir,
		Ref:        "v1.2.3-special",
		VerifySignature: &GitSignatureVerifyOptions{
			PubKey: user2GPGPub,
		},
	}

	gsi, err = gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	_, _, _, _, err = gsi.CacheKey(ctx, nil, 0)
	require.ErrorContains(t, err, "git object is not signed")

	id = &GitIdentifier{
		Remote:     repo.mainURL,
		KeepGitDir: keepGitDir,
		Ref:        "a/v1.2.3",
		VerifySignature: &GitSignatureVerifyOptions{
			PubKey: user1GPGPub, // correct
		},
	}

	gsi, err = gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	_, pin, _, done, err := gsi.CacheKey(ctx, nil, 0)
	require.NoError(t, err)
	require.True(t, done)

	expLen := 40
	if format == "sha256" {
		expLen = 64
	}
	require.Equal(t, expLen, len(pin))

	id = &GitIdentifier{
		Remote:     repo.mainURL,
		KeepGitDir: keepGitDir,
		Ref:        "a/v1.2.3", // not signed tag
		VerifySignature: &GitSignatureVerifyOptions{
			PubKey:           user1GPGPub,
			RequireSignedTag: true,
		},
	}

	gsi, err = gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	_, _, _, _, err = gsi.CacheKey(ctx, nil, 0)
	require.ErrorContains(t, err, "signed tag required but no signed tag found")

	// signed tag can be validated via commit signature
	id = &GitIdentifier{
		Remote:     repo.mainURL,
		KeepGitDir: keepGitDir,
		Ref:        "v1.2.3",
		VerifySignature: &GitSignatureVerifyOptions{
			PubKey:           user1SSHPub,
			RequireSignedTag: false,
		},
	}

	gsi, err = gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	_, pin, _, done, err = gsi.CacheKey(ctx, nil, 0)
	require.NoError(t, err)
	require.True(t, done)
	require.Equal(t, expLen, len(pin))

	// but not when signed tag is required
	id = &GitIdentifier{
		Remote:     repo.mainURL,
		KeepGitDir: keepGitDir,
		Ref:        "v1.2.3",
		VerifySignature: &GitSignatureVerifyOptions{
			PubKey:           user1SSHPub,
			RequireSignedTag: true,
		},
	}

	gsi, err = gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	_, _, _, _, err = gsi.CacheKey(ctx, nil, 0)
	require.ErrorContains(t, err, "failed to verify ssh signature")

	// correct key for signed tag
	id = &GitIdentifier{
		Remote:     repo.mainURL,
		KeepGitDir: keepGitDir,
		Ref:        "v1.2.3",
		VerifySignature: &GitSignatureVerifyOptions{
			PubKey:           user2SSHPub,
			RequireSignedTag: true,
		},
	}

	gsi, err = gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	_, pin, _, done, err = gsi.CacheKey(ctx, nil, 0)
	require.NoError(t, err)
	require.True(t, done)
	require.Equal(t, expLen, len(pin))

	// repeat three last checks via ResolveSourceMetadata
	id = &GitIdentifier{
		Remote:     repo.mainURL,
		KeepGitDir: keepGitDir,
		Ref:        "v1.2.3",
		VerifySignature: &GitSignatureVerifyOptions{
			PubKey:           user1SSHPub,
			RequireSignedTag: false,
		},
	}

	_, err = gs.ResolveMetadata(ctx, id, nil, nil, MetadataOpts{})
	require.NoError(t, err)

	id = &GitIdentifier{
		Remote:     repo.mainURL,
		KeepGitDir: keepGitDir,
		Ref:        "v1.2.3",
		VerifySignature: &GitSignatureVerifyOptions{
			PubKey:           user1SSHPub,
			RequireSignedTag: true,
		},
	}

	_, err = gs.ResolveMetadata(ctx, id, nil, nil, MetadataOpts{})
	require.ErrorContains(t, err, "failed to verify ssh signature")

	id = &GitIdentifier{
		Remote:     repo.mainURL,
		KeepGitDir: keepGitDir,
		Ref:        "v1.2.3",
		VerifySignature: &GitSignatureVerifyOptions{
			PubKey:           user2SSHPub,
			RequireSignedTag: true,
		},
	}

	_, err = gs.ResolveMetadata(ctx, id, nil, nil, MetadataOpts{})
	require.NoError(t, err)
}

func TestSubdir(t *testing.T) {
	testSubdir(t, false)
}
func TestSubdirKeepGitDir(t *testing.T) {
	testSubdir(t, true)
}

func testSubdir(t *testing.T, keepGitDir bool) {
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}

	t.Parallel()

	ctx := logProgressStreams(t.Context(), t)

	gs := setupGitSource(t, t.TempDir())

	repodir := t.TempDir()

	runShell(t, repodir,
		"git -c init.defaultBranch=master init --object-format=sha1",
		"git config --local user.email test",
		"git config --local user.name test",
		"echo foo > abc",
		"mkdir sub",
		"echo abc > sub/bar",
		"git add abc sub",
		"git commit -m initial",
	)

	repoURL := serveGitRepo(t, repodir)
	id := &GitIdentifier{Remote: repoURL, KeepGitDir: keepGitDir, Subdir: "sub"}

	g, err := gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	key1, pin1, _, done, err := g.CacheKey(ctx, nil, 0)
	require.NoError(t, err)
	require.True(t, done)

	expLen := 44
	if keepGitDir {
		expLen += 4
		require.GreaterOrEqual(t, len(key1), expLen)
	} else {
		require.Equal(t, expLen, len(key1))
	}
	require.Equal(t, 40, len(pin1))

	ref1, err := g.Snapshot(ctx, nil)
	require.NoError(t, err)
	defer ref1.Release(t.Context())

	mount, err := ref1.Mount(ctx, true, nil)
	require.NoError(t, err)

	lm := snapshot.LocalMounter(mount)
	dir, err := lm.Mount()
	require.NoError(t, err)
	defer lm.Unmount()

	fis, err := os.ReadDir(dir)
	require.NoError(t, err)

	require.Equal(t, 1, len(fis))

	dt, err := os.ReadFile(filepath.Join(dir, "bar"))
	require.NoError(t, err)

	require.Equal(t, "abc\n", string(dt))
}

func setupGitSource(t *testing.T, tmpdir string) *Source {
	snapshotter, err := native.NewSnapshotter(filepath.Join(tmpdir, "snapshots"))
	require.NoError(t, err)

	store, err := local.NewStore(tmpdir)
	require.NoError(t, err)

	db, err := bolt.Open(filepath.Join(tmpdir, "containerdmeta.db"), 0644, nil)
	require.NoError(t, err)

	mdb := ctdmetadata.NewDB(db, store, map[string]snapshots.Snapshotter{
		"native": snapshotter,
	})

	md, err := metadata.NewStore(filepath.Join(tmpdir, "metadata.db"))
	require.NoError(t, err)
	lm := leaseutil.WithNamespace(ctdmetadata.NewLeaseManager(mdb), "buildkit")
	c := mdb.ContentStore()
	applier := winlayers.NewFileSystemApplierWithWindows(c, apply.NewFileSystemApplier(c))
	differ := winlayers.NewWalkingDiffWithWindows(c, walking.NewWalkingDiff(c))

	cm, err := cache.NewManager(cache.ManagerOpt{
		Snapshotter:    snapshot.FromContainerdSnapshotter("native", containerdsnapshot.NSSnapshotter("buildkit", mdb.Snapshotter("native")), nil),
		MetadataStore:  md,
		LeaseManager:   lm,
		ContentStore:   c,
		Applier:        applier,
		Differ:         differ,
		GarbageCollect: mdb.GarbageCollect,
		Root:           tmpdir,
		MountPoolRoot:  filepath.Join(tmpdir, "cachemounts"),
	})
	require.NoError(t, err)

	gs, err := NewSource(Opt{
		CacheAccessor: cm,
	})
	require.NoError(t, err)

	return gs
}

type testJobContext struct {
	compatibilityVersion int
}

func (j testJobContext) Session() session.Group {
	return nil
}

func (j testJobContext) Cleanup(func() error) error {
	return nil
}

func (j testJobContext) ResolverCache() solver.ResolverCache {
	return nil
}

func (j testJobContext) CompatibilityVersion() (int, error) {
	return j.compatibilityVersion, nil
}

func gitSnapshotMode(ctx context.Context, t *testing.T, gs *Source, id *GitIdentifier, jobCtx solver.JobContext) os.FileMode {
	t.Helper()

	g, err := gs.Resolve(ctx, id, nil, nil)
	require.NoError(t, err)

	_, _, _, done, err := g.CacheKey(ctx, jobCtx, 0)
	require.NoError(t, err)
	require.True(t, done)

	ref, err := g.Snapshot(ctx, jobCtx)
	require.NoError(t, err)
	defer ref.Release(t.Context())

	mount, err := ref.Mount(ctx, true, nil)
	require.NoError(t, err)

	lm := snapshot.LocalMounter(mount)
	dir, err := lm.Mount()
	require.NoError(t, err)
	defer lm.Unmount()

	st, err := os.Lstat(filepath.Join(dir, "def"))
	require.NoError(t, err)

	return st.Mode() & os.ModePerm
}

type gitRepoFixture struct {
	mainPath, subPath string // Filesystem paths to the respective repos
	mainURL, subURL   string // HTTP URLs for the respective repos
}

func checkSignFixtures() error {
	fixturesPath, ok := os.LookupEnv(signFixturesPathEnv)
	if !ok {
		return errors.Errorf("environment variable %s must be set to run signing tests", signFixturesPathEnv)
	}

	for _, method := range []string{"gpg", "ssh"} {
		for _, user := range []string{"user1", "user2"} {
			path := filepath.Join(fixturesPath, user+"."+method+".gitconfig")
			_, err := os.Stat(path)
			if err != nil {
				return errors.Errorf("missing signing fixture at %s", path)
			}
		}
	}
	return nil
}

func requireSignFixtures(t *testing.T) {
	t.Helper()
	require.NoError(t, checkSignFixtures())
}

func setupGitRepo(t *testing.T, format string) gitRepoFixture {
	t.Helper()
	dir := t.TempDir()
	srv := serveGitRepo(t, dir)
	fixture := gitRepoFixture{
		subPath:  filepath.Join(dir, "sub"),
		subURL:   srv + "/sub",
		mainPath: filepath.Join(dir, "main"),
		mainURL:  srv + "/main",
	}
	require.NoError(t, os.MkdirAll(fixture.subPath, 0700))
	require.NoError(t, os.MkdirAll(fixture.mainPath, 0700))

	withSignatures := checkSignFixtures() == nil

	withSign := func(user, method string) []string {
		return []string{
			"GIT_CONFIG_GLOBAL=" + filepath.Join(os.Getenv(signFixturesPathEnv), user+"."+method+".gitconfig"),
		}
	}

	runShell(t, fixture.subPath,
		"git -c init.defaultBranch=master init --object-format="+format,
		"git config --local user.email test",
		"git config --local user.name test",
		"echo subcontents > subfile",
		"git add subfile",
		"git commit -m initial",
	)
	// * (refs/heads/feature) withsub
	// * feature
	// * (HEAD -> refs/heads/master, tag: refs/tags/lightweight-tag) third
	// | * ref only
	// | * commit only
	// | * (tag: refs/tags/v1.2.3-special) tagonly-leaf
	// |/
	// * (tag: refs/tags/v1.2.3) second
	// * (tag: refs/tags/a/v1.2.3, refs/tags/a/v1.2.3-same) initial
	runShell(t, fixture.mainPath,
		"git -c init.defaultBranch=master init --object-format="+format,
		"git config --local user.email test-user@example.com",
		"git config --local user.name test-user",

		"echo foo > abc",
		"git add abc",
	)
	if withSignatures {
		runShellEnv(t, fixture.mainPath, withSign("user1", "gpg"),
			"git commit -S -m initial",
		)
	} else {
		runShell(t, fixture.mainPath,
			"git commit -m initial",
		)
	}
	runShell(t, fixture.mainPath,
		"git tag --no-sign a/v1.2.3",
		"git tag --no-sign a/v1.2.3-same",
		"echo bar > def",
		"mkdir subdir",
		"echo subcontents > subdir/subfile",
		"git add def subdir",
	)

	if withSignatures {
		runShellEnv(t, fixture.mainPath, withSign("user1", "ssh"),
			"git commit -S -m second",
		)
		runShellEnv(t, fixture.mainPath, withSign("user2", "ssh"),
			"git tag -s -a -m \"this is an annotated tag\" v1.2.3",
		)
	} else {
		runShell(t, fixture.mainPath,
			"git commit -m second",
			"git tag -a -m \"this is an annotated tag\" v1.2.3",
		)
	}

	runShell(t, fixture.mainPath,
		"echo foo > bar",
		"git add bar",
		"git commit -m tagonly-leaf",
		"git tag --no-sign v1.2.3-special",

		"echo foo2 > bar2",
		"git add bar2",
		"git commit -m \"commit only\"",
		"echo foo3 > bar3",
		"git add bar3",
		"git commit -m \"ref only\"",
		"git update-ref refs/special $(git rev-parse HEAD)",

		// switch master back to v1.2.3
		"git checkout -B master v1.2.3",

		"echo sbb > foo13",
		"git add foo13",
		"git commit -m third",
		"git tag --no-sign lightweight-tag",

		"git checkout -B feature",

		"echo baz > ghi",
		"git add ghi",
		"git commit -m feature",
		"git update-ref refs/test $(git rev-parse HEAD)",

		"git submodule add "+fixture.subURL+" sub",
		"git add -A",
		"git commit -m withsub",

		"git checkout master",

		// "git log --oneline --graph --decorate=full --all",
	)
	return fixture
}

func serveGitRepo(t *testing.T, root string) string {
	t.Helper()
	gitpath, err := exec.LookPath("git")
	require.NoError(t, err)
	gitversion, _ := exec.CommandContext(t.Context(), gitpath, "version").CombinedOutput()
	t.Logf("%s", gitversion) // E.g. "git version 2.30.2"

	// Serve all repositories under root using the Smart HTTP protocol so
	// they can be cloned as we explicitly disable the file protocol.
	// (Another option would be to use `git daemon` and the Git protocol,
	// but that listens on a fixed port number which is a recipe for
	// disaster in CI. Funnily enough, `git daemon --port=0` works but there
	// is no easy way to discover which port got picked!)

	githttp := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var logs bytes.Buffer
		(&cgi.Handler{
			Path: gitpath,
			Args: []string{"http-backend"},
			Dir:  root,
			Env: []string{
				"GIT_PROJECT_ROOT=" + root,
				"GIT_HTTP_EXPORT_ALL=1",
			},
			Stderr: &logs,
		}).ServeHTTP(w, r)
		if logs.Len() == 0 {
			return
		}
		for {
			line, err := logs.ReadString('\n')
			t.Log("git-http-backend: " + line)
			if err != nil {
				break
			}
		}
	})
	server := httptest.NewServer(&githttp)
	t.Cleanup(server.Close)
	return server.URL
}

func runShell(t *testing.T, dir string, cmds ...string) {
	t.Helper()
	runShellEnv(t, dir, nil, cmds...)
}

func runShellEnv(t *testing.T, dir string, env []string, cmds ...string) {
	t.Helper()
	for _, args := range cmds {
		var cmd *exec.Cmd
		if runtime.GOOS == "windows" {
			cmd = exec.CommandContext(t.Context(), "powershell", "-command", args)
		} else {
			cmd = exec.CommandContext(t.Context(), "sh", "-c", args)
		}
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), env...)
		// cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		require.NoErrorf(t, cmd.Run(), "error running %v", args)
	}
}

func logProgressStreams(ctx context.Context, t *testing.T) context.Context {
	pr, ctx, cancel := progress.NewContext(ctx)
	done := make(chan struct{})
	t.Cleanup(func() {
		cancel(errors.WithStack(context.Canceled))
		<-done
	})
	go func() {
		defer close(done)
		for {
			prog, err := pr.Read(ctx)
			if err != nil {
				return
			}
			for _, log := range prog {
				switch lsys := log.Sys.(type) {
				case client.VertexLog:
					var stream string
					switch lsys.Stream {
					case 1:
						stream = "stdout"
					case 2:
						stream = "stderr"
					default:
						stream = strconv.FormatInt(int64(lsys.Stream), 10)
					}
					t.Logf("(%v) %s", stream, lsys.Data)
				default:
					t.Logf("(%T) %+v", log.Sys, log)
				}
			}
		}
	}()
	return ctx
}

func TestResetSnapshotMtimes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Create a tree:
	//   dir/
	//   dir/file.txt
	//   dir/subdir/
	//   dir/subdir/nested.txt
	//   dir/link -> file.txt  (symlink)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "subdir"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "file.txt"), []byte("hello"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "subdir", "nested.txt"), []byte("world"), 0644))
	require.NoError(t, os.Symlink("file.txt", filepath.Join(dir, "link")))

	target := time.Date(2023, 6, 15, 12, 0, 0, 0, time.UTC)
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	require.NoError(t, resetSnapshotMtimes(root, target))
	require.NoError(t, root.Close())

	// Regular files should have mtime set
	fi, err := os.Lstat(filepath.Join(dir, "file.txt"))
	require.NoError(t, err)
	require.Equal(t, target, fi.ModTime().UTC())

	fi, err = os.Lstat(filepath.Join(dir, "subdir", "nested.txt"))
	require.NoError(t, err)
	require.Equal(t, target, fi.ModTime().UTC())

	// Directories should have mtime set
	fi, err = os.Lstat(dir)
	require.NoError(t, err)
	require.Equal(t, target, fi.ModTime().UTC())

	fi, err = os.Lstat(filepath.Join(dir, "subdir"))
	require.NoError(t, err)
	require.Equal(t, target, fi.ModTime().UTC())

	assertSymlinkMtime(t, filepath.Join(dir, "link"), target)

	// Verify symlink itself still exists and points correctly
	linkTarget, err := os.Readlink(filepath.Join(dir, "link"))
	require.NoError(t, err)
	require.Equal(t, "file.txt", linkTarget)
}

// TestBundleStagedRefShape verifies that the unified metadata-resolution
// path returns the same ref shape for a bundle as for an origin fetch:
// resolving the symbolic ref "master" must yield Metadata.Ref ==
// "refs/heads/master", not "refs/tags/master" (which is what the shared
// bare repo carries after the main-path fetch maps branches into tags/*).
func TestBundleStagedRefShape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}

	t.Parallel()
	ctx := namespaces.WithNamespace(t.Context(), "buildkit-test")
	ctx = logProgressStreams(ctx, t)

	// Build a source-of-truth git repo with a single commit on master.
	seedDir := t.TempDir()
	runShell(t, seedDir,
		"git -c init.defaultBranch=master init",
		"git config --local user.email test@example.com",
		"git config --local user.name test",
		"echo hello > file.txt",
		"git add file.txt",
		"git commit -m initial",
	)
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "HEAD")
	cmd.Dir = seedDir
	out, err := cmd.Output()
	require.NoError(t, err)
	headSha := strings.TrimSpace(string(out))

	// Create a bundle of refs/heads/master, then import it into a fresh
	// bare repo — emulating stageBundle's output. ls-remote against its
	// file:// URL should see refs/heads/master.
	bundlePath := filepath.Join(t.TempDir(), "bundle.pack")
	cmd = exec.CommandContext(ctx, "git", "bundle", "create", bundlePath, "refs/heads/master")
	cmd.Dir = seedDir
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, "bundle create: %s", out)

	stagedRepoDir := filepath.Join(t.TempDir(), "repo.git")
	require.NoError(t, os.MkdirAll(stagedRepoDir, 0700))
	runShell(t, stagedRepoDir,
		"git -c init.defaultBranch=master init --bare",
		"git fetch "+bundlePath+" +refs/*:refs/*",
	)

	gs := setupGitSource(t, t.TempDir())
	gsh := &gitSourceHandler{
		src:    GitIdentifier{Remote: "https://example.com/repo.git", Ref: "master", Checksum: headSha},
		Source: gs,
	}

	md, err := gsh.resolveMetadataFromURL(ctx, nil, "file://"+stagedRepoDir)
	require.NoError(t, err)
	require.Equal(t, "refs/heads/master", md.Ref,
		"bundle-mode resolveMetadataFromURL should return refs/heads/master (parity with origin path)")
	require.Equal(t, headSha, md.Checksum)
}

func TestGetDefaultBranchRejectsDashPrefixedRef(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Depends on git shell helpers")
	}

	t.Parallel()
	ctx := t.Context()

	work := t.TempDir()
	runShell(t, work,
		"git init -q seed",
		"git -C seed -c user.email=test@example.com -c user.name=test commit -q --allow-empty -m seed",
		"git clone -q --bare seed mal.git",
	)

	shaCmd := exec.CommandContext(ctx, "git", "-C", filepath.Join(work, "seed"), "rev-parse", "HEAD") //nolint:gosec // test uses t.TempDir-owned path
	out, err := shaCmd.Output()
	require.NoError(t, err)
	sha := strings.TrimSpace(string(out))

	malDir := filepath.Join(work, "mal.git")
	require.NoError(t, os.RemoveAll(filepath.Join(malDir, "refs", "heads")))
	require.NoError(t, os.WriteFile(filepath.Join(malDir, "packed-refs"),
		fmt.Appendf(nil, "# pack-refs with: peeled fully-peeled sorted\n%s refs/heads/--upload-pack=/tmp/evil.sh\n", sha), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(malDir, "HEAD"),
		[]byte("ref: refs/heads/--upload-pack=/tmp/evil.sh\n"), 0600))

	ref, err := getDefaultBranch(ctx, gitutil.NewGitCLI(), "file://"+malDir)
	require.ErrorContains(t, err, `invalid git ref "--upload-pack=/tmp/evil.sh"`)
	require.Empty(t, ref)
}

func TestGitCLIAdvice(t *testing.T) {
	run := func(t *testing.T, gitAdvice bool) (env, args []string) {
		t.Helper()
		cli := gitCLI(gitutil.WithGitAdvice(gitAdvice), gitutil.WithExec(func(ctx context.Context, cmd *exec.Cmd) error {
			env = append([]string(nil), cmd.Env...)
			args = append([]string(nil), cmd.Args...)
			return nil
		}))
		_, err := cli.Run(t.Context(), "status")
		require.NoError(t, err)
		return env, args
	}

	t.Run("disabled by default", func(t *testing.T) {
		env, args := run(t, false)
		require.Contains(t, env, "GIT_ADVICE=0")
		require.Contains(t, args, "advice.detachedHead=false")
	})

	t.Run("enabled", func(t *testing.T) {
		env, args := run(t, true)
		require.Contains(t, env, "GIT_ADVICE=1")
		require.NotContains(t, args, "advice.detachedHead=false")
	})
}

func TestFetchCommitForBundleUsesOptionTerminator(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	var args []string
	git := gitutil.NewGitCLI(gitutil.WithExec(func(ctx context.Context, cmd *exec.Cmd) error {
		args = append([]string(nil), cmd.Args...)
		return nil
	}))

	sharedURL := "file:///tmp/shared.git"
	commit := "--upload-pack=/tmp/evil.sh"
	err := fetchCommitForBundle(ctx, git, sharedURL, commit)
	require.NoError(t, err)

	fetchIdx := -1
	for i, arg := range args {
		if arg == "fetch" {
			fetchIdx = i
			break
		}
	}
	require.NotEqual(t, -1, fetchIdx, "fake git args: %v", args)
	require.GreaterOrEqual(t, len(args), fetchIdx+4, "fake git args: %v", args)
	require.Equal(t, sharedURL, args[fetchIdx+1])
	require.Equal(t, "--", args[fetchIdx+2])
	require.Equal(t, commit, args[fetchIdx+3])
}

func TestDetectBundleSHA256(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Depends on git bundle support exercised via shell helpers")
	}

	t.Parallel()
	ctx := logProgressStreams(t.Context(), t)

	for _, format := range []string{"sha1", "sha256"} {
		t.Run(format, func(t *testing.T) {
			repo := setupGitRepo(t, format)
			bundlePath := filepath.Join(t.TempDir(), "bundle.pack")
			runShell(t, repo.mainPath, "git bundle create "+bundlePath+" refs/heads/master")

			traceCtx, logs := captureProgressLogs(ctx, t)
			sha256, err := detectBundleSHA256(traceCtx, bundlePath, false, true)
			require.NoError(t, err)
			require.Equal(t, format == "sha256", sha256)
			require.Eventually(t, func() bool {
				return strings.Contains(logs.String(), " ls-remote -- ")
			}, 5*time.Second, 50*time.Millisecond)

			stagedRepoDir := filepath.Join(t.TempDir(), "repo.git")
			require.NoError(t, os.MkdirAll(stagedRepoDir, 0700))

			git := gitCLI(gitutil.WithGitDir(stagedRepoDir), gitutil.WithArgs("-c", "init.defaultObjectFormat=sha256"))
			require.NoError(t, initRepo(ctx, git, sha256, "--bare"))
			_, err = git.Run(ctx, "fetch", bundlePath, "+refs/*:refs/*")
			require.NoError(t, err)
			_, err = git.Run(ctx, "cat-file", "-e", "refs/heads/master^{commit}")
			require.NoError(t, err)
		})
	}
}

func TestCommitTimeMtimesSHA1(t *testing.T) {
	testCommitTimeMtimes(t, "sha1", false, "")
}

func TestCommitTimeMtimesKeepGitDirSHA1(t *testing.T) {
	testCommitTimeMtimes(t, "sha1", true, "")
}

func TestCommitTimeMtimesSubdirSHA1(t *testing.T) {
	testCommitTimeMtimes(t, "sha1", false, "subdir")
}

func TestCommitTimeMtimesSHA256(t *testing.T) {
	testCommitTimeMtimes(t, "sha256", false, "")
}

func TestCommitTimeMtimesKeepGitDirSHA256(t *testing.T) {
	testCommitTimeMtimes(t, "sha256", true, "")
}

func TestCompatibility014FileModes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}

	t.Parallel()
	ctx := logProgressStreams(t.Context(), t)

	gs := setupGitSource(t, t.TempDir())
	repo := setupGitRepo(t, "sha1")
	id := &GitIdentifier{Remote: repo.mainURL, Ref: "master"}

	currentMode := gitSnapshotMode(ctx, t, gs, id, testJobContext{compatibilityVersion: compat.CompatibilityVersionCurrent})
	compat013Mode := gitSnapshotMode(ctx, t, gs, id, testJobContext{compatibilityVersion: compat.CompatibilityVersion013})

	require.Equal(t, os.FileMode(0o644), currentMode)
	require.Equal(t, os.FileMode(0o666), compat013Mode)
}

func testCommitTimeMtimes(t *testing.T, format string, keepGitDir bool, subdir string) {
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}

	t.Parallel()
	ctx := logProgressStreams(t.Context(), t)

	gs := setupGitSource(t, t.TempDir())
	repo := setupGitRepo(t, format)

	// Get the commit timestamp of the master branch
	cmd := exec.CommandContext(ctx, "git", "log", "-1", "--format=%ct", "master^{commit}")
	cmd.Dir = repo.mainPath
	out, err := cmd.Output()
	require.NoError(t, err)
	ts, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	require.NoError(t, err)
	expectedTime := time.Unix(ts, 0)

	// Snapshot without MTime=commit
	idDefault := &GitIdentifier{Remote: repo.mainURL, KeepGitDir: keepGitDir, Subdir: subdir}
	gDefault, err := gs.Resolve(ctx, idDefault, nil, nil)
	require.NoError(t, err)
	keyDefault, _, _, _, err := gDefault.CacheKey(ctx, nil, 0)
	require.NoError(t, err)

	// Snapshot with MTime=commit
	idCommit := &GitIdentifier{Remote: repo.mainURL, KeepGitDir: keepGitDir, Subdir: subdir, MTime: "commit"}
	gCommit, err := gs.Resolve(ctx, idCommit, nil, nil)
	require.NoError(t, err)
	keyCommit, _, _, _, err := gCommit.CacheKey(ctx, nil, 0)
	require.NoError(t, err)

	// Cache keys must differ
	require.NotEqual(t, keyDefault, keyCommit)
	require.Contains(t, keyCommit, "(mtime=commit)")

	refCommit, err := gCommit.Snapshot(ctx, nil)
	require.NoError(t, err)
	defer refCommit.Release(t.Context())

	mount, err := refCommit.Mount(ctx, true, nil)
	require.NoError(t, err)
	lm := snapshot.LocalMounter(mount)
	dir, err := lm.Mount()
	require.NoError(t, err)
	defer lm.Unmount()

	// Verify file mtimes match the commit timestamp
	filename := "abc"
	if subdir != "" {
		filename = "subfile"
	}
	fi, err := os.Lstat(filepath.Join(dir, filename))
	require.NoError(t, err)
	require.Equal(t, expectedTime.Unix(), fi.ModTime().Unix(), "file mtime should match commit time")
	if subdir == "" {
		fi, err = os.Lstat(filepath.Join(dir, "def"))
		require.NoError(t, err)
		require.Equal(t, expectedTime.Unix(), fi.ModTime().Unix(), "file mtime should match commit time")
	}

	// Verify directory mtime
	fi, err = os.Lstat(dir)
	require.NoError(t, err)
	require.Equal(t, expectedTime.Unix(), fi.ModTime().Unix(), "dir mtime should match commit time")

	if keepGitDir {
		// .git directory should also have normalized mtime
		fi, err = os.Lstat(filepath.Join(dir, ".git"))
		require.NoError(t, err)
		require.Equal(t, expectedTime.Unix(), fi.ModTime().Unix(), ".git dir mtime should match commit time")
	}
}

func TestSubmoduleFileProtocol(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}

	// A permissive host config must not allow a remote repository to fetch
	// submodules from the daemon's filesystem.
	home := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[protocol \"file\"]\n\tallow = always\n"), 0600))
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, ".gitconfig"))

	repo := setupGitRepo(t, "sha1")
	runShell(t, repo.mainPath,
		"git checkout feature",
		"git config -f .gitmodules submodule.sub.url "+strconv.Quote("file://"+filepath.ToSlash(repo.subPath)),
		"git add .gitmodules",
		"git commit -m local-submodule",
	)

	// Confirm that the submodule is accessible when Git inherits host config.
	checkout := t.TempDir()
	runShell(t, checkout,
		"git clone --branch feature "+strconv.Quote(repo.mainURL)+" .",
		"git submodule update --init --recursive --depth=1",
	)
	dt, err := os.ReadFile(filepath.Join(checkout, "sub", "subfile"))
	require.NoError(t, err)
	require.Equal(t, "subcontents\n", string(dt))

	for _, keepGitDir := range []bool{false, true} {
		t.Run(fmt.Sprintf("keepGitDir=%t", keepGitDir), func(t *testing.T) {
			ctx := logProgressStreams(t.Context(), t)
			gs := setupGitSource(t, t.TempDir())
			id := &GitIdentifier{Remote: repo.mainURL, Ref: "feature", KeepGitDir: keepGitDir}
			g, err := gs.Resolve(ctx, id, nil, nil)
			require.NoError(t, err)

			_, _, _, _, err = g.CacheKey(ctx, nil, 0)
			require.NoError(t, err)
			ref, err := g.Snapshot(ctx, nil)
			if ref != nil {
				defer ref.Release(t.Context())
			}
			require.ErrorContains(t, err, "failed to update submodules")
			require.ErrorContains(t, err, "transport 'file' not allowed")
		})
	}
}

type progressLogBuffer struct {
	mu sync.Mutex
	sb strings.Builder
}

func (b *progressLogBuffer) Write(dt []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sb.Write(dt)
}

func (b *progressLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sb.String()
}

func captureProgressLogs(ctx context.Context, t *testing.T) (context.Context, *progressLogBuffer) {
	pr, ctx, cancel := progress.NewContext(ctx)
	buf := &progressLogBuffer{}
	done := make(chan struct{})
	t.Cleanup(func() {
		cancel(errors.WithStack(context.Canceled))
		<-done
	})
	go func() {
		defer close(done)
		for {
			prog, err := pr.Read(ctx)
			if err != nil {
				return
			}
			for _, log := range prog {
				if lsys, ok := log.Sys.(client.VertexLog); ok {
					buf.Write(lsys.Data)
				}
			}
		}
	}()
	return ctx, buf
}

func TestFetchErrorUnlocksOnceSHA1(t *testing.T) {
	testFetchErrorUnlocksOnce(t, "sha1")
}

func TestFetchErrorUnlocksOnceSHA256(t *testing.T) {
	testFetchErrorUnlocksOnce(t, "sha256")
}

// testFetchErrorUnlocksOnce checks that a fetch failing after the fetch
// releases the remote lock exactly once, also when another caller is waiting
// for it.
func testFetchErrorUnlocksOnce(t *testing.T, format string) {
	if runtime.GOOS == "windows" {
		t.Skip("Depends on unimplemented containerd bind-mount support on Windows")
	}
	t.Parallel()
	const timeout = time.Minute

	ctx := namespaces.WithNamespace(t.Context(), "buildkit-test")
	ctx = logProgressStreams(ctx, t)
	gs := setupGitSource(t, t.TempDir())
	repo := setupGitRepo(t, format)

	// the proxy holds the first request once block is set, until released
	u, err := url.Parse(repo.mainURL)
	require.NoError(t, err)
	repoPath := u.Path
	u.Path = ""
	proxy := httputil.NewSingleHostReverseProxy(u)
	var block atomic.Bool
	var blockOnce sync.Once
	fetching := make(chan struct{})
	release := make(chan struct{})
	releaseFetch := sync.OnceFunc(func() { close(release) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if block.Load() {
			blockOnce.Do(func() {
				close(fetching)
				<-release
			})
		}
		proxy.ServeHTTP(w, r)
	}))
	defer srv.Close()
	var wg sync.WaitGroup
	defer wg.Wait()
	defer releaseFetch()
	remote := srv.URL + repoPath

	// the remote advertises a false peel for the tag, so the peel check
	// after the fetch fails
	forged := revParse(t, repo, "a/v1.2.3")
	forgeTagPeel(t, repo, "lightweight-tag", forged)

	g, err := gs.Resolve(ctx, &GitIdentifier{Remote: remote, Ref: "lightweight-tag"}, nil, nil)
	require.NoError(t, err)
	_, _, _, _, err = g.CacheKey(ctx, nil, 0)
	require.NoError(t, err)
	block.Store(true)

	snapshotErr := make(chan error, 1)
	wg.Go(func() {
		_, err := g.Snapshot(ctx, nil)
		snapshotErr <- err
	})
	select {
	case <-fetching: // Snapshot holds the remote lock
	case err := <-snapshotErr:
		t.Fatalf("snapshot returned before fetching: %v", err)
	case <-time.After(timeout):
		t.Fatal("timed out waiting for the fetch")
	}

	locked := make(chan struct{})
	go func() {
		gs.locker.Lock(remote)
		close(locked)
	}()
	unlocked := false
	defer func() {
		// join the goroutine, releasing the lock if the test failed early
		select {
		case <-locked:
			if !unlocked {
				gs.locker.Unlock(remote)
			}
		case <-time.After(timeout):
		}
	}()
	// best effort: let the goroutine wait for the lock before the fetch
	// fails. If it is not waiting yet, the test passes without covering it.
	time.Sleep(100 * time.Millisecond)
	releaseFetch()

	select {
	case err := <-snapshotErr:
		require.ErrorContains(t, err, "but the remote advertised "+forged)
	case <-time.After(timeout):
		t.Fatal("timed out waiting for snapshot")
	}
	select {
	case <-locked:
	case <-time.After(timeout):
		t.Fatal("timed out waiting for the lock")
	}
	// still held by the goroutine, so the lock must exist
	unlocked = true
	require.NoError(t, gs.locker.Unlock(remote))
}
