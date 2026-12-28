package sessionstore

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/agent/resume"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/fsutil"
	"google.golang.org/protobuf/proto"
)

const (
	V2Filename = "sessions.v2.json"
	V1Filename = "sessions.json"
)

// FileV2 is the on-disk JSON envelope for <makoDir>/sessions.v2.json.
type FileV2 struct {
	Version int                   `json:"version"`
	NodeID  string                `json:"node_id"`
	Records map[string]*Record    `json:"records"`
	Runs    map[string]RunPersist `json:"runs,omitempty"`
}

// LegacyPromotion represents a deprecated pending_promotion entry found inside
// v1 sessions.json so the daemon can lift it non-destructively into
// PromotionLedger (promotions.json).
type LegacyPromotion struct {
	SessionID           string
	SourceProject       string
	SessionWorktreePath string
	Repo                string
	WorktreePath        string
	Branch              string
	SnapshotPrefix      string
	Phase               string
	MatchedPlace        bool
}

// MigrateV1Result is the pure deterministic output of MigrateV1.
type MigrateV1Result struct {
	File             FileV2
	LegacyPromotions []LegacyPromotion
}

// LoadResult reports the outcome of Store.Load.
type LoadResult struct {
	Migrated         bool
	BackupPath       string
	BackupSHA256     string
	LegacyPromotions []LegacyPromotion
}

type legacyV1File struct {
	Version  *int                       `json:"version,omitempty"`
	NodeID   string                     `json:"node_id"`
	Sessions map[string]json.RawMessage `json:"sessions"`
}

type legacyV1PendingPromotion struct {
	Repo           string `json:"repo"`
	WorktreePath   string `json:"worktree_path"`
	Branch         string `json:"branch"`
	SnapshotPrefix string `json:"snapshot_prefix,omitempty"`
	Phase          string `json:"phase"`
}

type legacyV1Entry struct {
	RunID                 string                    `json:"run_id,omitempty"`
	CodexRunID            string                    `json:"codex_run_id,omitempty"`
	Intent                string                    `json:"intent,omitempty"`
	AgentPID              int                       `json:"agent_pid,omitempty"`
	Info                  json.RawMessage           `json:"info"`
	Request               json.RawMessage           `json:"request"`
	TranscriptPath        string                    `json:"transcript_path,omitempty"`
	ACPSessionID          string                    `json:"acp_session_id,omitempty"`
	ACP                   *corewire.ACPMeta         `json:"acp,omitempty"`
	ACPInit               json.RawMessage           `json:"acp_init,omitempty"`
	ParentID              string                    `json:"parent_session,omitempty"`
	ParentNodeID          string                    `json:"parent_node,omitempty"`
	PluginID              string                    `json:"plugin_id,omitempty"`
	PluginInstallID       uint64                    `json:"plugin_install_id,omitempty"`
	PinnedRepo            *string                   `json:"pinned_repo,omitempty"`
	PinnedRemote          *string                   `json:"pinned_remote,omitempty"`
	Sandbox               string                    `json:"sandbox,omitempty"`
	Segments              []TranscriptSegment       `json:"segments,omitempty"`
	PendingHandoff        string                    `json:"pending_handoff,omitempty"`
	ForceFresh            bool                      `json:"force_fresh,omitempty"`
	PendingPromotion      *legacyV1PendingPromotion `json:"pending_promotion,omitempty"`
	TurnCheckpoint        *TurnCheckpoint           `json:"turn_checkpoint,omitempty"`
	ResumeHint            *resume.Hint              `json:"resume_hint,omitempty"`
	WasRunning            bool                      `json:"was_running,omitempty"`
	Restored              bool                      `json:"restored,omitempty"`
	WorkDir               string                    `json:"work_dir,omitempty"`
	OMPTranscriptExpected bool                      `json:"omp_transcript_expected,omitempty"`
	ExternalRemote        bool                      `json:"external_remote,omitempty"`
	ExemptADBPorts        []int                     `json:"exempt_adb_ports,omitempty"`
}

