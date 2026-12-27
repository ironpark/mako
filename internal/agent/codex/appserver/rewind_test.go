package appserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// rewindScript says how the app-server answers each step of a rewind.
type rewindScript struct {
	userAgent     string
	historyMode   string
	turns         int
	beforeTurnErr int    // error code for thread/fork with beforeTurnId; 0 succeeds
	legacyForkID  string // thread id thread/fork without beforeTurnId returns
	rollbackErr   int    // error code for thread/rollback; 0 succeeds
	rollbackID    string // thread id thread/rollback returns
	rollbackPath  string // rollout path thread/rollback returns

	beforeForkEmpty  bool // thread/fork with beforeTurnId returns no thread id
	hangUpBeforeFork bool // the connection drops on thread/fork with beforeTurnId
	anonymousTurns   bool // the turns have no ids
	noTurnsList      bool // a Codex from before thread/turns/list
}

// rewindServer plays a rewindScript and records the calls it saw.
type rewindServer struct {
	rewindScript

	mu       sync.Mutex
	calls    []string
	initSeen InitializeParams
	forks    []ThreadForkParams
}

func (s *rewindServer) record(call string) {
	s.mu.Lock()
	s.calls = append(s.calls, call)
	s.mu.Unlock()
}

func rpcError(id json.RawMessage, code int) map[string]any {
	return map[string]any{"id": id, "error": map[string]any{"code": code, "message": fmt.Sprintf("code %d", code)}}
}

func (s *rewindServer) turnList() []map[string]any {
	turns := make([]map[string]any, s.turns)
	for i := range turns {
		turns[i] = map[string]any{"id": fmt.Sprintf("t%d", i)}
		if s.anonymousTurns {
			turns[i] = map[string]any{"id": ""}
		}
	}
	return turns
}

func (s *rewindServer) handle(req peerRequest) any {
	switch req.Method {
	case "initialize":
		s.record("initialize")
		s.mu.Lock()
		_ = json.Unmarshal(req.Params, &s.initSeen)
		s.mu.Unlock()
		return map[string]any{"id": req.ID, "result": map[string]any{"userAgent": s.userAgent}}
	case "initialized":
		s.record("initialized")
		return nil
	case "thread/read":
		var p ThreadReadParams
		_ = json.Unmarshal(req.Params, &p)
		s.record(fmt.Sprintf("read %s turns=%v", p.ThreadID, p.IncludeTurns))
		thread := map[string]any{"id": p.ThreadID, "historyMode": s.historyMode}
		if p.IncludeTurns {
			thread["turns"] = s.turnList()
		}
		return map[string]any{"id": req.ID, "result": map[string]any{"thread": thread}}
	case "thread/turns/list":
		if s.noTurnsList {
			return rpcError(req.ID, -32601)
		}
		var p threadTurnsListParams
		_ = json.Unmarshal(req.Params, &p)
		if p.SortDirection != "asc" || p.ItemsView != "notLoaded" {
			return rpcError(req.ID, -32602)
		}
		// Two to a page, whatever the limit.
		from, _ := strconv.Atoi(p.Cursor)
		if from == 0 {
			s.record("turns " + p.ThreadID)
		}
		turns := s.turnList()
		to := min(from+2, len(turns))
		result := map[string]any{"data": turns[from:to], "nextCursor": nil}
		if to < len(turns) {
			result["nextCursor"] = strconv.Itoa(to)
		}
		return map[string]any{"id": req.ID, "result": result}
	case "thread/fork":
		var p ThreadForkParams
		_ = json.Unmarshal(req.Params, &p)
		s.mu.Lock()
		s.forks = append(s.forks, p)
		s.mu.Unlock()
		if p.BeforeTurnID != "" {
			s.record("fork@" + p.BeforeTurnID)
			switch {
			case s.hangUpBeforeFork:
				return hangUpReply{}
			case s.beforeTurnErr != 0:
				return rpcError(req.ID, s.beforeTurnErr)
			case s.beforeForkEmpty:
				return map[string]any{"id": req.ID, "result": map[string]any{"thread": map[string]any{"id": ""}}}
			}
			return map[string]any{"id": req.ID, "result": map[string]any{"thread": map[string]any{"id": "before-fork", "path": "/before.jsonl"}}}
		}
		s.record("fork")
		return map[string]any{"id": req.ID, "result": map[string]any{"thread": map[string]any{"id": s.legacyForkID, "path": "/legacy.jsonl"}}}
	case "thread/rollback":
		var p ThreadRollbackParams
		_ = json.Unmarshal(req.Params, &p)
		s.record(fmt.Sprintf("rollback %s %d", p.ThreadID, p.NumTurns))
		if s.rollbackErr != 0 {
			return rpcError(req.ID, s.rollbackErr)
		}
		return map[string]any{"id": req.ID, "result": map[string]any{"thread": map[string]any{"id": s.rollbackID, "path": s.rollbackPath}}}
	}
	return rpcError(req.ID, -32601)
}

