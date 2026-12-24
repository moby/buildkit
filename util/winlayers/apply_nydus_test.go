//go:build nydus && linux

package winlayers

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/diff/apply"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/plugins/content/local"
	nydusify "github.com/containerd/nydus-snapshotter/pkg/converter"
	digest "github.com/opencontainers/go-digest"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

func TestApplyNydusDiffID(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires mounting a layer")
	}
	builder := os.Getenv("NYDUS_BUILDER")
	if builder == "" {
		builder = "nydus-image"
	}
	if _, err := exec.LookPath(builder); err != nil {
		t.Skip("requires nydus-image")
	}

	for _, tc := range []struct {
		name        string
		empty       bool
		unpackError bool
	}{
		{name: "empty", empty: true},
		{name: "file"},
		{name: "unpack_failure_after_output", unpackError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			var source bytes.Buffer
			tw := tar.NewWriter(&source)
			if !tc.empty {
				require.NoError(t, tw.WriteHeader(&tar.Header{Name: "hello", Mode: 0o644, Size: 5}))
				_, err := tw.Write([]byte("world"))
				require.NoError(t, err)
			}
			require.NoError(t, tw.Close())

			var blob bytes.Buffer
			packer, err := nydusify.Pack(ctx, &blob, nydusify.PackOption{BuilderPath: builder})
			require.NoError(t, err)
			_, err = io.Copy(packer, bytes.NewReader(source.Bytes()))
			require.NoError(t, err)
			require.NoError(t, packer.Close())

			cs, err := local.NewStore(filepath.Join(t.TempDir(), "content"))
			require.NoError(t, err)
			desc := ocispecs.Descriptor{
				Digest:    digest.FromBytes(blob.Bytes()),
				Size:      int64(blob.Len()),
				MediaType: nydusify.MediaTypeNydusBlob,
				Annotations: map[string]string{
					nydusify.LayerAnnotationNydusBlob:    "true",
					nydusify.LayerAnnotationUncompressed: digest.FromBytes(blob.Bytes()).String(),
				},
			}
			require.NoError(t, content.WriteBlob(ctx, cs, "nydus-test", bytes.NewReader(blob.Bytes()), desc))
			if tc.unpackError {
				wrapper := filepath.Join(t.TempDir(), "nydus-image-fail")
				require.NoError(t, os.WriteFile(wrapper, []byte("#!/bin/sh\n\"$NYDUS_TEST_BUILDER\" \"$@\" || exit \"$?\"\nexit 42\n"), 0o700)) //nolint:gosec // Executable test wrapper confined to t.TempDir.
				t.Setenv("NYDUS_TEST_BUILDER", builder)
				t.Setenv("NYDUS_BUILDER", wrapper)
			}
			root := t.TempDir()
			applier := NewFileSystemApplierWithWindows(cs, apply.NewFileSystemApplier(cs))
			got, err := applier.Apply(ctx, desc, []mount.Mount{{Type: "bind", Source: root, Options: []string{"rbind", "rw"}}})
			if tc.unpackError {
				require.ErrorContains(t, err, "exit status 42")
				require.Empty(t, got.Digest)
			} else {
				require.NoError(t, err)
				require.Equal(t, desc.Digest, got.Digest)
				require.NotEqual(t, digest.FromBytes(source.Bytes()), got.Digest)
			}
			if !tc.empty {
				dt, err := os.ReadFile(filepath.Join(root, "hello"))
				require.NoError(t, err)
				require.Equal(t, "world", string(dt))
			}
		})
	}
}

func TestApplyNydusRejectsContentMismatch(t *testing.T) {
	cs, err := local.NewStore(filepath.Join(t.TempDir(), "content"))
	require.NoError(t, err)
	dt := []byte("stored bytes")
	stored := ocispecs.Descriptor{Digest: digest.FromBytes(dt), Size: int64(len(dt))}
	require.NoError(t, content.WriteBlob(t.Context(), cs, "nydus-test", bytes.NewReader(dt), stored))
	desc := stored
	desc.Digest = digest.FromString("different bytes")
	desc.MediaType = nydusify.MediaTypeNydusBlob
	desc.Annotations = map[string]string{nydusify.LayerAnnotationNydusBlob: "true"}
	applier := NewFileSystemApplierWithWindows(&wrongNydusProvider{Provider: cs, stored: stored}, apply.NewFileSystemApplier(cs))
	_, err = applier.Apply(t.Context(), desc, nil)
	require.ErrorContains(t, err, "digest")
}

func TestApplyNydusRejectsSizeMismatch(t *testing.T) {
	cs, err := local.NewStore(filepath.Join(t.TempDir(), "content"))
	require.NoError(t, err)
	dt := []byte("stored bytes")
	stored := ocispecs.Descriptor{Digest: digest.FromBytes(dt), Size: int64(len(dt))}
	require.NoError(t, content.WriteBlob(t.Context(), cs, "nydus-test", bytes.NewReader(dt), stored))
	for _, tc := range []struct {
		name string
		size int64
	}{
		{name: "smaller", size: stored.Size - 1},
		{name: "larger", size: stored.Size + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			desc := stored
			desc.Size = tc.size
			desc.MediaType = nydusify.MediaTypeNydusBlob
			desc.Annotations = map[string]string{nydusify.LayerAnnotationNydusBlob: "true"}
			applier := NewFileSystemApplierWithWindows(&wrongNydusProvider{Provider: cs, stored: stored}, apply.NewFileSystemApplier(cs))
			_, err := applier.Apply(t.Context(), desc, nil)
			require.ErrorContains(t, err, "nydus blob size mismatch")
		})
	}
}

type wrongNydusProvider struct {
	content.Provider
	stored ocispecs.Descriptor
}

func (p *wrongNydusProvider) ReaderAt(ctx context.Context, _ ocispecs.Descriptor) (content.ReaderAt, error) {
	return p.Provider.ReaderAt(ctx, p.stored)
}