// MigrateV1 is a pure, deterministic, fail-closed converter from legacy v1
// sessions.json bytes to FileV2 + lifted LegacyPromotions.
//
// Fail-closed rules:
//   - Empty, non-object, or corrupt JSON returns an error.
//   - Unknown future version (> 1) returns an error.
//   - Mismatched node_id returns an error.
//   - Malformed entry, info, or request protojson returns an error.
//   - 100% of Sandbox, PinnedRepo, PinnedRemote, ExternalRemote, Conv, Meta
//     are preserved; ephemeral UI fields (State, Busy, Idle, Status, Approval,
//     Dialog, AuthError, ProgramStatus, Tasks, Caps) are discarded.
//   - Intent != "" is converted into FileV2.Runs[id].
//   - pending_promotion is returned in LegacyPromotions (never deleting any files).
func MigrateV1(data []byte, nodeID string) (*MigrateV1Result, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, errors.New("migrate sessions v1: invalid or empty JSON object")
	}
	var raw legacyV1File
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return nil, fmt.Errorf("migrate sessions v1: parse JSON: %w", err)
	}
	if raw.Version != nil && (*raw.Version > 1 || *raw.Version < 0) {
		return nil, fmt.Errorf("migrate sessions v1: unsupported version %d", *raw.Version)
	}
	if raw.NodeID != nodeID {
		return nil, fmt.Errorf("migrate sessions v1: sessions belong to node %q, not %q", raw.NodeID, nodeID)
	}

	out := &MigrateV1Result{
		File: FileV2{
			Version: FormatVersion,
			NodeID:  nodeID,
			Records: make(map[string]*Record, len(raw.Sessions)),
		},
	}

	ids := make([]string, 0, len(raw.Sessions))
	for id := range raw.Sessions {
		ids = append(ids, id)
	}
	slices.Sort(ids)

	for _, id := range ids {
		entryRaw := bytes.TrimSpace(raw.Sessions[id])
		if len(entryRaw) == 0 || entryRaw[0] != '{' {
			return nil, fmt.Errorf("migrate sessions v1: session %q: invalid JSON entry", id)
		}
		var e legacyV1Entry
		if err := json.Unmarshal(entryRaw, &e); err != nil {
			return nil, fmt.Errorf("migrate sessions v1: session %q: %w", id, err)
		}

		info := &protocol.SessionInfo{}
		if len(e.Info) > 0 && string(bytes.TrimSpace(e.Info)) != "null" {
			if err := protoUnmarshal.Unmarshal(e.Info, info); err != nil {
				return nil, fmt.Errorf("migrate sessions v1: session %q info: %w", id, err)
			}
		}
		var req *protocol.OpenSession
		if len(e.Request) > 0 && string(bytes.TrimSpace(e.Request)) != "null" {
			req = &protocol.OpenSession{}
			if err := protoUnmarshal.Unmarshal(e.Request, req); err != nil {
				return nil, fmt.Errorf("migrate sessions v1: session %q request: %w", id, err)
			}
		}

		entryNode := nodeID
		if config.IsSSHNodeID(req.GetNodeId()) {
			entryNode = req.GetNodeId()
		} else if config.IsSSHNodeID(info.GetNodeId()) {
			entryNode = info.GetNodeId()
		}

		wt := proto.CloneOf(info.GetWorktree())
		if wt == nil && req.GetWorktree() != nil && req.GetWorktree().GetPath() != "" {
			wt = proto.CloneOf(req.GetWorktree())
		}

		rec := &Record{
			ID:  id,
			Rev: 1,
			Def: Definition{
				Request:         stripRequestEnv(req),
				NodeID:          entryNode,
				Agent:           cmp.Or(info.GetAgent(), req.GetAgent()),
				Profile:         cmp.Or(info.GetProfile(), req.GetProfile()),
				Protocol:        info.GetAgentProtocol(),
				Headless:        info.GetHeadless(),
				Sandbox:         e.Sandbox,
				ParentID:        e.ParentID,
				ParentNodeID:    e.ParentNodeID,
				PluginID:        e.PluginID,
				PluginInstallID: e.PluginInstallID,
				PinnedRepo:      cloneStringPtr(e.PinnedRepo),
				PinnedRemote:    cloneStringPtr(e.PinnedRemote),
				ExternalRemote:  e.ExternalRemote,
			},
			Meta: Meta{
				Name:      info.GetName(),
				AutoTitle: info.GetAutoTitle(),
				Title:     info.GetTitle(),
			},
			Place: Place{
				Project:  cmp.Or(info.GetProject(), req.GetProject()),
				Worktree: wt,
			},
			Conv: Conversation{
				ConversationID:        info.GetConversationId(),
				TranscriptPath:        e.TranscriptPath,
				ACPSessionID:          e.ACPSessionID,
				OMPTranscriptExpected: e.OMPTranscriptExpected,
				Segments:              slices.Clone(e.Segments),
			},
			Provider: ProviderState{
				Controls: proto.CloneOf(info.GetControls()),
				Goal:     proto.CloneOf(info.GetGoal()),
				FastMode: info.GetFastMode(),
				Cols:     info.GetCols(),
				Rows:     info.GetRows(),
				Turns:    info.GetTurns(),
			},
			Restore: RestorePolicy{
				WasRunning: e.WasRunning,
				Hint:       e.ResumeHint.Clone(),
				Restored:   e.Restored,
				WorkDir:    e.WorkDir,
			},
			Outbox: Outbox{
				PendingHandoff: e.PendingHandoff,
				ForceFresh:     e.ForceFresh,
			},
			Last: LastRun{
				ExitCode: cloneInt64Ptr(info.ExitCode),
			},
		}
		if ts := info.GetLastMessage(); ts != nil && ts.IsValid() {
			t := ts.AsTime()
			rec.Conv.LastMessage = &t
		}
		if ts := info.GetStartedAt(); ts != nil && ts.IsValid() {
			t := ts.AsTime()
			rec.Last.StartedAt = &t
		}
		if e.TurnCheckpoint != nil {
			cp := *e.TurnCheckpoint
			if cp.Seq == 0 {
				cp.Seq = 1
			}
			rec.Checkpoint = &cp
		}

		out.File.Records[id] = rec

		if e.Intent != "" {
			if out.File.Runs == nil {
				out.File.Runs = map[string]RunPersist{}
			}
			var acpCopy *corewire.ACPMeta
			if e.ACP != nil {
				cp := *e.ACP
				acpCopy = &cp
			}
			out.File.Runs[id] = RunPersist{
				SessionID: id,
				Phase:     RunPhase(e.Intent),
				Launch:    rec.Def.Clone(),
				Place:     rec.Place.Clone(),
				Exec: ExecState{
					RunID:          e.RunID,
					CodexRunID:     e.CodexRunID,
					AgentPID:       e.AgentPID,
					ACP:            acpCopy,
					ACPInit:        bytes.Clone(e.ACPInit),
					ExemptADBPorts: normalizePorts(e.ExemptADBPorts),
				},
			}
		}

		if e.PendingPromotion != nil {
			sessWT := rec.Place.Worktree.GetPath()
			matched := sessWT != "" && e.PendingPromotion.WorktreePath != "" &&
				cleanPathEqual(sessWT, e.PendingPromotion.WorktreePath)
			out.LegacyPromotions = append(out.LegacyPromotions, LegacyPromotion{
				SessionID:           id,
				SourceProject:       rec.Place.Project,
				SessionWorktreePath: sessWT,
				Repo:                e.PendingPromotion.Repo,
				WorktreePath:        e.PendingPromotion.WorktreePath,
				Branch:              e.PendingPromotion.Branch,
				SnapshotPrefix:      e.PendingPromotion.SnapshotPrefix,
				Phase:               e.PendingPromotion.Phase,
				MatchedPlace:        matched,
			})
		}
	}

	return out, nil
}

