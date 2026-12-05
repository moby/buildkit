package opsutils

import (
	"fmt"
	"testing"

	"github.com/moby/buildkit/solver/pb"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
)

func TestValidateDiffNilInputs(t *testing.T) {
	require.Error(t, Validate(&pb.Op{Op: &pb.Op_Diff{Diff: &pb.DiffOp{Lower: nil, Upper: &pb.UpperDiffInput{Input: -1}}}}))
	require.Error(t, Validate(&pb.Op{Op: &pb.Op_Diff{Diff: &pb.DiffOp{Lower: &pb.LowerDiffInput{Input: -1}, Upper: nil}}}))
	require.NoError(t, Validate(&pb.Op{Op: &pb.Op_Diff{Diff: &pb.DiffOp{Lower: &pb.LowerDiffInput{Input: -1}, Upper: &pb.UpperDiffInput{Input: -1}}}}))
}

func TestValidateExecMountInput(t *testing.T) {
	execOp := func(inputs []*pb.Input, mounts []*pb.Mount) *pb.Op {
		return &pb.Op{
			Inputs: inputs,
			Op: &pb.Op_Exec{Exec: &pb.ExecOp{
				Meta:   &pb.Meta{Args: []string{"sh"}},
				Mounts: mounts,
			}},
		}
	}
	rootMount := &pb.Mount{Dest: pb.RootMount, Input: int64(pb.Empty)}

	// negative, non-sentinel input must be rejected at load for any mount type,
	// including special mounts that skip the index check in getMountDeps.
	for _, mt := range []pb.MountType{pb.MountType_TMPFS, pb.MountType_SECRET, pb.MountType_SSH, pb.MountType_BIND} {
		require.ErrorContains(t, Validate(execOp(nil, []*pb.Mount{
			rootMount,
			{Dest: "/mnt", MountType: mt, Input: -2},
		})), "invalid exec op mount input index", "mount type %s", mt)
	}

	// the Empty sentinel and a valid in-range input must be accepted.
	require.NoError(t, Validate(execOp([]*pb.Input{{}}, []*pb.Mount{
		{Dest: pb.RootMount, MountType: pb.MountType_BIND, Input: 0},
		{Dest: "/mnt", MountType: pb.MountType_TMPFS, Input: int64(pb.Empty)},
	})))

	// NewExecOp calls Validate with only Op set (no Inputs), so the upper
	// bound is not known at this point and must not be enforced here; a
	// non-negative input must still be accepted. The upper bound is checked at
	// runtime by getMountDeps and PrepareMounts.
	require.NoError(t, Validate(execOp(nil, []*pb.Mount{
		{Dest: pb.RootMount, MountType: pb.MountType_BIND, Input: 0},
	})))
}

func TestValidateSourceInputCount(t *testing.T) {
	require.ErrorContains(t, Validate(&pb.Op{
		Inputs: []*pb.Input{{}},
		Op:     &pb.Op_Source{Source: &pb.SourceOp{}},
	}), "invalid source op with 1 inputs")

	require.NoError(t, Validate(&pb.Op{
		Op: &pb.Op_Source{Source: &pb.SourceOp{}},
	}))
}

func TestValidateDiffInputCount(t *testing.T) {
	tests := []struct {
		name       string
		inputs     []*pb.Input
		lower      int64
		upper      int64
		wantErr    bool
		innerCount int
	}{
		{name: "scratch to scratch", lower: int64(pb.Empty), upper: int64(pb.Empty)},
		{name: "scratch to input", inputs: []*pb.Input{{}}, lower: int64(pb.Empty), upper: 0},
		{name: "input to scratch", inputs: []*pb.Input{{}}, lower: 0, upper: int64(pb.Empty)},
		{name: "input to input", inputs: []*pb.Input{{}, {}}, lower: 0, upper: 1},
		{name: "extra outer input", inputs: []*pb.Input{{}}, lower: int64(pb.Empty), upper: int64(pb.Empty), wantErr: true, innerCount: 0},
		{name: "missing outer input", lower: int64(pb.Empty), upper: 0, wantErr: true, innerCount: 1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := Validate(&pb.Op{
				Inputs: tc.inputs,
				Op: &pb.Op_Diff{Diff: &pb.DiffOp{
					Lower: &pb.LowerDiffInput{Input: tc.lower},
					Upper: &pb.UpperDiffInput{Input: tc.upper},
				}},
			})
			if tc.wantErr {
				require.ErrorContains(t, err, fmt.Sprintf("invalid diff op with %d inner inputs and %d outer inputs", tc.innerCount, len(tc.inputs)))
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestValidateMergeInputCount(t *testing.T) {
	require.ErrorContains(t, Validate(&pb.Op{
		Inputs: []*pb.Input{{}, {}},
		Op: &pb.Op_Merge{Merge: &pb.MergeOp{
			Inputs: []*pb.MergeInput{{Input: 0}},
		}},
	}), "invalid merge op with 1 inner inputs and 2 outer inputs")

	require.NoError(t, Validate(&pb.Op{
		Inputs: []*pb.Input{{}, {}},
		Op: &pb.Op_Merge{Merge: &pb.MergeOp{
			Inputs: []*pb.MergeInput{{Input: 0}, {Input: 1}},
		}},
	}))
}

func TestValidateBuildNilInput(t *testing.T) {
	// A key-only map entry decodes to a nil map value.
	var entry []byte
	entry = protowire.AppendTag(entry, 1, protowire.BytesType)
	entry = protowire.AppendString(entry, pb.LLBDefinitionInput)
	var dt []byte
	dt = protowire.AppendTag(dt, 2, protowire.BytesType)
	dt = protowire.AppendBytes(dt, entry)

	var op pb.BuildOp
	require.NoError(t, op.UnmarshalVT(dt))
	require.Contains(t, op.Inputs, pb.LLBDefinitionInput)
	require.Nil(t, op.Inputs[pb.LLBDefinitionInput])

	require.ErrorContains(t, Validate(&pb.Op{
		Op: &pb.Op_Build{Build: &op},
	}), "invalid build op with nil input")

	require.NoError(t, Validate(&pb.Op{
		Op: &pb.Op_Build{Build: &pb.BuildOp{
			Inputs: map[string]*pb.BuildInput{pb.LLBDefinitionInput: {Input: 0}},
		}},
	}))
}
