package client

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"

	"github.com/moby/buildkit/client/llb"
	gateway "github.com/moby/buildkit/frontend/gateway/client"
	"github.com/moby/buildkit/solver/pb"
	"github.com/moby/buildkit/util/iohelper"
	"github.com/moby/buildkit/util/testutil/integration"
	"github.com/moby/buildkit/util/testutil/workers"
	"github.com/stretchr/testify/require"
)

const hostCacheTestID = "hostcache-test"

func requireHostCacheMounts(t *testing.T, sb integration.Sandbox) {
	integration.SkipOnPlatform(t, "windows")
	workers.CheckFeatureCompat(t, sb, workers.FeatureHostCacheMounts)
}

func testHostCacheMountSurvivesPrune(t *testing.T, sb integration.Sandbox) {
	requireHostCacheMounts(t, sb)
	c, err := New(sb.Context(), sb.Address())
	require.NoError(t, err)
	defer c.Close()
	require.NoError(t, c.CreateCacheMount(sb.Context(), hostCacheTestID))

	busybox := llb.Image("busybox:latest")

	run := busybox.Run(llb.Shlex(`sh -e -c "echo host > /host/file; echo snap > /snap/file"`))
	run.AddMount("/host", llb.Scratch(), llb.AsPersistentCacheDir(hostCacheTestID, llb.CacheMountLocked))
	run.AddMount("/snap", llb.Scratch(), llb.AsPersistentCacheDir("snapshot-test", llb.CacheMountLocked))
	def, err := run.Marshal(sb.Context())
	require.NoError(t, err)
	_, err = c.Solve(sb.Context(), def, SolveOpt{}, nil)
	require.NoError(t, err)

	du, err := c.DiskUsage(sb.Context())
	require.NoError(t, err)
	for _, r := range du {
		require.NotContains(t, r.Description, hostCacheTestID, "host cache mounts are not BuildKit cache records")
	}

	require.NoError(t, c.Prune(sb.Context(), nil, PruneAll))

	run = busybox.Run(llb.Shlex(`sh -e -c "[ \"$(cat /host/file)\" = host ]; [ ! -e /snap/file ]"`))
	run.AddMount("/host", llb.Scratch(), llb.AsPersistentCacheDir(hostCacheTestID, llb.CacheMountLocked))
	run.AddMount("/snap", llb.Scratch(), llb.AsPersistentCacheDir("snapshot-test", llb.CacheMountLocked))
	def, err = run.Marshal(sb.Context())
	require.NoError(t, err)
	_, err = c.Solve(sb.Context(), def, SolveOpt{}, nil)
	require.NoError(t, err)
}

// solveWithHostCache runs cmd in busybox with every mount backed by hostCacheTestID.
func solveWithHostCache(t *testing.T, sb integration.Sandbox, c *Client, cmd string, runOpts []llb.RunOption, mounts ...hostCacheTestMount) error {
	t.Helper()
	run := llb.Image("busybox:latest").Run(append([]llb.RunOption{llb.Shlex(cmd)}, runOpts...)...)
	for _, m := range mounts {
		base := m.base
		if base == nil {
			s := llb.Scratch()
			base = &s
		}
		opts := append([]llb.MountOption{llb.AsPersistentCacheDir(hostCacheTestID, m.sharing)}, m.opts...)
		run.AddMount(m.dest, *base, opts...)
	}
	def, err := run.Marshal(sb.Context())
	require.NoError(t, err)
	_, err = c.Solve(sb.Context(), def, SolveOpt{}, nil)
	return err
}

type hostCacheTestMount struct {
	dest    string
	base    *llb.State
	sharing llb.CacheMountSharingMode
	opts    []llb.MountOption
}

func hostMount(dest string, sharing llb.CacheMountSharingMode) hostCacheTestMount {
	return hostCacheTestMount{dest: dest, sharing: sharing}
}

// uidMount mounts the cache the way the Dockerfile frontend applies uid, gid
// and mode: on top of a directory created with them.
func uidMount(dest string, uid, gid int, mode os.FileMode) hostCacheTestMount {
	base := llb.Scratch().File(llb.Mkdir("/cache", mode, llb.WithUIDGID(uid, gid)))
	return hostCacheTestMount{dest: dest, base: &base, sharing: llb.CacheMountShared, opts: []llb.MountOption{llb.SourcePath("/cache")}}
}

