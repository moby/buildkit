package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ctd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/continuity/fs/fstest"
	"github.com/moby/buildkit/client/llb"
	"github.com/moby/buildkit/exporter/containerimage/exptypes"
	"github.com/moby/buildkit/util/testutil/integration"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

func testBuildWithLocalFiles(t *testing.T, sb integration.Sandbox) {
	dir := integration.Tmpdir(
		t,
		fstest.CreateFile("foo", integration.UnixOrWindows([]byte("bar"), []byte("bar\r\n")), 0600),
	)

	img := integration.UnixOrWindows("busybox", "nanoserver:latest")
	createFile := integration.UnixOrWindows(
		"sh -c 'echo -n bar > foo2'",
		`cmd /S /C ">C:\\Windows\\Temp\\foo2 echo bar"`,
	)
	// Nano Server lacks fc.exe. Match the single line and check the byte length.
	compareFiles := integration.UnixOrWindows(
		"cmp -s /mnt/foo foo2",
		`cmd /S /C "findstr /L /X /G:C:\\Windows\\Temp\\foo2 C:\\mnt\\foo >NUL && `+
			`for %I in (C:\\mnt\\foo) do for %J in (C:\\Windows\\Temp\\foo2) do if not %~zI==%~zJ exit /b 1"`,
	)

	st := llb.Image(img).
		Run(llb.Shlex(createFile)).
		Run(llb.Shlex(compareFiles))

	st.AddMount("/mnt", llb.Local("src"), llb.Readonly)

	rdr, err := marshal(sb.Context(), st.Root())
	require.NoError(t, err)

	cmd := sb.Cmd(fmt.Sprintf("build --progress=plain --local src=%s", dir))
	cmd.Stdin = rdr

	err = cmd.Run()
	require.NoError(t, err)
}

func testBuildLocalExporter(t *testing.T, sb integration.Sandbox) {
	img := integration.UnixOrWindows("busybox", "nanoserver:latest")
	cmdStr := integration.UnixOrWindows(
		"sh -c 'echo -n bar > /out/foo'",
		`cmd /c "echo bar > C:/out/foo"`,
	)

	st := llb.Image(img).Run(llb.Shlex(cmdStr))

	out := st.AddMount("/out", llb.Scratch())

	rdr, err := marshal(sb.Context(), out)
	require.NoError(t, err)

	tmpdir := t.TempDir()

	cmd := sb.Cmd(fmt.Sprintf("build --progress=plain --output type=local,dest=%s", tmpdir))
	cmd.Stdin = rdr
	err = cmd.Run()

	require.NoError(t, err)

	dt, err := os.ReadFile(filepath.Join(tmpdir, "foo"))
	require.NoError(t, err)

	// in windows plain echo in cmd.exe will always append \r\n (CRLF)
	actualContent := integration.UnixOrWindows(string(dt), strings.TrimSpace(string(dt)))
	require.Equal(t, "bar", actualContent)
}

func testBuildContainerdExporter(t *testing.T, sb integration.Sandbox) {
	cdAddress := sb.ContainerdAddress()
	if cdAddress == "" {
		t.Skip("test is only for containerd worker")
	}

	baseImg := integration.UnixOrWindows("busybox", "nanoserver:latest")
	cmdStr := integration.UnixOrWindows(
		"sh -c 'echo -n bar > /foo'",
		`cmd /c "echo bar > C:/foo"`,
	)

	st := llb.Image(baseImg).Run(llb.Shlex(cmdStr))

	rdr, err := marshal(sb.Context(), st.Root())
	require.NoError(t, err)

	imageName := "example.com/moby/imageexporter:test"

	buildCmd := []string{
		"build", "--progress=plain",
		"--output", "type=image,unpack=true,name=" + imageName,
	}

	cmd := sb.Cmd(strings.Join(buildCmd, " "))
	cmd.Stdin = rdr
	err = cmd.Run()
	require.NoError(t, err)

	client, err := ctd.New(cdAddress, ctd.WithTimeout(60*time.Second))
	require.NoError(t, err)
	defer client.Close()

	ctx := namespaces.WithNamespace(t.Context(), "buildkit")

	img, err := client.GetImage(ctx, imageName)
	require.NoError(t, err)

	// NOTE: by default, it is overlayfs on Linux, windows on Windows
	snapshotter := integration.UnixOrWindows("overlayfs", "windows")
	if sn := sb.Snapshotter(); sn != "" {
		snapshotter = sn
	}
	ok, err := img.IsUnpacked(ctx, snapshotter)
	require.NoError(t, err)
	require.Equal(t, true, ok)
}