func TestRewindThreadStateMachine(t *testing.T) {
	cases := []struct {
		name    string
		server  rewindScript
		oneShot bool   // through rewindThreadOneShot (the stdio path) instead of RewindThread
		ua      string // opts.ServerUserAgent
		index   int
		calls   []string
		want    RewindThreadResult
		wantErr string
		// wantUncertain: the rollback's -32601 and the retry's lost answer
		// both show through the error.
		wantUncertain bool
	}{
		{
			name:   "paginated history forks before the turn",
			server: rewindScript{historyMode: "paginated", turns: 3},
			ua:     "codex-cli/0.150.0",
			index:  1,
			calls:  []string{"read th turns=false", "turns th", "fork@t1"},
			want:   RewindThreadResult{ThreadID: "before-fork", Path: "/before.jsonl"},
		},
		{
			name:   "new codex forks before the turn on legacy history",
			server: rewindScript{historyMode: "legacy", turns: 3},
			ua:     "codex-cli/0.156.0",
			index:  2,
			calls:  []string{"read th turns=false", "turns th", "fork@t2"},
			want:   RewindThreadResult{ThreadID: "before-fork", Path: "/before.jsonl"},
		},
		{
			name:   "a Codex that lists no turns gives them with the thread",
			server: rewindScript{historyMode: "legacy", turns: 3, noTurnsList: true, legacyForkID: "legacy-fork", rollbackID: "rolled"},
			index:  1,
			calls:  []string{"read th turns=false", "read th turns=true", "fork", "rollback legacy-fork 2"},
			want:   RewindThreadResult{ThreadID: "rolled", Path: "/legacy.jsonl"},
		},
		{
			name:    "one-shot takes the server version from initialize",
			server:  rewindScript{userAgent: "codex-cli/0.160.0", historyMode: "legacy", turns: 3},
			oneShot: true,
			index:   1,
			calls:   []string{"initialize", "initialized", "read th turns=false", "turns th", "fork@t1"},
			want:    RewindThreadResult{ThreadID: "before-fork", Path: "/before.jsonl"},
		},
		{
			name:    "one-shot prefers the caller's server version",
			server:  rewindScript{userAgent: "codex-cli/0.160.0", historyMode: "legacy", turns: 3, legacyForkID: "legacy-fork", rollbackID: "rolled"},
			oneShot: true,
			ua:      "codex-cli/0.150.0",
			index:   1,
			calls:   []string{"initialize", "initialized", "read th turns=false", "turns th", "fork", "rollback legacy-fork 2"},
			want:    RewindThreadResult{ThreadID: "rolled", Path: "/legacy.jsonl"},
		},
		{
			name:   "rejected beforeTurnId falls back to fork and rollback",
			server: rewindScript{historyMode: "paginated", turns: 4, beforeTurnErr: -32600, legacyForkID: "legacy-fork", rollbackID: "rolled"},
			index:  1,
			calls:  []string{"read th turns=false", "turns th", "fork@t1", "fork", "rollback legacy-fork 3"},
			want:   RewindThreadResult{ThreadID: "rolled", Path: "/legacy.jsonl"},
		},
		{
			name:    "other beforeTurnId errors are final",
			server:  rewindScript{historyMode: "paginated", turns: 3, beforeTurnErr: -32000},
			index:   1,
			calls:   []string{"read th turns=false", "turns th", "fork@t1"},
			wantErr: "codex rewind: thread/fork: codex app-server rpc error -32000: code -32000",
		},
		{
			name:   "legacy fork and rollback keep the fork's id when rollback omits it",
			server: rewindScript{historyMode: "legacy", turns: 3, legacyForkID: "legacy-fork"},
			index:  1,
			calls:  []string{"read th turns=false", "turns th", "fork", "rollback legacy-fork 2"},
			want:   RewindThreadResult{ThreadID: "legacy-fork", Path: "/legacy.jsonl"},
		},
		{
			name:   "missing rollback retries with beforeTurnId",
			server: rewindScript{historyMode: "legacy", turns: 3, legacyForkID: "legacy-fork", rollbackErr: -32601},
			index:  1,
			calls:  []string{"read th turns=false", "turns th", "fork", "rollback legacy-fork 2", "fork@t1"},
			want:   RewindThreadResult{ThreadID: "before-fork", Path: "/before.jsonl"},
		},
		{
			name:    "missing rollback with a failing retry reports both",
			server:  rewindScript{historyMode: "legacy", turns: 3, legacyForkID: "legacy-fork", rollbackErr: -32601, beforeTurnErr: -32600},
			index:   1,
			calls:   []string{"read th turns=false", "turns th", "fork", "rollback legacy-fork 2", "fork@t1"},
			wantErr: "codex rewind: thread/rollback: codex app-server rpc error -32601: code -32601; retry thread/fork with beforeTurnId: codex app-server rpc error -32600: code -32600",
		},
		{
			name:    "missing rollback with a retry returning no thread id",
			server:  rewindScript{historyMode: "legacy", turns: 3, legacyForkID: "legacy-fork", rollbackErr: -32601, beforeForkEmpty: true},
			index:   1,
			calls:   []string{"read th turns=false", "turns th", "fork", "rollback legacy-fork 2", "fork@t1"},
			wantErr: "codex rewind: thread/rollback: codex app-server rpc error -32601: code -32601; retry thread/fork with beforeTurnId: returned empty thread id",
		},
		{
			name:          "a drop during the retry leaves the fork uncertain",
			server:        rewindScript{historyMode: "legacy", turns: 3, legacyForkID: "legacy-fork", rollbackErr: -32601, hangUpBeforeFork: true},
			index:         1,
			calls:         []string{"read th turns=false", "turns th", "fork", "rollback legacy-fork 2", "fork@t1"},
			wantUncertain: true,
		},
		{
			name:    "beforeTurnId fork without a thread id",
			server:  rewindScript{historyMode: "paginated", turns: 3, beforeForkEmpty: true},
			index:   1,
			calls:   []string{"read th turns=false", "turns th", "fork@t1"},
			wantErr: "codex rewind: thread/fork returned empty thread id",
		},
		{
			name:   "turns without ids skip beforeTurnId",
			server: rewindScript{historyMode: "paginated", turns: 3, anonymousTurns: true, legacyForkID: "legacy-fork", rollbackID: "rolled", rollbackPath: "/rolled.jsonl"},
			ua:     "codex-cli/0.160.0",
			index:  1,
			calls:  []string{"read th turns=false", "turns th", "fork", "rollback legacy-fork 2"},
			want:   RewindThreadResult{ThreadID: "rolled", Path: "/rolled.jsonl"},
		},
		{
			name:    "turns without ids do not retry a missing rollback",
			server:  rewindScript{historyMode: "legacy", turns: 3, anonymousTurns: true, legacyForkID: "legacy-fork", rollbackErr: -32601},
			index:   1,
			calls:   []string{"read th turns=false", "turns th", "fork", "rollback legacy-fork 2"},
			wantErr: "codex rewind: thread/rollback: codex app-server rpc error -32601: code -32601",
		},
		{
			name:    "turn index past the end",
			server:  rewindScript{historyMode: "legacy", turns: 1},
			index:   1,
			calls:   []string{"read th turns=false", "turns th"},
			wantErr: "codex rewind: turn index 1 out of range (1 turns)",
		},
		{
			name:    "fork without a thread id",
			server:  rewindScript{historyMode: "legacy", turns: 2},
			index:   1,
			calls:   []string{"read th turns=false", "turns th", "fork"},
			wantErr: "codex rewind: thread/fork returned empty thread id",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			forEachTransport(t, func(t *testing.T, c *AppServerClient, p *testPeer) {
				srv := &rewindServer{rewindScript: tc.server}
				go p.serve(srv.handle)

				opts := RewindThreadOptions{
					ThreadID: "th", UserTurnIndex: tc.index, ServerUserAgent: tc.ua,
					Cwd: "/work", Model: "m", ApprovalPolicy: "never", Sandbox: "read-only",
				}
				var got RewindThreadResult
				var err error
				if tc.oneShot {
					got, err = rewindThreadOneShot(t.Context(), c, opts)
				} else {
					got, err = c.RewindThread(t.Context(), opts)
				}

				switch {
				case tc.wantUncertain:
					if !errors.Is(err, ErrResponseUncertain) || !IsMethodNotFound(err) {
						t.Fatalf("err = %v, want uncertain and method-not-found", err)
					}
				case tc.wantErr != "":
					if err == nil || err.Error() != tc.wantErr {
						t.Fatalf("err = %v, want %q", err, tc.wantErr)
					}
				case err != nil || got != tc.want:
					t.Fatalf("got %+v, %v; want %+v", got, err, tc.want)
				}

				srv.mu.Lock()
				defer srv.mu.Unlock()
				if !slices.Equal(srv.calls, tc.calls) {
					t.Fatalf("calls = %q, want %q", srv.calls, tc.calls)
				}
				for _, f := range srv.forks {
					if f.ThreadID != "th" || f.Cwd != "/work" || f.Model != "m" || f.ApprovalPolicy != "never" ||
						f.Sandbox != "read-only" || !f.ExcludeTurns || !f.PersistExtendedHistory {
						t.Fatalf("fork params = %+v", f)
					}
				}
				if tc.oneShot {
					init := srv.initSeen
					if init.ClientInfo != (ClientInfo{Name: NonOriginatingClientName, Title: NonOriginatingClientTitle, Version: NonOriginatingClientVersion}) ||
						init.Capabilities == nil || !init.Capabilities.ExperimentalAPI {
						t.Fatalf("initialize params = %+v", init)
					}
				}
			})
		})
	}
}

