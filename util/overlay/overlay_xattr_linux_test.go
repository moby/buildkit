//go:build linux

package overlay

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// TestTrustedXattrNotSupported simulates an upperdir whose filesystem has no
// trusted.* namespace, as under gVisor: reading those xattrs fails with
// ENOTSUP, and overlay records opaque directories with user.overlay.opaque.
func TestTrustedXattrNotSupported(t *testing.T) {
	upper := t.TempDir()
	base := t.TempDir()
	for _, d := range []string{"opaque", "plain"} {
		require.NoError(t, os.Mkdir(filepath.Join(upper, d), 0o755))
		require.NoError(t, os.Mkdir(filepath.Join(base, d), 0o755))
	}

	orig := lgetxattr
	t.Cleanup(func() { lgetxattr = orig })
	lgetxattr = func(path, attr string) ([]byte, error) {
		switch {
		case strings.HasPrefix(attr, "trusted."):
			return nil, unix.ENOTSUP
		case attr == "user.overlay.opaque" && filepath.Base(path) == "opaque":
			return []byte("y"), nil
		default:
			return nil, unix.ENODATA
		}
	}

	for _, tc := range []struct {
		dir    string
		opaque bool
	}{
		{"opaque", true},
		{"plain", false},
	} {
		fi, err := os.Lstat(filepath.Join(upper, tc.dir))
		require.NoError(t, err)

		isOpaque, err := checkOpaque(upper, tc.dir, base, fi)
		require.NoError(t, err)
		require.Equal(t, tc.opaque, isOpaque, tc.dir)

		redirect, err := checkRedirect(upper, tc.dir, fi)
		require.NoError(t, err)
		require.False(t, redirect, tc.dir)
	}

	// Any other error is still reported.
	lgetxattr = func(string, string) ([]byte, error) { return nil, unix.EIO }
	fi, err := os.Lstat(filepath.Join(upper, "plain"))
	require.NoError(t, err)
	_, err = checkOpaque(upper, "plain", base, fi)
	require.ErrorIs(t, err, unix.EIO)
	_, err = checkRedirect(upper, "plain", fi)
	require.ErrorIs(t, err, unix.EIO)
}