func testBuildMetadataFile(t *testing.T, sb integration.Sandbox) {
	img := integration.UnixOrWindows("busybox", "nanoserver:latest")
	cmdStr := integration.UnixOrWindows(
		"sh -c 'echo -n bar > /foo'",
		`cmd /c "echo bar > C:/foo"`,
	)

	st := llb.Image(img).Run(llb.Shlex(cmdStr))

	rdr, err := marshal(sb.Context(), st.Root())
	require.NoError(t, err)

	tmpDir := t.TempDir()

	imageName := "example.com/moby/metadata:test"
	metadataFile := filepath.Join(tmpDir, "metadata.json")

	buildCmd := []string{
		"build", "--progress=plain",
		"--output type=image,name=" + imageName + ",push=false",
		"--metadata-file", metadataFile,
	}

	cmd := sb.Cmd(strings.Join(buildCmd, " "))
	cmd.Stdin = rdr
	err = cmd.Run()
	require.NoError(t, err)

	require.FileExists(t, metadataFile)
	metadataBytes, err := os.ReadFile(metadataFile)
	require.NoError(t, err)

	var metadata map[string]any
	err = json.Unmarshal(metadataBytes, &metadata)
	require.NoError(t, err)

	require.Contains(t, metadata, exptypes.ExporterImageNameKey)
	require.Equal(t, imageName, metadata[exptypes.ExporterImageNameKey])

	require.Contains(t, metadata, exptypes.ExporterImageDigestKey)
	digest := metadata[exptypes.ExporterImageDigestKey]
	require.NotEmpty(t, digest)

	require.Contains(t, metadata, exptypes.ExporterImageDescriptorKey)
	var desc *ocispecs.Descriptor
	dtdesc, err := json.Marshal(metadata[exptypes.ExporterImageDescriptorKey])
	require.NoError(t, err)
	err = json.Unmarshal(dtdesc, &desc)
	require.NoError(t, err)
	require.NotEmpty(t, desc.MediaType)
	require.NotEmpty(t, desc.Digest.String())

	cdAddress := sb.ContainerdAddress()
	if cdAddress == "" {
		t.Log("no containerd worker, skipping digest verification")
	} else {
		client, err := ctd.New(cdAddress, ctd.WithTimeout(60*time.Second))
		require.NoError(t, err)
		defer client.Close()

		ctx := namespaces.WithNamespace(t.Context(), "buildkit")

		img, err := client.GetImage(ctx, imageName)
		require.NoError(t, err)

		require.Equal(t, img.Metadata().Target.Digest.String(), digest)
	}
}

func testBuildPushProgress(t *testing.T, sb integration.Sandbox) {
	registry, err := sb.NewRegistry()
	if errors.Is(err, integration.ErrRequirements) {
		t.Skip(err.Error())
	}
	require.NoError(t, err)

	base := integration.UnixOrWindows(llb.Scratch(), llb.Image("nanoserver:latest"))
	st := base.File(llb.Mkfile("foo", 0600, []byte("data")))
	rdr, err := marshal(sb.Context(), st)
	require.NoError(t, err)

	imageName := registry + "/foo/bar:latest"
	cmd := sb.Cmd("build", "--progress=plain", "--output", "type=image,name="+imageName+",push=true")
	cmd.Stdin = rdr

	dt, err := cmd.CombinedOutput()
	require.NoError(t, err, string(dt))
	require.Contains(t, string(dt), "pushing layers")
	require.Contains(t, string(dt), "pushing manifest for "+imageName+"@")
}

func marshal(ctx context.Context, st llb.State) (io.Reader, error) {
	def, err := st.Marshal(ctx)
	if err != nil {
		return nil, err
	}
	dt, err := def.ToPB().Marshal()
	if err != nil {
		return nil, err
	}
	return bytes.NewBuffer(dt), nil
}