// pruneAll removes every BuildKit cache record, which clears snapshot cache
// mounts: whatever a later build still finds in the cache came from the host.
func pruneAll(t *testing.T, sb integration.Sandbox, c *Client) {
	t.Helper()
	require.NoError(t, c.Prune(sb.Context(), nil, PruneAll))
}

func testHostCacheMountNoCache(t *testing.T, sb integration.Sandbox) {
	requireHostCacheMounts(t, sb)
	c, err := New(sb.Context(), sb.Address())
	require.NoError(t, err)
	defer c.Close()
	require.NoError(t, c.CreateCacheMount(sb.Context(), hostCacheTestID))

	m := hostMount("/m", llb.CacheMountShared)
	require.NoError(t, solveWithHostCache(t, sb, c, `sh -e -c "touch /m/foo"`, nil, m))
	require.NoError(t, solveWithHostCache(t, sb, c, `sh -e -c "[ ! -e /m/foo ]; touch /m/foo2"`, []llb.RunOption{llb.IgnoreCache}, m))
	pruneAll(t, sb, c)
	require.NoError(t, solveWithHostCache(t, sb, c, `sh -e -c "[ -f /m/foo2 ]; [ ! -e /m/foo ]"`, nil, m))
}

func testHostCacheMountBases(t *testing.T, sb integration.Sandbox) {
	requireHostCacheMounts(t, sb)
	c, err := New(sb.Context(), sb.Address())
	require.NoError(t, err)
	defer c.Close()
	require.NoError(t, c.CreateCacheMount(sb.Context(), hostCacheTestID))

	plain := hostMount("/m", llb.CacheMountShared)
	uid1000 := uidMount("/m", 1000, 1000, 0o750)
	uid2000 := uidMount("/m", 2000, 2000, 0o700)

	// Mounts of one ID with different bases are separate caches, as with
	// snapshot cache mounts, in whichever order they are first used.
	require.NoError(t, solveWithHostCache(t, sb, c, `sh -e -c "echo plain > /m/plain"`, nil, plain))
	require.NoError(t, solveWithHostCache(t, sb, c,
		`sh -e -c "[ \"$(stat -c %u:%g:%a /m)\" = 1000:1000:750 ]; [ ! -e /m/plain ]; touch /m/uid1000"`,
		[]llb.RunOption{llb.User("1000:1000")}, uid1000))
	require.NoError(t, solveWithHostCache(t, sb, c,
		`sh -e -c "[ -f /m/plain ]; [ ! -e /m/cache ]; [ ! -e /m/uid1000 ]"`, nil, plain))
	require.NoError(t, solveWithHostCache(t, sb, c,
		`sh -e -c "[ \"$(stat -c %u:%g:%a /m)\" = 2000:2000:700 ]; [ ! -e /m/uid1000 ]; touch /m/uid2000"`,
		[]llb.RunOption{llb.User("2000:2000")}, uid2000))

	pruneAll(t, sb, c)
	require.NoError(t, solveWithHostCache(t, sb, c, `sh -e -c "[ -f /m/uid1000 ]; [ ! -e /m/uid2000 ]"`,
		[]llb.RunOption{llb.User("1000:1000")}, uid1000))
	require.NoError(t, solveWithHostCache(t, sb, c, `sh -e -c "[ -f /m/plain ] && echo still-plain"`, nil, plain))
}

