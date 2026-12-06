package llb

import (
	"testing"

	"github.com/moby/buildkit/solver/pb"
	"github.com/moby/buildkit/util/system"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

func TestTmpfsMountError(t *testing.T) {
	t.Parallel()

	st := Image("foo").Run(Shlex("args")).AddMount("/tmp", Scratch(), Tmpfs())
	_, err := st.Marshal(t.Context())

	require.Error(t, err)
	require.Contains(t, err.Error(), "can't be used as a parent")

	st = Image("foo").Run(Shlex("args"), AddMount("/tmp", Scratch(), Tmpfs())).Root()
	_, err = st.Marshal(t.Context())
	require.NoError(t, err)

	st = Image("foo").Run(Shlex("args"), AddMount("/tmp", Image("bar"), Tmpfs())).Root()
	_, err = st.Marshal(t.Context())
	require.Error(t, err)
	require.Contains(t, err.Error(), "must use scratch")
}

func TestInvalidSecurityModeMarshalError(t *testing.T) {
	t.Parallel()

	st := Image("busybox:latest").
		Run(Shlex("true"), Security(pb.SecurityMode(2))).Root()

	_, err := st.Marshal(t.Context())
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid security mode")
}

func TestValidGetMountIndex(t *testing.T) {
	// tests for https://github.com/moby/buildkit/issues/1520

	// tmpfs mount /c will sort later than target mount /b, /b will have output index==1
	st := Image("foo").Run(Shlex("args"), AddMount("/b", Scratch()), AddMount("/c", Scratch(), Tmpfs())).GetMount("/b")

	mountOutput, ok := st.Output().(*output)
	require.True(t, ok, "mount output is expected type")

	mountIndex, err := mountOutput.getIndex()
	require.NoError(t, err, "failed to getIndex")
	require.Equal(t, pb.OutputIndex(1), mountIndex, "unexpected mount index")

	// now swapping so the tmpfs mount /a will sort earlier than the target mount /b, /b should still have output index==1
	st = Image("foo").Run(Shlex("args"), AddMount("/b", Scratch()), AddMount("/a", Scratch(), Tmpfs())).GetMount("/b")

	mountOutput, ok = st.Output().(*output)
	require.True(t, ok, "mount output is expected type")

	mountIndex, err = mountOutput.getIndex()
	require.NoError(t, err, "failed to getIndex")
	require.Equal(t, pb.OutputIndex(1), mountIndex, "unexpected mount index")
}

func TestLinuxResourcesMarshal(t *testing.T) {
	t.Parallel()

	st := Image("busybox:latest").
		Run(
			Shlex("true"),
			MemoryLimit(64*1024*1024),
			CPUShares(512),
			CPUQuota(50000),
			CPUPeriod(100000),
			CpusetCpus("0-3"),
			CpusetMems("0"),
		).Root()

	def, err := st.Marshal(t.Context())
	require.NoError(t, err)

	// Resources should be in OpMetadata (not in the Op bytes / cache key)
	var found bool
	for _, md := range def.Metadata {
		if md.LinuxResources == nil {
			continue
		}
		found = true
		res := md.LinuxResources
		require.Equal(t, int64(64*1024*1024), res.Memory)
		require.Equal(t, uint64(512), res.CpuShares)
		require.Equal(t, int64(50000), res.CpuQuota)
		require.Equal(t, uint64(100000), res.CpuPeriod)
		require.Equal(t, "0-3", res.CpusetCpus)
		require.Equal(t, "0", res.CpusetMems)
	}
	require.True(t, found, "LinuxResources not found in OpMetadata")
}

func TestLinuxResourcesNotInCacheKey(t *testing.T) {
	t.Parallel()

	// Two ops with same command but different resource limits must produce the same digest
	st1 := Image("busybox:latest").
		Run(Shlex("echo hello"), MemoryLimit(64*1024*1024)).Root()

	st2 := Image("busybox:latest").
		Run(Shlex("echo hello"), MemoryLimit(128*1024*1024)).Root()

	st3 := Image("busybox:latest").
		Run(Shlex("echo hello")).Root()

	def1, err := st1.Marshal(t.Context())
	require.NoError(t, err)

	def2, err := st2.Marshal(t.Context())
	require.NoError(t, err)

	def3, err := st3.Marshal(t.Context())
	require.NoError(t, err)

	// All three should produce the same definition bytes (same cache key)
	require.Equal(t, def1.Def, def2.Def, "different resource limits should produce same digest")
	require.Equal(t, def1.Def, def3.Def, "resource limits vs no limits should produce same digest")
}

func TestLinuxResourcesMerge(t *testing.T) {
	t.Parallel()

	// Test that individual resource limit functions merge correctly
	st := Image("busybox:latest").
		Run(
			Shlex("true"),
			MemoryLimit(64*1024*1024),
			CPUShares(512),
		).Root()

	def, err := st.Marshal(t.Context())
	require.NoError(t, err)

	for _, md := range def.Metadata {
		if md.LinuxResources == nil {
			continue
		}
		res := md.LinuxResources
		require.Equal(t, int64(64*1024*1024), res.Memory)
		require.Equal(t, uint64(512), res.CpuShares)
		// Unset fields should be zero
		require.Equal(t, int64(0), res.CpuQuota)
		require.Equal(t, uint64(0), res.CpuPeriod)
		return
	}
	t.Fatal("LinuxResources not found in OpMetadata")
}

func TestExecOpMarshalConsistency(t *testing.T) {
	var prevDef [][]byte
	st := Image("busybox:latest").
		Run(
			Args([]string{"ls /a; ls /b"}),
			AddMount("/b", Scratch().File(Mkfile("file1", 0644, []byte("file1 contents")))),
		).AddMount("/a", Scratch().File(Mkfile("file2", 0644, []byte("file2 contents"))))

	for range 100 {
		def, err := st.Marshal(t.Context())
		require.NoError(t, err)

		if prevDef != nil {
			require.Equal(t, def.Def, prevDef)
		}

		prevDef = def.Def
	}
}

func TestCacheMountLocationMarshal(t *testing.T) {
	t.Parallel()

	st := Image("foo").Run(Shlex("args"),
		AddMount("/cache", Scratch(),
			AsPersistentCacheDir("my-cache", CacheMountShared),
			CacheLocation("/var/lib/buildkit/cache"),
		),
	).Root()

	def, err := st.Marshal(t.Context())
	require.NoError(t, err)

	var found bool
	for _, m := range findExecOp(t, def).exec.Mounts {
		if m.CacheOpt == nil {
			continue
		}
		require.Equal(t, pb.MountType_CACHE, m.MountType)
		require.Equal(t, "my-cache", m.CacheOpt.ID)
		require.Equal(t, "/var/lib/buildkit/cache", m.CacheOpt.Location)
		found = true
	}
	require.True(t, found, "cache mount not found")
}

func TestCacheMountWithoutLocationMarshal(t *testing.T) {
	t.Parallel()

	st := Image("foo").Run(Shlex("args"),
		AddMount("/cache", Scratch(), AsPersistentCacheDir("my-cache", CacheMountShared)),
	).Root()

	def, err := st.Marshal(t.Context())
	require.NoError(t, err)

	var found bool
	for _, m := range findExecOp(t, def).exec.Mounts {
		if m.CacheOpt == nil {
			continue
		}
		require.Empty(t, m.CacheOpt.Location)
		found = true
	}
	require.True(t, found, "cache mount not found")
}

func TestCacheMountLocationChangesDigest(t *testing.T) {
	t.Parallel()

	mkState := func(location string) State {
		opts := []MountOption{AsPersistentCacheDir("my-cache", CacheMountShared)}
		if location != "" {
			opts = append(opts, CacheLocation(location))
		}
		return Image("foo").Run(Shlex("args"), AddMount("/cache", Scratch(), opts...)).Root()
	}

	defA, err := mkState("/var/lib/buildkit/cache-a").Marshal(t.Context())
	require.NoError(t, err)
	defB, err := mkState("/var/lib/buildkit/cache-b").Marshal(t.Context())
	require.NoError(t, err)
	defNone, err := mkState("").Marshal(t.Context())
	require.NoError(t, err)

	require.NotEqual(t, defA.Def, defB.Def, "different locations should produce different definitions")
	require.NotEqual(t, defA.Def, defNone.Def, "location vs no location should produce different definitions")
}

var windowsPlatform = Platform(ocispecs.Platform{OS: "windows", Architecture: "amd64"})

// TestSSHWindowsDuplicateTargetError verifies that on Windows two SSH mounts
// that resolve to the same named-pipe destination (e.g. both defaulting to the
// OpenSSH agent pipe) are rejected at marshal time rather than silently
// colliding.
func TestSSHWindowsDuplicateTargetError(t *testing.T) {
	t.Parallel()

	st := Image("foo").Run(Shlex("args"), AddSSHSocket(), AddSSHSocket()).Root()
	_, err := st.Marshal(t.Context(), windowsPlatform)
	require.Error(t, err)
	require.Contains(t, err.Error(), "same Windows pipe")
}

// TestSSHWindowsExplicitDuplicateTargetError verifies the guard also catches
// two mounts explicitly configured with the same target.
func TestSSHWindowsExplicitDuplicateTargetError(t *testing.T) {
	t.Parallel()

	st := Image("foo").Run(Shlex("args"),
		AddSSHSocket(SSHSocketTarget(`\\.\pipe\openssh-ssh-agent`)),
		AddSSHSocket(SSHSocketTarget(`\\.\pipe\openssh-ssh-agent`)),
	).Root()
	_, err := st.Marshal(t.Context(), windowsPlatform)
	require.Error(t, err)
	require.Contains(t, err.Error(), "same Windows pipe")
}

func TestSSHWindowsCaseInsensitiveDuplicateTargetError(t *testing.T) {
	t.Parallel()

	st := Image("foo").Run(Shlex("args"),
		AddSSHSocket(),
		AddSSHSocket(SSHSocketTarget(`\\.\PIPE\OPENSSH-SSH-AGENT`)),
	).Root()
	_, err := st.Marshal(t.Context(), windowsPlatform)
	require.Error(t, err)
	require.Contains(t, err.Error(), "same Windows pipe")
}

// TestSSHWindowsDistinctTargetsOK verifies distinct targets marshal cleanly on
// Windows.
func TestSSHWindowsDistinctTargetsOK(t *testing.T) {
	t.Parallel()

	st := Image("foo").Run(Shlex("args"),
		AddSSHSocket(),
		AddSSHSocket(SSHSocketTarget(`\\.\pipe\custom-agent`)),
	).Root()
	_, err := st.Marshal(t.Context(), windowsPlatform)
	require.NoError(t, err)
}

func TestSSHWindowsImagePlatformDefaults(t *testing.T) {
	t.Parallel()

	st := Image("foo", windowsPlatform).Run(Shlex("args"), AddSSHSocket()).Root()
	def, err := st.Marshal(t.Context(), LinuxAmd64)
	require.NoError(t, err)

	exec := findExecOp(t, def)
	require.NotNil(t, exec.platform)
	require.Equal(t, "windows", exec.platform.OS)
	require.Equal(t, windowsSSHAgentPipe, exec.exec.Mounts[1].Dest)
	require.Contains(t, exec.exec.Meta.Env, "SSH_AUTH_SOCK="+windowsSSHAgentPipe)
}

func TestSSHMarshalDoesNotReuseDefaultTarget(t *testing.T) {
	t.Parallel()

	st := Image("foo").Run(Shlex("args"), AddSSHSocket()).Root()
	linuxDef, err := st.Marshal(t.Context(), LinuxAmd64)
	require.NoError(t, err)
	require.Equal(t, "/run/buildkit/ssh_agent.0", findExecOp(t, linuxDef).exec.Mounts[1].Dest)

	windowsDef, err := st.Marshal(t.Context(), windowsPlatform)
	require.NoError(t, err)
	exec := findExecOp(t, windowsDef)
	require.Equal(t, windowsSSHAgentPipe, exec.exec.Mounts[1].Dest)
	require.Contains(t, exec.exec.Meta.Env, "SSH_AUTH_SOCK="+windowsSSHAgentPipe)
}

func TestSSHWindowsCustomTargetEnv(t *testing.T) {
	t.Parallel()

	const target = `\\.\pipe\custom-agent`
	st := Image("foo").Run(Shlex("args"), AddSSHSocket(SSHSocketTarget(target))).Root()
	def, err := st.Marshal(t.Context(), windowsPlatform)
	require.NoError(t, err)
	require.Contains(t, findExecOp(t, def).exec.Meta.Env, "SSH_AUTH_SOCK="+target)

	st = Image("foo").
		AddEnv("SSH_AUTH_SOCK", `\\.\pipe\provided-agent`).
		Run(Shlex("args"), AddSSHSocket(SSHSocketTarget(target))).
		Root()
	def, err = st.Marshal(t.Context(), windowsPlatform)
	require.NoError(t, err)
	require.Contains(t, findExecOp(t, def).exec.Meta.Env, `SSH_AUTH_SOCK=\\.\pipe\provided-agent`)

	st = Image("foo").
		AddEnv("ssh_auth_sock", `\\.\pipe\lowercase-agent`).
		Run(Shlex("args"), AddSSHSocket(SSHSocketTarget(target))).
		Root()
	def, err = st.Marshal(t.Context(), windowsPlatform)
	require.NoError(t, err)
	env := findExecOp(t, def).exec.Meta.Env
	require.Contains(t, env, `ssh_auth_sock=\\.\pipe\lowercase-agent`)
	require.NotContains(t, env, "SSH_AUTH_SOCK="+target)
}

// TestSSHMultipleDefaultsNonWindowsOK verifies the duplicate guard is
// Windows-only: on other platforms multiple default SSH mounts get distinct
// per-index socket targets and marshal without error.
func TestSSHMultipleDefaultsNonWindowsOK(t *testing.T) {
	t.Parallel()

	st := Image("foo").Run(Shlex("args"), AddSSHSocket(), AddSSHSocket()).Root()
	def, err := st.Marshal(t.Context(), LinuxAmd64)
	require.NoError(t, err)
	exec := findExecOp(t, def).exec
	require.Len(t, exec.Mounts, 3)
	require.Equal(t, "/run/buildkit/ssh_agent.0", exec.Mounts[1].Dest)
	require.Equal(t, "/run/buildkit/ssh_agent.1", exec.Mounts[2].Dest)
	require.Contains(t, exec.Meta.Env, "SSH_AUTH_SOCK=/run/buildkit/ssh_agent.0")
}

func TestExecPathFallbackMarshalPlatform(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name            string
		imagePlatform   ConstraintsOpt
		marshalPlatform ConstraintsOpt
		wantPath        bool
	}{
		{"linux marshal", windowsPlatform, LinuxAmd64, true},
		{"windows marshal", LinuxAmd64, windowsPlatform, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			caps := pb.Caps.All()
			for _, cap := range caps {
				if cap.ID == string(pb.CapExecMetaSetsDefaultPath) {
					cap.Enabled = false
				}
			}
			st := Image("foo", tc.imagePlatform).Run(Shlex("args")).Root()
			def, err := st.Marshal(t.Context(), tc.marshalPlatform, WithCaps(pb.Caps.CapSet(caps)))
			require.NoError(t, err)
			env := findExecOp(t, def).exec.Meta.Env
			if tc.wantPath {
				require.Contains(t, env, "PATH="+system.DefaultPathEnvUnix)
			} else {
				for _, entry := range env {
					require.NotContains(t, entry, "PATH=")
				}
			}
		})
	}
}

type execOpWithPlatform struct {
	exec     *pb.ExecOp
	platform *pb.Platform
}

func findExecOp(t *testing.T, def *Definition) execOpWithPlatform {
	t.Helper()
	_, ops := parseDef(t, def.Def)
	for _, op := range ops {
		if exec := op.GetExec(); exec != nil {
			return execOpWithPlatform{exec: exec, platform: op.Platform}
		}
	}
	t.Fatal("exec op not found")
	return execOpWithPlatform{}
}
