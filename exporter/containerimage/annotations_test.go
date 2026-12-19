package containerimage

import (
	"testing"

	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

func TestAnnotationsGroupPlatform(t *testing.T) {
	ag := AnnotationsGroup{
		"": {
			Index:              map[string]string{"example.com/index": "generic index"},
			IndexDescriptor:    map[string]string{},
			Manifest:           map[string]string{"example.com/generic": "generic"},
			ManifestDescriptor: map[string]string{},
		},
		"linux/amd64": {
			Index:              map[string]string{},
			IndexDescriptor:    map[string]string{},
			Manifest:           map[string]string{"org.opencontainers.image.title": "amd64 title"},
			ManifestDescriptor: map[string]string{"example.com/descriptor": "amd64 descriptor"},
		},
		"linux/arm64": {
			Index:              map[string]string{},
			IndexDescriptor:    map[string]string{},
			Manifest:           map[string]string{"org.opencontainers.image.title": "arm64 title"},
			ManifestDescriptor: map[string]string{},
		},
	}

	amd64 := ocispecs.Platform{OS: "linux", Architecture: "amd64"}
	got := ag.Platform(&amd64)
	require.Equal(t, "amd64 title", got.Manifest["org.opencontainers.image.title"])
	require.Equal(t, "generic", got.Manifest["example.com/generic"])
	require.Equal(t, "amd64 descriptor", got.ManifestDescriptor["example.com/descriptor"])
	require.Equal(t, "generic index", got.Index["example.com/index"])

	got = ag.Platform(nil)
	_, ok := got.Manifest["org.opencontainers.image.title"]
	require.False(t, ok)
	require.Equal(t, "generic", got.Manifest["example.com/generic"])
}