func testHostCacheMountKeyedByBaseDirectory(t *testing.T, sb integration.Sandbox) {
	requireHostCacheMounts(t, sb)
	c, err := New(sb.Context(), sb.Address())
	require.NoError(t, err)
	defer c.Close()
	require.NoError(t, c.CreateCacheMount(sb.Context(), hostCacheTestID))

	// Different inputs, as when the step producing the base changes between
	// builds, share the cache when the selected directories look the same.
	baseA := llb.Scratch().File(llb.Mkdir("/cache", 0o755)).File(llb.Mkfile("/a", 0o644, nil))
	baseB := llb.Scratch().File(llb.Mkdir("/cache", 0o755)).File(llb.Mkfile("/b", 0o644, nil))
	baseC := llb.Scratch().File(llb.Mkdir("/cache", 0o700))
	mountA := hostCacheTestMount{dest: "/m", base: &baseA, sharing: llb.CacheMountShared, opts: []llb.MountOption{llb.SourcePath("/cache")}}
	mountB := hostCacheTestMount{dest: "/m", base: &baseB, sharing: llb.CacheMountShared, opts: []llb.MountOption{llb.SourcePath("/cache")}}
	mountC := hostCacheTestMount{dest: "/m", base: &baseC, sharing: llb.CacheMountShared, opts: []llb.MountOption{llb.SourcePath("/cache")}}

	require.NoError(t, solveWithHostCache(t, sb, c, `sh -e -c "touch /m/from-a"`, nil, mountA))
	pruneAll(t, sb, c)
	require.NoError(t, solveWithHostCache(t, sb, c, `sh -e -c "[ -f /m/from-a ]; touch /m/from-b"`, nil, mountB))
	require.NoError(t, solveWithHostCache(t, sb, c, `sh -e -c "[ \"$(stat -c %a /m)\" = 700 ]; [ ! -e /m/from-a ]"`, nil, mountC))
}

func testHostCacheMountRejectsSeededBase(t *testing.T, sb integration.Sandbox) {
	requireHostCacheMounts(t, sb)
	c, err := New(sb.Context(), sb.Address())
	require.NoError(t, err)
	defer c.Close()
	require.NoError(t, c.CreateCacheMount(sb.Context(), hostCacheTestID))

	image := llb.Image("busybox:latest")
	seeded := hostCacheTestMount{dest: "/m", base: &image, sharing: llb.CacheMountShared, opts: []llb.MountOption{llb.SourcePath("/etc")}}
	err = solveWithHostCache(t, sb, c, `sh -e -c "ls /m"`, nil, seeded)
	require.ErrorContains(t, err, "can't start from the non-empty directory /etc")
}

func testHostCacheMountTwiceInOneExec(t *testing.T, sb integration.Sandbox) {
	requireHostCacheMounts(t, sb)
	c, err := New(sb.Context(), sb.Address())
	require.NoError(t, err)
	defer c.Close()
	require.NoError(t, c.CreateCacheMount(sb.Context(), hostCacheTestID))

	require.NoError(t, solveWithHostCache(t, sb, c, `sh -e -c "echo x > /a/f; [ \"$(cat /b/f)\" = x ]"`, nil,
		hostMount("/a", llb.CacheMountLocked), hostMount("/b", llb.CacheMountLocked)))
	pruneAll(t, sb, c)
	require.NoError(t, solveWithHostCache(t, sb, c, `sh -e -c "[ -f /m/f ]"`, nil, hostMount("/m", llb.CacheMountLocked)))
}

