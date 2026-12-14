package workspace

import (
	"context"

	"github.com/digitaldrywood/detent/internal/workspace/checkpoint"
)

var ErrCheckpointUnsafe = checkpoint.ErrUnsafe

type CheckpointSelection = checkpoint.Selection
type CheckpointPlan = checkpoint.Plan
type CheckpointRecord = checkpoint.Record
type CheckpointRef = checkpoint.Ref
type checkpointGitRunner = checkpoint.GitRunner

const CheckpointRefPrefix = checkpoint.CheckpointRefPrefix

func WriteCheckpointRecord(plan CheckpointPlan, record CheckpointRecord) error {
	return checkpoint.WriteRecord(plan, record)
}
func checkpointRefGit(path string, env ...string) checkpointGitRunner {
	return checkpoint.RefGit(path, env...)
}
func checkpointMatches(ctx context.Context, path string, ref *CheckpointRef) bool {
	return checkpoint.Matches(ctx, path, ref)
}
func restoreCheckpointTree(ctx context.Context, path string, ref *CheckpointRef) error {
	return checkpoint.RestoreTree(ctx, path, ref)
}
