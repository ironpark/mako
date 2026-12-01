package migrate

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/pkg/fsutil"
)

func moveAgentSessions(j *journal, store SessionStore, agentName, fromDir, toDir string) (int, error) {
	if filepath.Clean(fromDir) == filepath.Clean(toDir) {
		return 0, nil
	}
	fromClean := filepath.Clean(fromDir)
	moved := 0
	agyConvIDs := map[string]bool{}

	for _, entry := range store.SavedSessions(agentName) {
		convID := entry.ConversationID
		srcPath := entry.TranscriptPath
		if srcPath == "" && convID != "" {
			srcPath = locateTranscriptUnder(agentName, fromClean, convID)
		}

		var newPath string
		didMove := false

		if agentName == "agy" {
			if convID == "" && srcPath != "" && withinDir(fromClean, srcPath) {
				convID = agyConvIDFromPath(fromClean, srcPath)
			}
			if convID != "" {
				srcBrain := filepath.Join(fromClean, "brain", convID)
				dstBrain := filepath.Join(toDir, "brain", convID)
				if _, err := os.Stat(srcBrain); err == nil {
					if err := j.move(srcBrain, dstBrain); err != nil {
						return moved, err
					}
					didMove = true
				}
				if didMove || (srcPath != "" && withinDir(fromClean, srcPath)) {
					agyConvIDs[convID] = true
				}
				if srcPath != "" && withinDir(fromClean, srcPath) {
					rel, _ := filepath.Rel(fromClean, srcPath)
					newPath = filepath.Join(toDir, rel)
				}
			}
		} else if srcPath != "" && withinDir(fromClean, srcPath) {
			rel, err := filepath.Rel(fromClean, srcPath)
			if err == nil {
				dstPath := filepath.Join(toDir, rel)
				if _, err := os.Stat(srcPath); err == nil {
					if err := j.move(srcPath, dstPath); err != nil {
						return moved, err
					}
					didMove = true
					newPath = dstPath
					if agentName == "claude" {
						// Move sibling <convID>/ subagents directory if present.
						subDir := strings.TrimSuffix(srcPath, ".jsonl")
						if info, err := os.Stat(subDir); err == nil && info.IsDir() {
							dstSubDir := strings.TrimSuffix(dstPath, ".jsonl")
							if err := j.move(subDir, dstSubDir); err != nil {
								return moved, err
							}
						}
					}
				}
			}
		}

		if newPath != "" && newPath != entry.TranscriptPath {
			store.SetTranscriptPath(entry.ID, newPath)
		}
		if didMove {
			moved++
		}
	}

	if agentName == "agy" && len(agyConvIDs) > 0 {
		if err := migrateAgyHistory(j, filepath.Join(fromClean, "history.jsonl"), filepath.Join(toDir, "history.jsonl"), agyConvIDs); err != nil {
			return moved, err
		}
	}

	return moved, nil
}

func locateTranscriptUnder(agentName, root, convID string) string {
	switch agentName {
	case "claude":
		matches, _ := filepath.Glob(filepath.Join(root, "projects", "*", convID+".jsonl"))
		if len(matches) > 0 {
			return matches[0]
		}
	case "codex":
		matches, _ := filepath.Glob(filepath.Join(root, "sessions", "*", "*", "*", "rollout-*-"+convID+".jsonl"))
		if len(matches) > 0 {
			return matches[0]
		}
	case "agy":
		p := filepath.Join(root, "brain", convID, ".system_generated", "logs", "transcript_full.jsonl")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

func agyConvIDFromPath(root, p string) string {
	rel, err := filepath.Rel(filepath.Join(root, "brain"), p)
	if err != nil {
		return ""
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) > 0 && agent.ValidID.MatchString(parts[0]) {
		return parts[0]
	}
	return ""
}

func migrateAgyHistory(j *journal, srcHistory, dstHistory string, convIDs map[string]bool) error {
	data, err := os.ReadFile(srcHistory)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var kept, moved [][]byte
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	for sc.Scan() {
		line := bytes.Clone(sc.Bytes())
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var rec struct {
			ConversationID string `json:"conversationId"`
		}
		if json.Unmarshal(line, &rec) == nil && convIDs[rec.ConversationID] {
			moved = append(moved, line)
		} else {
			kept = append(kept, line)
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	if len(moved) == 0 {
		return nil
	}

	if err := j.mkdirAll(filepath.Dir(dstHistory), 0o700); err != nil {
		return err
	}
	if err := j.snapshotFile(srcHistory); err != nil {
		return err
	}
	if err := j.snapshotFile(dstHistory); err != nil {
		return err
	}
	var dstExisting []byte
	if b, err := os.ReadFile(dstHistory); err == nil {
		dstExisting = b
	} else if !os.IsNotExist(err) {
		return err
	}
	var dstBuf bytes.Buffer
	dstBuf.Write(dstExisting)
	if len(dstExisting) > 0 && dstExisting[len(dstExisting)-1] != '\n' {
		dstBuf.WriteByte('\n')
	}
	for _, line := range moved {
		dstBuf.Write(line)
		dstBuf.WriteByte('\n')
	}
	if err := fsutil.Write(dstHistory, dstBuf.Bytes()); err != nil {
		return err
	}

	var srcBuf bytes.Buffer
	for _, line := range kept {
		srcBuf.Write(line)
		srcBuf.WriteByte('\n')
	}
	return fsutil.Write(srcHistory, srcBuf.Bytes())
}

func withinDir(root, path string) bool {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
