package gitref

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"
)

// WorktreeTimeout is how long making a worktree can take, the repository's
// setup_cmd included.
const WorktreeTimeout = 3 * time.Minute

// RemoveWorktreeTimeout is how long removing a worktree can take, the
// repository's teardown_cmd included.
const RemoveWorktreeTimeout = 3 * time.Minute

// Checkpoint kinds stored under refs/mako/.
const (
	CheckpointTurn       = "turn"
	CheckpointPreRestore = "pre-restore"
)

// CheckpointEntry describes one captured work-tree checkpoint.
type CheckpointEntry struct {
	Key         string `json:"key"`
	Kind        string `json:"kind"`
	Commit      string `json:"commit"`
	SessionID   string `json:"session_id,omitempty"`
	Prompt      string `json:"prompt,omitempty"`
	WorktreeKey string `json:"worktree_key,omitempty"`
	CreatedAt   int64  `json:"created_at"`
}

// PromptKey hashes the words that started a turn so checkpoints can be matched
// to turns without storing the raw prompt text.
func PromptKey(text string) string {
	text = strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	if text == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:8])
}
