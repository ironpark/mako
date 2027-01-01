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

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
	"github.com/ironpark/mako/internal/wire/uiblock/agentstore"
)

// The tools an agent shows UI in the window with (docs/agent-mcp.md), the
// plan's ui.show, ui.update and ui.close, named as the server's others
// are. A block's tree is a plugin's render result, read the same way; it
// is the session's own, agent:<session>/<id>, and closes with it. The
// user's actions on it come back to the agent as messages of the window's
// (agentUIEvent). Where a block goes is the daemon's alone, in memory
// (internal/uiblock/agentstore): by default the right panel's last tab; elsewhere
// only as the user allows, as for a layout change, and never written into
// the workspace.

const (
	toolShowUI   = "show_ui"
	toolUpdateUI = "update_ui"
	toolCloseUI  = "close_ui"
)

type showUIArgs struct {
	ID    string         `json:"id,omitempty" jsonschema:"The block's ID among yours: letters, digits, _ and -, at most 32. Left out, the next free ui-N."`
	Title string         `json:"title,omitempty" jsonschema:"The block's title, over it in its frame."`
	Tree  map[string]any `json:"tree" jsonschema:"The block's tree, as a plugin's render returns one (docs/plugins.md): {kind, key, text, tone, ..., onTap: [name, ...args], children: [...]}."`
	Place *placeArg      `json:"place,omitempty" jsonschema:"Where to put it other than the right panel, as the user allows: a row, column or stack of the layout document (get_layout)."`
}

// placeArg is where show_ui is asked to put a block.
type placeArg struct {
	Document string  `json:"document,omitempty" jsonschema:"The layout document's name; default when left out."`
	Parent   string  `json:"parent" jsonschema:"The id of the row, column or stack the block goes in."`
	Index    *int    `json:"index,omitempty" jsonschema:"Where among its children; the end when left out."`
	Size     float64 `json:"size,omitempty" jsonschema:"The block's size in px along its parent; none in a stack."`
}

// place is p as the store keeps it: index -1 for the end.
func (p placeArg) place() agentstore.Place {
	out := agentstore.Place{Document: p.Document, Parent: p.Parent, Index: -1, Size: p.Size}
	if p.Index != nil && *p.Index >= 0 {
		out.Index = *p.Index
	}
	return out
}

type showUIResult struct {
	Block      string `json:"block"`
	ID         string `json:"id"`
	Placed     string `json:"placed"`
	Status     string `json:"status,omitempty"`
	ApprovalID string `json:"approval_id,omitempty"`
	Note       string `json:"note,omitempty"`
}

type updateUIArgs struct {
	ID    string         `json:"id" jsonschema:"The block's ID, as show_ui returned it."`
	Title *string        `json:"title,omitempty" jsonschema:"A new title; kept when left out."`
	Tree  map[string]any `json:"tree" jsonschema:"The block's whole new tree; the window gets the changes."`
}

type closeUIArgs struct {
	ID string `json:"id" jsonschema:"The block's ID, as show_ui returned it."`
}

type uiResult struct {
	Block string `json:"block"`
}

// placedRight is where a block goes by default.
const placedRight = "right panel"

func (d *Daemon) mcpShowUI(ctx context.Context, peer *agentPeer, in showUIArgs) (showUIResult, error) {
	s, err := d.projectCaller(peer)
	if err != nil {
		return showUIResult{}, err
	}
	tree, err := treeArg(in.Tree)
	if err != nil {
		return showUIResult{}, err
	}
	info := s.Info()
	id, err := d.agentUI.Show(s.ID(), cmpOr(info.GetName(), info.GetAgent()), in.ID, in.Title, tree)
	if err != nil {
		return showUIResult{}, err
	}
	d.closeUIWith(s)
	out := showUIResult{Block: agentstore.Name(s.ID(), id), ID: id, Placed: placedRight}
	if in.Place != nil && in.Place.Parent != "" {
		pendingID, err := d.placeAgentBlock(ctx, s, id, in.Place.place())
		switch {
		case err != nil:
			out.Note = fmt.Sprintf("It stays in the right panel: %v", err)
		case pendingID != "":
			out.Status = "pending_approval"
			out.ApprovalID = pendingID
			out.Note = fmt.Sprintf("Waiting for user approval to move into %s; shown in the right panel meanwhile.", in.Place.Parent)
		default:
			out.Placed = in.Place.Parent
		}
	}
	return out, nil
}