func cleanPathEqual(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// ParseFileV2 parses and validates sessions.v2.json bytes fail-closed.
func ParseFileV2(data []byte, nodeID string) (*FileV2, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, errors.New("read sessions.v2.json: invalid or empty JSON object")
	}
	var f FileV2
	if err := json.Unmarshal(trimmed, &f); err != nil {
		return nil, fmt.Errorf("read sessions.v2.json: %w", err)
	}
	if f.Version != FormatVersion {
		return nil, fmt.Errorf("read sessions.v2.json: unsupported version %d (want %d)", f.Version, FormatVersion)
	}
	if f.NodeID != nodeID {
		return nil, fmt.Errorf("read sessions.v2.json: sessions belong to node %q, not %q", f.NodeID, nodeID)
	}
	if f.Records == nil {
		f.Records = map[string]*Record{}
	}
	for id, rec := range f.Records {
		if rec == nil {
			return nil, fmt.Errorf("read sessions.v2.json: session %q is null", id)
		}
		rec.ID = id
		if rec.Rev == 0 {
			rec.Rev = 1
		}
		if rec.Def.NodeID == "" {
			if config.IsSSHNodeID(rec.Def.Request.GetNodeId()) {
				rec.Def.NodeID = rec.Def.Request.GetNodeId()
			} else {
				rec.Def.NodeID = nodeID
			}
		}
	}
	if f.Runs == nil {
		f.Runs = map[string]RunPersist{}
	}
	for id, rp := range f.Runs {
		rp.SessionID = id
		rp.Exec.ExemptADBPorts = normalizePorts(rp.Exec.ExemptADBPorts)
		f.Runs[id] = rp
	}
	return &f, nil
}

