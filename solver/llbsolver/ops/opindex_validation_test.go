package ops

import (
	"testing"

	"github.com/moby/buildkit/solver"
	"github.com/moby/buildkit/solver/llbsolver/errdefs"
	"github.com/moby/buildkit/solver/pb"
	"github.com/moby/buildkit/worker"
	"github.com/stretchr/testify/require"
)

// These exercise malicious op input indices that previously panicked the
// daemon (out-of-range / negative slice indexing). They must now return an
// error instead of panicking.

func TestExecMountNegativeInput(t *testing.T) {
	op := &ExecOp{
		op: &pb.ExecOp{
			Meta:   &pb.Meta{Args: []string{"x"}},
			Mounts: []*pb.Mount{{Dest: "/", Input: -2}},
		},
		numInputs: 1,
	}
	require.NotPanics(t, func() {
		_, _, err := op.CacheMap(t.Context(), testJobContext(t), 1)
		require.Error(t, err)
	})
}

func TestFileCopySecondaryNegativeInput(t *testing.T) {
	fo := &pb.FileOp{
		Actions: []*pb.FileAction{
			{
				Input:          0,
				SecondaryInput: -2,
				Output:         0,
				Action: &pb.FileAction_Copy{
					Copy: &pb.FileActionCopy{Src: "/src", Dest: "/dest"},
				},
			},
		},
	}
	f := &fileOp{op: fo, numInputs: 1}
	require.NotPanics(t, func() {
		_, _, err := f.CacheMap(t.Context(), testJobContext(t), 1)
		require.Error(t, err)
	})
}

func TestFileOwnerUnboundedInput(t *testing.T) {
	fo := &pb.FileOp{
		Actions: []*pb.FileAction{
			{
				Input:          0,
				SecondaryInput: -1,
				Output:         0,
				Action: &pb.FileAction_Mkdir{
					Mkdir: &pb.FileActionMkDir{
						Path: "/foo",
						Mode: 0700,
						Owner: &pb.ChownOpt{
							User: &pb.UserOpt{User: &pb.UserOpt_ByName{ByName: &pb.NamedUserOpt{Input: 1000000}}},
						},
					},
				},
			},
		},
	}
	f := &fileOp{op: fo, numInputs: 1}
	require.NotPanics(t, func() {
		_, _, err := f.CacheMap(t.Context(), testJobContext(t), 1)
		require.Error(t, err)
	})
}

func TestFileOwnerInputWithoutInputs(t *testing.T) {
	// numInputs == 0 edge: owner references input 0 but there are no inputs.
	fo := &pb.FileOp{
		Actions: []*pb.FileAction{
			{
				Input:          -1,
				SecondaryInput: -1,
				Output:         0,
				Action: &pb.FileAction_Mkdir{
					Mkdir: &pb.FileActionMkDir{
						Path: "/foo",
						Mode: 0700,
						Owner: &pb.ChownOpt{
							User: &pb.UserOpt{User: &pb.UserOpt_ByName{ByName: &pb.NamedUserOpt{Input: 0}}},
						},
					},
				},
			},
		},
	}
	f := &fileOp{op: fo, numInputs: 0}
	require.NotPanics(t, func() {
		_, _, err := f.CacheMap(t.Context(), testJobContext(t), 1)
		require.Error(t, err)
	})
}

func TestFileSymlinkOwnerUnboundedInput(t *testing.T) {
	for _, tc := range []struct {
		name  string
		owner *pb.ChownOpt
	}{
		{
			name: "user",
			owner: &pb.ChownOpt{
				User: &pb.UserOpt{User: &pb.UserOpt_ByName{ByName: &pb.NamedUserOpt{Input: 1}}},
			},
		},
		{
			name: "group",
			owner: &pb.ChownOpt{
				Group: &pb.UserOpt{User: &pb.UserOpt_ByName{ByName: &pb.NamedUserOpt{Input: 1}}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fo := &pb.FileOp{
				Actions: []*pb.FileAction{
					{
						Input:          -1,
						SecondaryInput: -1,
						Output:         0,
						Action: &pb.FileAction_Symlink{
							Symlink: &pb.FileActionSymlink{
								Oldpath: "target",
								Newpath: "/link",
								Owner:   tc.owner,
							},
						},
					},
				},
			}
			f := &fileOp{op: fo, numInputs: 0}
			require.NotPanics(t, func() {
				_, _, err := f.CacheMap(t.Context(), testJobContext(t), 1)
				require.ErrorContains(t, err, "invalid input index 1")
			})

			s, rb := newTestFileSolver()
			outs, err := s.Solve(t.Context(), nil, fo.Actions, nil)
			require.ErrorContains(t, err, "invalid user index: 1")
			rb.checkReleased(t, outs)
		})
	}
}

func TestExecMountInputWrapsInt(t *testing.T) {
	// On 32-bit platforms these wrap to a negative or zero int and must not
	// bypass the upper-bound check.
	for _, input := range []int64{1 << 31, 1 << 32} {
		op := &ExecOp{
			op: &pb.ExecOp{
				Meta:   &pb.Meta{Args: []string{"x"}},
				Mounts: []*pb.Mount{{Dest: "/", Input: input}},
			},
			numInputs: 1,
		}
		require.NotPanics(t, func() {
			_, _, err := op.CacheMap(t.Context(), testJobContext(t), 1)
			require.ErrorContains(t, err, "invalid mountinput")
		}, "input %d", input)
	}
}

func TestExecMountInputWrapsIntErrorCleanup(t *testing.T) {
	// TMPFS mounts skip getMountDeps, so PrepareMounts rejects the input and
	// Exec's error cleanup must not index inputs with a wrapped value.
	for _, input := range []int64{1 << 31, 1 << 32} {
		op := &ExecOp{
			op: &pb.ExecOp{
				Meta:   &pb.Meta{Args: []string{"x"}},
				Mounts: []*pb.Mount{{Dest: "/tmp", MountType: pb.MountType_TMPFS, Input: input}},
			},
			numInputs: 1,
		}
		inputs := []solver.Result{worker.NewWorkerRefResult(nil, nil)}
		require.NotPanics(t, func() {
			_, err := op.Exec(t.Context(), testJobContext(t), inputs)
			require.ErrorContains(t, err, "missing input")
			var execErr *errdefs.ExecError
			require.ErrorAs(t, err, &execErr)
		}, "input %d", input)
	}
}
