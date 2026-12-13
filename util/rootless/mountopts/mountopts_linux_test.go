package mountopts

import (
	"testing"

	"github.com/containerd/containerd/v2/core/mount"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/require"
)

func TestFixUpPreservesInput(t *testing.T) {
	t.Parallel()

	const source = "/proc"
	flags, err := UnprivilegedMountFlags(source)
	require.NoError(t, err)
	options := make([]string, 2+len(flags))
	copy(options, []string{"rbind", "rbind"})
	mounts := []mount.Mount{{Type: "bind", Source: source, Options: options[:2]}}

	fixed, err := FixUp(mounts)
	require.NoError(t, err)
	require.ElementsMatch(t, append([]string{"rbind"}, flags...), fixed[0].Options)
	require.Equal(t, []string{"rbind", "rbind"}, mounts[0].Options)
	require.Equal(t, make([]string, len(flags)), options[2:])
}

func TestFixUpOCIPreservesSourceOptions(t *testing.T) {
	t.Parallel()

	const source = "/proc"
	flags, err := UnprivilegedMountFlags(source)
	require.NoError(t, err)
	if len(flags) == 0 {
		t.Skip("need a mount with locked flags to exercise append")
	}
	options := make([]string, 1+len(flags))
	options[0] = "rbind"
	fixed, err := FixUpOCI([]specs.Mount{{Type: "bind", Source: source, Options: options[:1]}})
	require.NoError(t, err)
	require.ElementsMatch(t, append([]string{"rbind"}, flags...), fixed[0].Options)
	require.Empty(t, options[1])
}