func TestRewindThreadStdioRejectsBadCommands(t *testing.T) {
	opts := RewindThreadOptions{ThreadID: "th", UserTurnIndex: 1}
	if _, err := RewindThreadStdio(t.Context(), "", nil, opts, nil); err == nil || err.Error() != "codex rewind: empty program" {
		t.Fatalf("empty program: %v", err)
	}
	errWrap := errors.New("no sandbox")
	if _, err := RewindThreadStdio(t.Context(), "codex", nil, opts, func([]string) ([]string, error) { return nil, errWrap }); !errors.Is(err, errWrap) {
		t.Fatalf("failing wrap: %v", err)
	}
	if _, err := RewindThreadStdio(t.Context(), "codex", nil, opts, func([]string) ([]string, error) { return nil, nil }); err == nil || err.Error() != "codex app-server: empty command" {
		t.Fatalf("wrap to nothing: %v", err)
	}
}

func TestRewindThreadRejectsBadOptionsBeforeAnyRPC(t *testing.T) {
	cases := []struct {
		opts      RewindThreadOptions
		zeroTurns bool
		wantErr   string
	}{
		{opts: RewindThreadOptions{ThreadID: "th"}, zeroTurns: true},
		{opts: RewindThreadOptions{UserTurnIndex: 1}, wantErr: "codex rewind: missing thread id"},
		{opts: RewindThreadOptions{ThreadID: "th", UserTurnIndex: -1}, wantErr: "codex rewind: invalid turn index -1"},
	}
	for _, tc := range cases {
		// No server answers: any RPC would hang the live path, and the
		// program does not exist for the stdio path.
		c, _ := connectStdio(t)
		live, liveErr := c.RewindThread(t.Context(), tc.opts)
		stdio, stdioErr := RewindThreadStdio(t.Context(), "/nonexistent/codex", nil, tc.opts, nil)
		for _, r := range []struct {
			res RewindThreadResult
			err error
		}{{live, liveErr}, {stdio, stdioErr}} {
			if tc.wantErr != "" {
				if r.err == nil || !strings.Contains(r.err.Error(), tc.wantErr) {
					t.Fatalf("%+v: err = %v, want %q", tc.opts, r.err, tc.wantErr)
				}
				continue
			}
			if r.err != nil || r.res != (RewindThreadResult{ZeroTurns: tc.zeroTurns}) {
				t.Fatalf("%+v: got %+v, %v", tc.opts, r.res, r.err)
			}
		}
	}
}
