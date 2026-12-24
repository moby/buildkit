//go:build nydus

package winlayers

import (
	"context"
	"io"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/diff"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/pkg/archive"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/pkg/errors"

	nydusify "github.com/containerd/nydus-snapshotter/pkg/converter"
)

func isNydusBlob(ctx context.Context, desc ocispecs.Descriptor) bool {
	if desc.Annotations == nil {
		return false
	}

	hasMediaType := desc.MediaType == nydusify.MediaTypeNydusBlob
	_, hasAnno := desc.Annotations[nydusify.LayerAnnotationNydusBlob]
	return hasMediaType && hasAnno
}

func (s *winApplier) apply(ctx context.Context, desc ocispecs.Descriptor, mounts []mount.Mount, opts ...diff.ApplyOpt) (d ocispecs.Descriptor, err error) {
	if !isNydusBlob(ctx, desc) {
		return s.a.Apply(ctx, desc, mounts, opts...)
	}

	ra, err := s.cs.ReaderAt(ctx, desc)
	if err != nil {
		return ocispecs.Descriptor{}, errors.Wrap(err, "get reader from content store")
	}
	defer ra.Close()
	if desc.Size > 0 && ra.Size() != desc.Size {
		return ocispecs.Descriptor{}, errors.Errorf("nydus blob size mismatch: expected %d, got %d", desc.Size, ra.Size())
	}
	if err := desc.Digest.Validate(); err != nil {
		return ocispecs.Descriptor{}, errors.Wrap(err, "invalid nydus blob digest")
	}
	// Nydus defines its diffID over the encoded blob, not the reconstructed tar.
	verifiedDigest, err := desc.Digest.Algorithm().FromReader(content.NewReader(ra))
	if err != nil {
		return ocispecs.Descriptor{}, errors.Wrap(err, "verify nydus blob")
	}
	if verifiedDigest != desc.Digest {
		return ocispecs.Descriptor{}, errors.Errorf("nydus blob digest mismatch: expected %s, got %s", desc.Digest, verifiedDigest)
	}

	if err := mount.WithTempMount(ctx, mounts, func(root string) error {
		pr, pw := io.Pipe()
		go func() {
			defer pw.Close()
			if err := nydusify.Unpack(ctx, ra, pw, nydusify.UnpackOption{}); err != nil {
				pw.CloseWithError(errors.Wrap(err, "unpack nydus blob"))
			}
		}()
		defer pr.Close()

		if _, err := archive.Apply(ctx, root, pr); err != nil {
			return errors.Wrap(err, "apply nydus blob")
		}
		if _, err := io.Copy(io.Discard, pr); err != nil {
			return errors.Wrap(err, "finish unpacking nydus blob")
		}

		return nil
	}); err != nil {
		return ocispecs.Descriptor{}, err
	}

	return ocispecs.Descriptor{
		MediaType: nydusify.MediaTypeNydusBlob,
		Size:      ra.Size(),
		Digest:    verifiedDigest,
	}, nil
}