func (d *Daemon) mcpUpdateUI(peer *agentPeer, in updateUIArgs) (uiResult, error) {
	s, err := d.projectCaller(peer)
	if err != nil {
		return uiResult{}, err
	}
	tree, err := treeArg(in.Tree)
	if err != nil {
		return uiResult{}, err
	}
	if err := d.agentUI.Update(s.ID(), in.ID, in.Title, tree); err != nil {
		return uiResult{}, err
	}
	return uiResult{Block: agentstore.Name(s.ID(), in.ID)}, nil
}

func (d *Daemon) mcpCloseUI(peer *agentPeer, in closeUIArgs) (uiResult, error) {
	s, err := d.projectCaller(peer)
	if err != nil {
		return uiResult{}, err
	}
	if err := d.agentUI.Close(s.ID(), in.ID); err != nil {
		return uiResult{}, err
	}
	return uiResult{Block: agentstore.Name(s.ID(), in.ID)}, nil
}

// treeArg is a tool's tree as the JSON a plugin's render gives.
func treeArg(tree map[string]any) (json.RawMessage, error) {
	if tree == nil {
		return nil, errors.New("tree is required: a node, {kind, ...}")
	}
	return json.Marshal(tree)
}

// closeUIWith closes a session's blocks once it ends, watching it once.
func (d *Daemon) closeUIWith(s *session.Session) {
	d.uiWatched.watch(s.ID(), func(stop <-chan struct{}) {
		select {
		case <-s.Done():
		case <-stop:
		}
		if d.agentUI != nil {
			d.agentUI.CloseSession(s.ID())
		}
	})
}

// placeAgentBlock moves a block to p, immediately when pre-allowed, or stages
// a detached approval dialog and returns its approval ID immediately without
// blocking the agent. When the user approves, the daemon places the block into p.
func (d *Daemon) placeAgentBlock(_ context.Context, s *session.Session, id string, p agentstore.Place) (string, error) {
	name, err := layoutName(p.Document)
	if err != nil {
		return "", err
	}
	cur, _, _, err := d.layoutNow(name)
	if err != nil {
		return "", err
	}
	block := agentstore.Name(s.ID(), id)
	node := map[string]any{"id": block, "block": block}
	if p.Size > 0 {
		node["size"] = p.Size
	}
	op := layoutdoc.Op{Op: "insert", Parent: p.Parent, Node: node}
	if p.Index >= 0 {
		op.Index = &p.Index
	}
	next, err := layoutdoc.Apply(cur, []layoutdoc.Op{op}, d.blockCatalog())
	if err != nil {
		return "", err
	}
	if p.Index < 0 {
		p.Index = -1
	}
	p.Document = name
	if d.layouts.allows(name) {
		return "", d.agentUI.Place(s.ID(), id, p)
	}
	if !d.layouts.watched() {
		return "", errLayoutNoWindow
	}
	doc, err := json.Marshal(next)
	if err != nil {
		return "", err
	}
	info := s.Info()
	stageID := approvalID()
	summary := fmt.Sprintf("place its block %s in %s", id, p.Parent)
	staged, err := d.layouts.beginAsync(&protocol.LayoutStage{
		Id: stageID, Document: name, Doc: doc, SessionId: s.ID(),
		Agent: cmpOr(info.GetName(), info.GetAgent()), Tool: toolShowUI, Summary: summary,
	})
	if err != nil {
		return "", err
	}
	held, err := s.HoldDetachedApproval(&protocol.Approval{
		Id:      stageID,
		Tool:    toolShowUI,
		Detail:  summary,
		Input:   indentInput(doc),
		Since:   timestamppb.Now(),
		Kind:    protocol.ToolLayout,
		Options: []*protocol.ApprovalOption{{Id: protocol.LayoutAllowSpace}, {Id: protocol.LayoutAllowAlways}},
	})
	if err != nil {
		d.layouts.end(staged)
		return "", err
	}

	_, after := d.layouts.clock()
	daemonDone := d.daemonDone()
	go func() {
		defer close(staged.finished)
		defer func() {
			s.ClearDetachedApproval(stageID)
			d.layouts.end(staged)
			d.changes.fireWorkspace()
		}()
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		shown, give := held.Shown, (<-chan time.Time)(nil)
		for {
			select {
			case <-shown: // and with its card the window's bar, and its time
				shown, give = nil, after(layoutAskFor)
				d.layouts.setPhase(staged, protocol.LayoutApprove, time.Time{})
				d.changes.fireWorkspace()
			case a := <-staged.answers:
				var placeErr error
				if a.decision == protocol.DecisionAllow {
					d.layouts.allow(a.option, name)
					placeErr = d.agentUI.Place(s.ID(), id, p)
				}
				s.ClearDetachedApproval(stageID)
				d.layouts.end(staged)
				d.changes.fireWorkspace()
				if a.reply != nil {
					a.reply <- placeErr
				}
				return
			case <-tick.C:
				if !d.layouts.watched() {
					return
				}
			case <-give:
				return
			case <-held.Done:
				return
			case <-s.Done():
				return
			case <-daemonDone:
				return
			}
		}
	}()
	return stageID, nil
}

