package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	omprpc "github.com/can1357/oh-my-pi/sdk/go/omp-rpc"

	"github.com/ironpark/mako/internal/wire/ompview"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type ompRPCWorkState struct {
	mu            sync.Mutex
	status        ompview.WorkStatus
	seenGoalEvent bool
	goalEventSeq  uint64
	editMu        sync.Mutex
}

func (w *ompRPCWorkState) markChangedLocked() {
	w.status.Revision = max(w.status.Revision+1, uint64(time.Now().UnixNano()))
}

func (w *ompRPCWorkState) changed() {
	w.mu.Lock()
	w.markChangedLocked()
	w.mu.Unlock()
}

func (w *ompRPCWorkState) readStatus() ompview.WorkStatus {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.status.Revision == 0 {
		w.markChangedLocked()
	}
	return w.status
}

func (b *ompRPCBridge) ompWorkEvent(frame omprpc.RpcServerFrame) {
	w := &b.workUI
	switch ev := frame.Value.(type) {
	case omprpc.GoalUpdatedEvent:
		w.mu.Lock()
		w.markChangedLocked()
		w.seenGoalEvent = true
		w.goalEventSeq++
		b.projectOMPWorkGoal(ev.Goal)
		w.mu.Unlock()
	case omprpc.ConfigUpdateEvent, omprpc.TodoReminderEvent, omprpc.TodoAutoClearEvent, omprpc.SessionSettledEvent:
		w.changed()
	case omprpc.ToolExecutionEndEvent:
		if ev.ToolName == "todo" {
			w.changed()
		}
	case omprpc.AutoCompactionStartEvent, omprpc.ManualCompactionStartEvent:
		w.mu.Lock()
		w.status.Compacting = true
		w.mu.Unlock()
	case omprpc.AutoCompactionEndEvent, omprpc.ManualCompactionEndEvent:
		w.mu.Lock()
		w.status.Compacting = false
		w.markChangedLocked()
		w.mu.Unlock()
		b.requestRefresh(false)
	case omprpc.AutoRetryStartEvent:
		w.mu.Lock()
		w.status.Retry = &ompview.WorkRetry{Attempt: ev.Attempt, MaxAttempts: ev.MaxAttempts}
		w.mu.Unlock()
	case omprpc.AutoRetryEndEvent:
		w.mu.Lock()
		w.status.Retry = nil
		w.mu.Unlock()
	}
}

func (b *ompRPCBridge) reportOMPWorkGoal(state *omprpc.GoalModeState) {
	w := &b.workUI
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.seenGoalEvent {
		var goal *omprpc.Goal
		if state != nil {
			goal = &state.Goal
		}
		b.projectOMPWorkGoal(goal)
	}
}

func (b *ompRPCBridge) projectOMPWorkGoal(goal *omprpc.Goal) {
	if goal == nil {
		b.session.ReportBridgeGoal(nil)
		return
	}
	switch goal.Status {
	case omprpc.GoalStatusActive, omprpc.GoalStatusPaused, omprpc.GoalStatusBudgetLimited:
		canPause := goal.Status != omprpc.GoalStatusBudgetLimited && !strings.EqualFold(string(goal.Status), "budget-limited")
		b.session.ReportBridgeGoal(&protocol.GoalStatus{
			Source: "omp", Status: protocol.GoalActive, Text: goal.Objective,
			ProviderStatus: string(goal.Status), SourceSessionId: b.sessionID,
			SourceRevision: goal.ID,
			CanPause:       canPause,
			CanDrop:        true,
		})
	default:
		b.session.ReportBridgeGoal(nil)
	}
}

