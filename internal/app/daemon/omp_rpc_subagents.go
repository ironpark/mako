package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	omprpc "github.com/can1357/oh-my-pi/sdk/go/omp-rpc"

	"github.com/ironpark/mako/internal/agent"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/wire/ompview"
)

// OMP retains up to 256 completed transcript references in the RPC process.
const ompSubagentArchiveLimit = 256

type ompRPCSubagentsState struct {
	initMu sync.Mutex
	ready  bool

	mu       sync.Mutex
	rows     map[string]ompRPCSubagent
	archives []string
}

type ompRPCSubagent struct {
	view     ompview.Subagent
	file     string
	index    int64
	archived bool
}

type ompRPCSubagentProgress struct {
	ID          string
	Status      ompview.SubagentStatus
	Description string
	ToolCalls   int32
	Tool        string
	Intent      string
	Args        string
	Stage       string
	LastIntent  string
}

func (b *ompRPCBridge) subscribeOMPSubagents() {
	_ = b.loadOMPSubagents(b.ctx)
}

func (b *ompRPCBridge) loadOMPSubagents(ctx context.Context) error {
	s := &b.subagents
	s.initMu.Lock()
	defer s.initMu.Unlock()
	if s.ready {
		return nil
	}
	if _, err := b.commands.SetSubagentSubscription(ctx, omprpc.SetSubagentSubscriptionCommand{
		Level: omprpc.SubagentSubscriptionLevelProgress,
	}); err != nil {
		return err
	}
	rows, err := b.commands.GetSubagents(ctx)
	if err != nil {
		return err
	}
	slices.SortStableFunc(rows, func(a, b omprpc.SubagentSnapshot) int {
		return cmp.Compare(a.LastUpdate, b.LastUpdate)
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	var seen map[string]struct{}
	var liveArchived []ompRPCSubagent
	if len(s.rows) > 0 {
		seen = make(map[string]struct{}, len(s.rows))
		for id := range s.rows {
			seen[id] = struct{}{}
		}
		for _, id := range s.archives {
			liveArchived = append(liveArchived, s.rows[id])
		}
	}
	for _, snapshot := range rows {
		if _, ok := seen[snapshot.ID]; ok {
			continue // forwarded events are authoritative once observed
		}
		row := s.row(snapshot.ID, ompRPCValue(snapshot.SessionFile), snapshot.Agent, snapshot.Index)
		row.view.Description = truncateUTF8(cmp.Or(ompRPCValue(snapshot.Description), ompRPCValue(snapshot.Assignment), ompRPCValue(snapshot.Task)), 1024)
		if p, ok := ompRPCDecodeSubagentProgress(snapshot.Progress); ok {
			row.progress(p)
		}
		if snapshot.Status != "" {
			row.view.Status = ompview.SubagentStatus(snapshot.Status)
		}
		s.commit(row)
	}
	for _, row := range liveArchived {
		s.commit(row)
	}
	s.ready = true
	return nil
}

func (s *ompRPCSubagentsState) row(id, file, kind string, index int64) ompRPCSubagent {
	row := s.rows[id]
	if row.view.Run == "" || file != "" && row.file != "" && row.file != file {
		row = ompRPCSubagent{view: ompview.Subagent{SubagentRef: ompview.SubagentRef{ID: id, Run: conversationUUID()}}}
	}
	row.file = cmp.Or(file, row.file)
	row.index, row.view.Kind, row.view.Transcript = index, kind, row.file != ""
	return row
}

// commit stores row while maintaining the invariant: row.archived ⇔ id ∈ s.archives.
func (s *ompRPCSubagentsState) commit(row ompRPCSubagent) {
	if s.rows == nil {
		s.rows = make(map[string]ompRPCSubagent)
	}
	id := row.view.ID
	s.archives = slices.DeleteFunc(s.archives, func(archived string) bool { return archived == id })
	row.archived = !row.view.Status.Active()
	if row.archived {
		row.view.Tool, row.view.Detail = "", ""
		for len(s.archives) >= ompSubagentArchiveLimit {
			delete(s.rows, s.archives[0])
			s.archives = slices.Delete(s.archives, 0, 1)
		}
		s.archives = append(s.archives, id)
	}
	s.rows[id] = row
}

func (b *ompRPCBridge) ompSubagentsEvent(frame omprpc.RpcServerFrame) {
	s := &b.subagents
	switch e := frame.Value.(type) {
	case omprpc.SubagentLifecycleEvent:
		p := e.Payload
		s.mu.Lock()
		defer s.mu.Unlock()
		file := ompRPCValue(p.SessionFile)
		row := s.row(p.ID, file, p.Agent, p.Index)
		if p.Status == omprpc.SubagentLifecycleStatusStarted && row.archived && file == "" {
			row = ompRPCSubagent{
				view: ompview.Subagent{
					SubagentRef: ompview.SubagentRef{ID: p.ID, Run: conversationUUID()},
					Kind:        p.Agent,
				},
				index: p.Index,
			}
		}
		row.view.Description = truncateUTF8(cmp.Or(ompRPCValue(p.Description), row.view.Description), 1024)
		if p.Status == omprpc.SubagentLifecycleStatusStarted {
			row.view.Status = ompview.SubagentRunning
			row.view.ToolCalls, row.view.Tool, row.view.Detail = 0, "", ""
		} else {
			row.view.Status = ompview.SubagentStatus(p.Status)
		}
		s.commit(row)
	case omprpc.SubagentProgressEvent:
		p := e.Payload
		progress, ok := ompRPCDecodeSubagentProgress(p.Progress)
		if !ok {
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		row := s.row(progress.ID, ompRPCValue(p.SessionFile), p.Agent, p.Index)
		if row.archived {
			return
		}
		row.view.Description = truncateUTF8(cmp.Or(progress.Description, row.view.Description, ompRPCValue(p.Assignment), p.Task), 1024)
		row.progress(progress)
		s.commit(row)
	}
}

func ompRPCDecodeSubagentProgress(fields map[string]json.RawMessage) (ompRPCSubagentProgress, bool) {
	p := ompRPCSubagentProgress{
		ID:          ompSubagentField[string](fields, "id"),
		Status:      ompSubagentField[ompview.SubagentStatus](fields, "status"),
		Description: ompSubagentField[string](fields, "description"),
		ToolCalls:   ompSubagentField[int32](fields, "toolCount"),
		Tool:        ompSubagentField[string](fields, "currentTool"),
		Intent:      ompSubagentField[string](fields, "currentToolIntent"),
		Args:        ompSubagentField[string](fields, "currentToolArgs"),
		Stage:       ompSubagentField[string](fields, "stage"),
		LastIntent:  ompSubagentField[string](fields, "lastIntent"),
	}
	return p, p.ID != "" && p.Status != ""
}

func ompSubagentField[T any](fields map[string]json.RawMessage, key string) (value T) {
	if raw := fields[key]; raw != nil {
		_ = json.Unmarshal(raw, &value)
	}
	return value
}

func (a *ompRPCSubagent) progress(p ompRPCSubagentProgress) {
	a.view.Status, a.view.ToolCalls, a.view.Tool = p.Status, p.ToolCalls, p.Tool
	if p.Tool != "" {
		a.view.Detail = truncateUTF8(cmp.Or(p.Intent, p.Args), 1024)
	} else {
		a.view.Detail = truncateUTF8(cmp.Or(p.Stage, p.LastIntent), 1024)
	}
}

func (s *ompRPCSubagentsState) list() []ompview.Subagent {
	s.mu.Lock()
	defer s.mu.Unlock()
	active := make([]ompRPCSubagent, 0, len(s.rows)-len(s.archives))
	for _, row := range s.rows {
		if !row.archived {
			active = append(active, row)
		}
	}
	slices.SortFunc(active, func(a, b ompRPCSubagent) int {
		if n := cmp.Compare(a.index, b.index); n != 0 {
			return n
		}
		return cmp.Compare(a.view.ID, b.view.ID)
	})
	rows := make([]ompview.Subagent, 0, len(active)+len(s.archives))
	for _, row := range active {
		rows = append(rows, row.view)
	}
	for i := len(s.archives) - 1; i >= 0; i-- {
		rows = append(rows, s.rows[s.archives[i]].view)
	}
	return rows
}

func (s *ompRPCSubagentsState) owned(ref ompview.SubagentRef) (ompRPCSubagent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row, ok := s.rows[ref.ID]
	if !ok || ref.Run == "" || ref.Run != row.view.Run {
		return ompRPCSubagent{}, errors.New("subagent does not belong to this OMP session")
	}
	return row, nil
}

func (b *ompRPCBridge) ompSubagentsAction(ctx context.Context, op string, input json.RawMessage) (any, error) {
	switch op {
	case "list":
		if err := b.loadOMPSubagents(ctx); err != nil {
			return nil, err
		}
		return b.subagents.list(), nil
	case "messages":
		var req ompview.SubagentMessagesRequest
		if err := json.Unmarshal(input, &req); err != nil {
			return nil, err
		}
		if req.FromByte < 0 || req.FromByte > 1<<53-1 {
			return nil, errors.New("invalid subagent transcript offset")
		}
		row, err := b.subagents.owned(req.SubagentRef)
		if err != nil {
			return nil, err
		}
		return b.ompSubagentMessages(ctx, row, req.FromByte)
	case "steer":
		var req ompview.SubagentSteerRequest
		if err := json.Unmarshal(input, &req); err != nil {
			return nil, err
		}
		row, err := b.subagents.owned(req.SubagentRef)
		if err != nil {
			return nil, err
		}
		if !row.view.Status.Active() {
			return nil, errors.New("the subagent is no longer running")
		}
		if strings.TrimSpace(req.Message) == "" {
			return nil, errors.New("enter a message to steer the subagent")
		}
		return struct{}{}, b.commands.SteerSubagent(ctx, omprpc.SteerSubagentCommand{SubagentID: req.ID, Message: req.Message})
	case "cancel":
		var ref ompview.SubagentRef
		if err := json.Unmarshal(input, &ref); err != nil {
			return nil, err
		}
		row, err := b.subagents.owned(ref)
		if err != nil {
			return nil, err
		}
		if !row.view.Status.Active() {
			return ompview.SubagentCancelResult{}, nil
		}
		cancelled, err := b.commands.CancelSubagent(ctx, omprpc.CancelSubagentCommand{SubagentID: ref.ID})
		return ompview.SubagentCancelResult{Cancelled: cancelled}, err
	default:
		return nil, fmt.Errorf("unknown OMP subagent action %q", op)
	}
}

func (b *ompRPCBridge) ompSubagentMessages(ctx context.Context, row ompRPCSubagent, from int64) (ompview.SubagentMessages, error) {
	if row.file == "" {
		return ompview.SubagentMessages{}, errors.New("the subagent has no transcript yet")
	}
	// Pin the file to the session-owned reference, not whichever run happens to
	// own the same native id when the RPC executes. OMP also verifies this file.
	params := omprpc.GetSubagentMessagesCommand{SessionFile: &row.file, FromByte: &from}
	raw, err := b.Call(ctx, "get_subagent_messages", params, 0)
	if err != nil {
		return ompview.SubagentMessages{}, err
	}
	// The SDK decodes a second copy of each message as well as the raw entries.
	// The native transcript decoder already knows the raw entry format.
	var result struct {
		File    string            `json:"sessionFile"`
		From    int64             `json:"fromByte"`
		Next    int64             `json:"nextByte"`
		Reset   bool              `json:"reset"`
		Entries []json.RawMessage `json:"entries"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return ompview.SubagentMessages{}, err
	}
	if result.Reset {
		from = 0
	}
	if result.File != row.file || result.From != from || result.Next < from {
		return ompview.SubagentMessages{}, errors.New("OMP returned a mismatched subagent transcript")
	}
	logs, ok := agentreg.As[agent.Logs]("omp")
	if !ok {
		return ompview.SubagentMessages{}, errors.New("OMP transcript decoder unavailable")
	}
	decoder := logs.NewDecoder()
	out := ompview.SubagentMessages{NextByte: result.Next, Reset: result.Reset}
	for _, entry := range result.Entries {
		for _, msg := range decoder.Line(entry) {
			for _, text := range []*string{&msg.Text, &msg.Result} {
				if len(*text) > 128<<10 {
					*text = truncateUTF8(*text, 128<<10) + "\n…"
				}
			}
			out.Messages = append(out.Messages, msg)
		}
	}
	return out, nil
}