func testHostCacheMountGatewayContainer(t *testing.T, sb integration.Sandbox) {
	requireHostCacheMounts(t, sb)
	c, err := New(sb.Context(), sb.Address())
	require.NoError(t, err)
	defer c.Close()
	require.NoError(t, c.CreateCacheMount(sb.Context(), hostCacheTestID))

	busybox := llb.Image("busybox:latest")
	run := busybox.Run(llb.Shlex(`sh -e -c "echo from-exec > /m/file"`))
	run.AddMount("/m", llb.Scratch(), llb.AsPersistentCacheDir(hostCacheTestID, llb.CacheMountShared))
	def, err := run.Marshal(sb.Context())
	require.NoError(t, err)
	_, err = c.Solve(sb.Context(), def, SolveOpt{}, nil)
	require.NoError(t, err)

	b := func(ctx context.Context, gc gateway.Client) (*gateway.Result, error) {
		def, err := busybox.Marshal(ctx)
		if err != nil {
			return nil, err
		}
		r, err := gc.Solve(ctx, gateway.SolveRequest{Definition: def.ToPB()})
		if err != nil {
			return nil, err
		}
		ctr, err := gc.NewContainer(ctx, gateway.NewContainerRequest{Mounts: []gateway.Mount{
			{Dest: "/", MountType: pb.MountType_BIND, Ref: r.Ref},
			{Dest: "/m", MountType: pb.MountType_CACHE, CacheOpt: &pb.CacheOpt{ID: hostCacheTestID, Sharing: pb.CacheSharingOpt_SHARED}},
		}})
		if err != nil {
			return nil, err
		}
		defer ctr.Release(ctx)

		var stdout bytes.Buffer
		pid, err := ctr.Start(ctx, gateway.StartRequest{
			Args:   []string{"sh", "-e", "-c", "cat /m/file; echo from-container > /m/file2"},
			Stdout: &iohelper.NopWriteCloser{Writer: &stdout},
		})
		if err != nil {
			return nil, err
		}
		if err := pid.Wait(); err != nil {
			return nil, err
		}
		require.Equal(t, "from-exec", strings.TrimSpace(stdout.String()))

		dt, err := ctr.ReadFile(ctx, gateway.ReadContainerRequest{
			ReadRequest: gateway.ReadRequest{Filename: "/file2"},
			MountIndex:  1,
		})
		if err != nil {
			return nil, err
		}
		require.Equal(t, "from-container", strings.TrimSpace(string(dt)))
		return gateway.NewResult(), nil
	}
	_, err = c.Build(sb.Context(), SolveOpt{}, "buildkit_test", b, nil)
	require.NoError(t, err)

	pruneAll(t, sb, c)
	run = busybox.Run(llb.Shlex(`sh -e -c "[ \"$(cat /m/file2)\" = from-container ]"`))
	run.AddMount("/m", llb.Scratch(), llb.AsPersistentCacheDir(hostCacheTestID, llb.CacheMountShared))
	def, err = run.Marshal(sb.Context())
	require.NoError(t, err)
	_, err = c.Solve(sb.Context(), def, SolveOpt{}, nil)
	require.NoError(t, err)
}

func testHostCacheMountAPI(t *testing.T, sb integration.Sandbox) {
	requireHostCacheMounts(t, sb)
	ctx := sb.Context()
	c, err := New(ctx, sb.Address())
	require.NoError(t, err)
	defer c.Close()

	const id = "api-test"
	solve := func(cmd string) error {
		run := llb.Image("busybox:latest").Run(llb.Shlex(cmd))
		run.AddMount("/m", llb.Scratch(), llb.AsPersistentCacheDir(id, llb.CacheMountShared))
		def, err := run.Marshal(ctx)
		require.NoError(t, err)
		_, err = c.Solve(ctx, def, SolveOpt{}, nil)
		return err
	}

	list, err := c.ListCacheMounts(ctx, false)
	require.NoError(t, err)
	require.Empty(t, list)

	// Not host-backed yet: pruning clears the cache.
	require.NoError(t, solve(`sh -e -c "echo zero > /m/file"`))
	pruneAll(t, sb, c)
	require.NoError(t, solve(`sh -e -c "[ ! -e /m/file ]"`))

	require.NoError(t, c.CreateCacheMount(ctx, id))
	require.ErrorContains(t, c.CreateCacheMount(ctx, "/"+id), "already host-backed")

	// Host-backed: the file survives pruning every BuildKit cache record.
	require.NoError(t, solve(`sh -e -c "echo one > /m/file"`))
	pruneAll(t, sb, c)
	require.NoError(t, solve(`sh -e -c "[ \"$(cat /m/file)\" = one ]"`))

	list, err = c.ListCacheMounts(ctx, true)
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.Equal(t, id, list[0].ID)
	require.Positive(t, list[0].Instances)
	require.Positive(t, list[0].Size)

	require.NoError(t, c.ResetCacheMount(ctx, id))
	require.NoError(t, solve(`sh -e -c "[ ! -e /m/file ]; echo two > /m/file"`))

	require.NoError(t, c.RemoveCacheMount(ctx, id))
	require.ErrorContains(t, c.RemoveCacheMount(ctx, id), "not host-backed")
	list, err = c.ListCacheMounts(ctx, false)
	require.NoError(t, err)
	require.Empty(t, list)
	// Removing deleted the contents, so the ID starts over.
	require.NoError(t, c.CreateCacheMount(ctx, id))
	require.NoError(t, solve(`sh -e -c "[ ! -e /m/file ]"`))
}