func (b *ompRPCBridge) ompWorkSnapshot(ctx context.Context) (ompview.WorkSnapshot, error) {
	revision := b.workUI.readStatus().Revision
	raw, err := b.Call(ctx, "get_state", nil, 0)
	if err != nil {
		return ompview.WorkSnapshot{}, err
	}
	var state struct {
		SessionID      string                `json:"sessionId"`
		SessionFile    string                `json:"sessionFile"`
		Goal           *omprpc.GoalModeState `json:"goal"`
		Todos          []omprpc.TodoPhase    `json:"todoPhases"`
		AutoCompaction bool                  `json:"autoCompactionEnabled"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		return ompview.WorkSnapshot{}, err
	}
	if state.SessionID != b.sessionID || state.SessionFile != b.sessionFile {
		return ompview.WorkSnapshot{}, errors.New("OMP changed conversations")
	}
	out := ompview.WorkSnapshot{Revision: revision, Todos: state.Todos, AutoCompaction: state.AutoCompaction}
	if state.Goal != nil {
		out.Goal = &state.Goal.Goal
	}
	return out, nil
}

func (b *ompRPCBridge) ompWorkAction(ctx context.Context, op string, input json.RawMessage) (any, error) {
	w := &b.workUI
	switch op {
	case "state":
		return b.ompWorkSnapshot(ctx)
	case "status":
		return w.readStatus(), nil
	case "create_goal":
		var p ompview.WorkGoalCreate
		if err := json.Unmarshal(input, &p); err != nil {
			return nil, err
		}
		p.Objective = strings.TrimSpace(p.Objective)
		if p.Objective == "" {
			return nil, errors.New("goal objective cannot be empty")
		}
		if p.TokenBudget != nil && (*p.TokenBudget <= 0 || *p.TokenBudget > 1<<53-1) {
			return nil, errors.New("goal token budget must be a positive safe integer")
		}
		return struct{}{}, b.ompWorkGoal(ctx, omprpc.GoalCommand{
			Op: omprpc.GoalOpCreate, Objective: &p.Objective, TokenBudget: p.TokenBudget,
		}, "")
	case "pause_goal", "resume_goal", "drop_goal":
		var p ompview.WorkGoalTarget
		if err := json.Unmarshal(input, &p); err != nil {
			return nil, err
		}
		if p.ID == "" {
			return nil, errors.New("goal ID is required")
		}
		native := omprpc.GoalOpDrop
		switch op {
		case "pause_goal":
			native = omprpc.GoalOpPause
		case "resume_goal":
			native = omprpc.GoalOpResume
		}
		return struct{}{}, b.ompWorkGoal(ctx, omprpc.GoalCommand{Op: native}, p.ID)
	case "add_todo", "remove_todo", "set_todo_status":
		var p ompview.WorkTodoStatus
		if err := json.Unmarshal(input, &p); err != nil {
			return nil, err
		}
		if op == "add_todo" {
			p.Phase, p.Content = strings.TrimSpace(p.Phase), strings.TrimSpace(p.Content)
		}
		if strings.TrimSpace(p.Phase) == "" || strings.TrimSpace(p.Content) == "" {
			return nil, errors.New("todo phase and task are required")
		}
		if op == "set_todo_status" && p.Status == "" {
			return nil, errors.New("todo status is required")
		}
		return struct{}{}, b.ompWorkTodo(ctx, op, p)
	case "compact":
		var p ompview.WorkCompact
		if err := json.Unmarshal(input, &p); err != nil {
			return nil, err
		}
		native := omprpc.CompactCommand{}
		if instructions := strings.TrimSpace(p.Instructions); instructions != "" {
			native.CustomInstructions = &instructions
		}
		_, err := b.Call(ctx, "compact", native, 175*time.Second)
		return struct{}{}, err
	case "set_auto_compaction", "set_auto_retry":
		var p ompview.WorkToggle
		if err := json.Unmarshal(input, &p); err != nil {
			return nil, err
		}
		if p.Enabled == nil {
			return nil, errors.New("enabled is required")
		}
		w.editMu.Lock()
		defer w.editMu.Unlock()
		if op == "set_auto_compaction" {
			if err := b.commands.SetAutoCompaction(ctx, omprpc.SetAutoCompactionCommand{Enabled: *p.Enabled}); err != nil {
				return nil, err
			}
			w.changed()
		} else {
			if err := b.commands.SetAutoRetry(ctx, omprpc.SetAutoRetryCommand{Enabled: *p.Enabled}); err != nil {
				return nil, err
			}
			w.mu.Lock()
			w.status.AutoRetry = p.Enabled
			w.mu.Unlock()
		}
		return struct{}{}, nil
	case "abort_retry":
		return struct{}{}, b.commands.AbortRetry(ctx)
	case "set_cache_warming":
		var p ompview.WorkCacheMode
		if err := json.Unmarshal(input, &p); err != nil {
			return nil, err
		}
		if p.Mode == "" {
			return nil, errors.New("cache warming mode is required")
		}
		w.editMu.Lock()
		defer w.editMu.Unlock()
		mode, err := b.commands.SetCacheWarming(ctx, omprpc.SetCacheWarmingCommand{Mode: p.Mode})
		if err != nil {
			return nil, err
		}
		w.mu.Lock()
		w.status.CacheMode = mode
		w.mu.Unlock()
		return struct{}{}, nil
	default:
		return nil, fmt.Errorf("unknown OMP work action %q", op)
	}
}

func (b *ompRPCBridge) ompWorkGoal(ctx context.Context, command omprpc.GoalCommand, id string) error {
	w := &b.workUI
	w.editMu.Lock()
	defer w.editMu.Unlock()
	if id != "" {
		current, err := b.commands.Goal(ctx, omprpc.GoalCommand{Op: omprpc.GoalOpGet})
		if err != nil {
			return err
		}
		if current.Goal == nil || current.Goal.ID != id {
			return errors.New("the goal changed; review the current goal and try again")
		}
	}
	w.mu.Lock()
	beforeSeq := w.goalEventSeq
	w.mu.Unlock()
	res, err := b.commands.Goal(ctx, command)
	if err != nil {
		return err
	}
	w.mu.Lock()
	w.markChangedLocked()
	w.seenGoalEvent = true
	if w.goalEventSeq == beforeSeq {
		b.projectOMPWorkGoal(res.Goal)
	}
	w.mu.Unlock()
	return nil
}

func (b *ompRPCBridge) ompWorkTodo(ctx context.Context, op string, p ompview.WorkTodoStatus) error {
	w := &b.workUI
	w.editMu.Lock()
	defer w.editMu.Unlock()
	state, err := b.ompWorkSnapshot(ctx)
	if err != nil {
		return err
	}
	phases := state.Todos
	phase := slices.IndexFunc(phases, func(v omprpc.TodoPhase) bool { return v.Name == p.Phase })
	if phase >= 0 && slices.ContainsFunc(phases[phase+1:], func(v omprpc.TodoPhase) bool { return v.Name == p.Phase }) {
		return errors.New("todo phase name is ambiguous")
	}
	if phase < 0 {
		if op != "add_todo" {
			return errors.New("todo phase no longer exists")
		}
		phase = len(phases)
		phases = append(phases, omprpc.TodoPhase{Name: p.Phase})
	}
	tasks := phases[phase].Tasks
	task := slices.IndexFunc(tasks, func(v omprpc.TodoItem) bool { return v.Content == p.Content })
	switch {
	case op == "add_todo":
		if task >= 0 {
			return errors.New("todo task already exists in this phase")
		}
		phases[phase].Tasks = append(tasks, omprpc.TodoItem{Content: p.Content, Status: omprpc.TodoStatusPending})
	case task < 0:
		return errors.New("todo task no longer exists")
	case slices.ContainsFunc(tasks[task+1:], func(v omprpc.TodoItem) bool { return v.Content == p.Content }):
		return errors.New("todo task name is ambiguous")
	case op == "remove_todo":
		if len(tasks) == 1 {
			phases = slices.Delete(phases, phase, phase+1)
		} else {
			phases[phase].Tasks = slices.Delete(tasks, task, task+1)
		}
	case tasks[task].Status == p.Status:
		return nil
	default:
		tasks[task].Status = p.Status
	}
	if _, err := b.commands.SetTodos(ctx, omprpc.SetTodosCommand{Phases: phases}); err != nil {
		return err
	}
	w.changed()
	return nil
}