// hasRawV2RequestEnv reports whether raw sessions.v2.json bytes contain any
// non-empty records[*].def.request.env or runs[*].launch.request.env map.
func hasRawV2RequestEnv(data []byte) bool {
	var raw struct {
		Records map[string]struct {
			Def struct {
				Request struct {
					Env map[string]json.RawMessage `json:"env"`
				} `json:"request"`
			} `json:"def"`
		} `json:"records"`
		Runs map[string]struct {
			Launch struct {
				Request struct {
					Env map[string]json.RawMessage `json:"env"`
				} `json:"request"`
			} `json:"launch"`
		} `json:"runs"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return false
	}
	for _, rec := range raw.Records {
		if len(rec.Def.Request.Env) > 0 {
			return true
		}
	}
	for _, rp := range raw.Runs {
		if len(rp.Launch.Request.Env) > 0 {
			return true
		}
	}
	return false
}

// scrubLegacyV1RequestEnv removes any non-empty sessions[*].request.env map
// from legacy v1 sessions.json bytes. When no session contains a non-empty
// request.env, it returns v1Data untouched with changed=false so clean legacy
// files and their backups remain byte-for-byte identical.
func scrubLegacyV1RequestEnv(v1Data []byte) ([]byte, bool, error) {
	trimmed := bytes.TrimSpace(v1Data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false, errors.New("scrub sessions v1: invalid or empty JSON object")
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return nil, false, fmt.Errorf("scrub sessions v1: parse JSON: %w", err)
	}
	var sessionsKey string
	for k := range doc {
		if strings.EqualFold(k, "sessions") {
			sessionsKey = k
			break
		}
	}
	if sessionsKey == "" {
		return v1Data, false, nil
	}
	rawSessions := bytes.TrimSpace(doc[sessionsKey])
	if len(rawSessions) == 0 || string(rawSessions) == "null" {
		return v1Data, false, nil
	}
	var sessions map[string]json.RawMessage
	if err := json.Unmarshal(rawSessions, &sessions); err != nil {
		return nil, false, fmt.Errorf("scrub sessions v1: parse sessions: %w", err)
	}
	changed := false
	for id, rawEntry := range sessions {
		trimmedEntry := bytes.TrimSpace(rawEntry)
		if len(trimmedEntry) == 0 || trimmedEntry[0] != '{' {
			continue
		}
		var entry map[string]json.RawMessage
		if err := json.Unmarshal(trimmedEntry, &entry); err != nil {
			return nil, false, fmt.Errorf("scrub sessions v1: session %q: %w", id, err)
		}
		entryChanged := false
		for rk, rawReq := range entry {
			if !strings.EqualFold(rk, "request") {
				continue
			}
			trimmedReq := bytes.TrimSpace(rawReq)
			if len(trimmedReq) == 0 || trimmedReq[0] != '{' {
				continue
			}
			var reqObj map[string]json.RawMessage
			if err := json.Unmarshal(trimmedReq, &reqObj); err != nil {
				return nil, false, fmt.Errorf("scrub sessions v1: session %q request: %w", id, err)
			}
			reqChanged := false
			for ek, rawEnv := range reqObj {
				if !strings.EqualFold(ek, "env") {
					continue
				}
				trimmedEnv := bytes.TrimSpace(rawEnv)
				if len(trimmedEnv) == 0 || string(trimmedEnv) == "null" {
					continue
				}
				var envMap map[string]json.RawMessage
				if err := json.Unmarshal(trimmedEnv, &envMap); err != nil || len(envMap) > 0 {
					delete(reqObj, ek)
					reqChanged = true
				}
			}
			if reqChanged {
				b, err := json.Marshal(reqObj)
				if err != nil {
					return nil, false, fmt.Errorf("scrub sessions v1: marshal session %q request: %w", id, err)
				}
				entry[rk] = b
				entryChanged = true
			}
		}
		if entryChanged {
			b, err := json.Marshal(entry)
			if err != nil {
				return nil, false, fmt.Errorf("scrub sessions v1: marshal session %q: %w", id, err)
			}
			sessions[id] = b
			changed = true
		}
	}
	if !changed {
		return v1Data, false, nil
	}
	b, err := json.Marshal(sessions)
	if err != nil {
		return nil, false, fmt.Errorf("scrub sessions v1: marshal sessions: %w", err)
	}
	doc[sessionsKey] = b
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, false, fmt.Errorf("scrub sessions v1: marshal document: %w", err)
	}
	return append(out, '\n'), true, nil
}

// scrubLegacyV1FilesOnDisk scrubs plaintext request.env from any leftover
// legacy sessions.json or sessions.json.bak in dir after an earlier upgrade.
func scrubLegacyV1FilesOnDisk(v1Path string) {
	bakPath := v1Path + ".bak"
	shaPath := bakPath + ".sha256"
	if data, err := os.ReadFile(v1Path); err == nil {
		if scrubbed, changed, serr := scrubLegacyV1RequestEnv(data); serr == nil && changed {
			_ = fsutil.Write(v1Path, scrubbed)
		}
	}
	if data, err := os.ReadFile(bakPath); err == nil {
		bakBytes := data
		if scrubbed, changed, serr := scrubLegacyV1RequestEnv(data); serr == nil && changed {
			if fsutil.Write(bakPath, scrubbed) != nil {
				return
			}
			bakBytes = scrubbed
		}
		if shaRaw, serr := os.ReadFile(shaPath); serr == nil {
			sum := sha256.Sum256(bakBytes)
			wantLine := hex.EncodeToString(sum[:]) + "  " + V1Filename + "\n"
			if strings.TrimSpace(string(shaRaw)) != strings.TrimSpace(wantLine) {
				_ = fsutil.Write(shaPath, []byte(wantLine))
			}
		}
	}
}

// Load opens <dir>/sessions.v2.json for nodeID, or performs a one-way
// fail-closed migration from <dir>/sessions.json when sessions.v2.json does not
// exist yet. Clean legacy sessions.json files are left untouched and backed up
// to sessions.json.bak + sessions.json.bak.sha256 before sessions.v2.json is
// written; any legacy v1 or existing v2 file containing plaintext request.env
// entries is atomically scrubbed on load so zero bytes of OpenSession.Env
// remain on disk.
func (s *Store) Load(dir, nodeID string) (*LoadResult, error) {
	s.commitMu.Lock()
	defer s.commitMu.Unlock()

	v2Path := filepath.Join(dir, V2Filename)
	v1Path := filepath.Join(dir, V1Filename)
	res := &LoadResult{}

	data, err := os.ReadFile(v2Path)
	if err == nil {
		f, perr := ParseFileV2(data, nodeID)
		if perr != nil {
			return nil, perr
		}
		if hasRawV2RequestEnv(data) {
			scrubbed, merr := marshalFileV2(nodeID, f.Records, f.Runs)
			if merr != nil {
				return nil, fmt.Errorf("marshal scrubbed sessions.v2.json: %w", merr)
			}
			if werr := s.writeFile(v2Path, scrubbed); werr != nil {
				return nil, fmt.Errorf("rewrite scrubbed sessions.v2.json: %w", werr)
			}
		}
		scrubLegacyV1FilesOnDisk(v1Path)
		s.installLoadedLocked(v2Path, nodeID, f)
		return res, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read %s: %w", v2Path, err)
	}

	// sessions.v2.json does not exist yet: check for legacy sessions.json.
	v1Data, v1Err := os.ReadFile(v1Path)
	if v1Err != nil {
		if errors.Is(v1Err, os.ErrNotExist) {
			s.installLoadedLocked(v2Path, nodeID, &FileV2{
				Version: FormatVersion,
				NodeID:  nodeID,
				Records: map[string]*Record{},
				Runs:    map[string]RunPersist{},
			})
			return res, nil
		}
		return nil, fmt.Errorf("read legacy %s: %w", v1Path, v1Err)
	}

	mig, err := MigrateV1(v1Data, nodeID)
	if err != nil {
		return nil, err
	}

	bakData, scrubbed, err := scrubLegacyV1RequestEnv(v1Data)
	if err != nil {
		return nil, err
	}

	// Preserve backup + SHA-256 digest before writing sessions.v2.json. When
	// the legacy v1 file contained plaintext request.env values, both the
	// backup and legacy sessions.json are atomically scrubbed (0600) so zero
	// bytes of plaintext secrets remain in the state dir.
	sum := sha256.Sum256(bakData)
	shaHex := hex.EncodeToString(sum[:])
	bakPath := v1Path + ".bak"
	shaPath := bakPath + ".sha256"
	if err := fsutil.Write(bakPath, bakData); err != nil {
		return nil, fmt.Errorf("backup legacy sessions.json: %w", err)
	}
	if err := fsutil.Write(shaPath, []byte(strings.TrimSpace(shaHex)+"  "+V1Filename+"\n")); err != nil {
		return nil, fmt.Errorf("write legacy sessions.json sha256: %w", err)
	}
	if scrubbed {
		if err := fsutil.Write(v1Path, bakData); err != nil {
			return nil, fmt.Errorf("scrub legacy sessions.json: %w", err)
		}
	}

	v2Bytes, err := marshalFileV2(nodeID, mig.File.Records, mig.File.Runs)
	if err != nil {
		return nil, fmt.Errorf("marshal sessions.v2.json: %w", err)
	}
	if err := s.writeFile(v2Path, v2Bytes); err != nil {
		return nil, fmt.Errorf("write sessions.v2.json: %w", err)
	}

	s.installLoadedLocked(v2Path, nodeID, &mig.File)
	res.Migrated = true
	res.BackupPath = bakPath
	res.BackupSHA256 = shaHex
	res.LegacyPromotions = mig.LegacyPromotions
	return res, nil
}

func (s *Store) installLoadedLocked(v2Path, nodeID string, f *FileV2) {
	s.recordJSONCache = nil
	s.runJSONCache = nil
	s.cachedExternalGen = 0
	s.marshalBuf.Reset()

	s.mu.Lock()
	defer s.mu.Unlock()
	s.path = v2Path
	s.nodeID = nodeID
	s.records = make(map[string]*Record, len(f.Records))
	for id, rec := range f.Records {
		s.records[id] = rec.Clone()
	}
	s.runs = make(map[string]*Run, len(f.Runs))
	for id, rp := range f.Runs {
		s.runs[id] = &Run{
			store:        s,
			sessionID:    id,
			persist:      rp.Clone(),
			persistToken: s.persistTokenSeq.Add(1),
		}
	}
	s.journalGen = 0
	s.journalWritten = 0
	s.externalUpdateGen = 0
	s.invalidateSortedRecordsLocked()
}