// agentUIEvent gives an agent the user's action on its block, as a
// message of the window's in its inbox, which is typed in at its prompt
// as any message is. The user closing the block closes it, untold: the agent
// learns of it as it next changes the block.
func (d *Daemon) agentUIEvent(ev *protocol.BlockEvent) (*protocol.PluginDone, error) {
	if ev.GetKind() == protocol.UiClose {
		if err := d.agentUI.CloseBlock(ev.GetBlock()); err != nil {
			return nil, err
		}
		return &protocol.PluginDone{}, nil
	}
	sid, text, err := d.agentUI.Event(ev)
	if err != nil {
		return nil, err
	}
	s, ok := d.sessions.get(sid)
	if !ok {
		return nil, errors.New("the agent's session is gone")
	}
	if _, err := d.projectAgents.messages.event(sid, text, d.projectScope(s.Info())); err != nil {
		return nil, err
	}
	return &protocol.PluginDone{}, nil
}

// onceSet runs a watcher once a key, until the key is forgotten, and tracks
// active watchers so daemon shutdown can stop and await them.
type onceSet struct {
	mu      sync.Mutex
	keys    map[string]bool
	stopped bool
	stop    chan struct{}
	wg      sync.WaitGroup
}

func (o *onceSet) watch(key string, fn func(stop <-chan struct{})) {
	o.mu.Lock()
	if o.stopped || o.keys[key] {
		o.mu.Unlock()
		return
	}
	if o.keys == nil {
		o.keys = map[string]bool{}
	}
	if o.stop == nil {
		o.stop = make(chan struct{})
	}
	stop := o.stop
	o.keys[key] = true
	o.wg.Add(1)
	o.mu.Unlock()

	go func() {
		defer o.wg.Done()
		defer o.Forget(key)
		fn(stop)
	}()
}

func (o *onceSet) Forget(key string) {
	o.mu.Lock()
	delete(o.keys, key)
	o.mu.Unlock()
}

func (o *onceSet) stopAndWait() {
	o.mu.Lock()
	if !o.stopped {
		o.stopped = true
		if o.stop != nil {
			close(o.stop)
		}
	}
	o.mu.Unlock()
	o.wg.Wait()
}

// handleListAgentBlocks lists the blocks the agents of the node the
// request names show, this one's by default, as far as the asker may see
// them (agentBlocksFor).
func (d *Daemon) handleListAgentBlocks(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serve(d, ctx, stream, env, protocol.TypeAgentBlocks, func(*protocol.ListAgentBlocks) (*protocol.AgentBlocks, error) {
		return &protocol.AgentBlocks{Blocks: d.agentBlocksFor(ctx)}, nil
	})
}

// agentBlocksFor is the agents' blocks, in the order shown, that the asker
// of ctx may see.
func (d *Daemon) agentBlocksFor(ctx context.Context) []*protocol.AgentBlock {
	return slices.DeleteFunc(d.agentUI.List(), func(b *protocol.AgentBlock) bool {
		return d.hidesAgentBlock(ctx, b.GetSessionId())
	})
}

// agentBlockSession is the session an agent block's name,
// agent:<session>/<id>, embeds, trimmed; "" for a name of no agent's. Unlike
// agentstore's own parse it does not check the name's form, so a request
// naming a malformed block of a hidden session is refused all the same.
func agentBlockSession(name string) string {
	rest, ok := strings.CutPrefix(strings.TrimSpace(name), "agent:")
	if !ok {
		return ""
	}
	session, _, _ := strings.Cut(rest, "/")
	return strings.TrimSpace(session)
}
