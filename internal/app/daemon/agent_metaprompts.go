package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/agent/metaprompt"
	"github.com/ironpark/mako/internal/agent/metaprompt/migrate"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	toolSaveMetaPrompt  = "save_meta_prompt"
	toolListMetaPrompts = "list_meta_prompts"

	// metaPromptAskFor is how long a save_meta_prompt approval waits for the
	// user before being refused.
	metaPromptAskFor = 10 * time.Minute
)

var (
	errMetaPromptNoWindow = errors.New("no Mako window is open to approve saving the meta prompt; nothing was saved")
	errMetaPromptDeclined = errors.New("the user declined to save the meta prompt")
)

type saveMetaPromptArgs struct {
	Name    string `json:"name" jsonschema:"The meta prompt's name, called as //name: ASCII letters, digits, . _ and -, beginning with a letter or digit, at most 64 characters."`
	Content string `json:"content" jsonschema:"The meta prompt's whole file: optional YAML front matter between --- lines, then the prompt body."`
	Scope   string `json:"scope,omitempty" jsonschema:"Where to save: 'user' (default, ~/.mako/meta-prompts) or 'project' (<repo>/.mako/meta-prompts)."`
	Replace bool   `json:"replace,omitempty" jsonschema:"Replace an existing meta prompt of the same name in the target scope, or override a built-in one; without it a name taken is refused."`
}

type saveMetaPromptResult struct {
	Name       string `json:"name"`
	Scope      string `json:"scope"`
	Path       string `json:"path,omitempty"`
	Status     string `json:"status,omitempty"`
	ApprovalID string `json:"approval_id,omitempty"`
	// Call is how the user calls it: //name and its arguments.
	Call string `json:"call"`
}

// metaPromptInput is what the approval holds for the UI to review before the
// daemon atomically saves the file on approval.
type metaPromptInput struct {
	Name    string `json:"name"`
	Content string `json:"content"`
	Scope   string `json:"scope"`
	Replace bool   `json:"replace,omitempty"`
}

type listMetaPromptsArgs struct {
	IncludeMigration bool `json:"include_migration,omitempty" jsonschema:"Include legacy v1 templates and api=1 plugins that require agent-assisted migration, with original source and diagnostics."`
}

type mcpMetaPromptSummary struct {
	Name             string   `json:"name"`
	Scope            string   `json:"scope"`
	Description      string   `json:"description,omitempty"`
	Mode             string   `json:"mode,omitempty"`
	Agents           []string `json:"agents,omitempty"`
	Tags             []string `json:"tags,omitempty"`
	NeedsTrust       bool     `json:"needs_trust,omitempty"`
	Trusted          bool     `json:"trusted,omitempty"`
	OverridesBuiltin bool     `json:"overrides_builtin,omitempty"`
	ParseError       string   `json:"parse_error,omitempty"`
}

type mcpMigrationItem struct {
	Kind        string   `json:"kind"`
	Name        string   `json:"name"`
	Path        string   `json:"path"`
	Status      string   `json:"status"`
	Original    string   `json:"original,omitempty"`
	Diagnostics []string `json:"diagnostics,omitempty"`
}

type listMetaPromptsResult struct {
	Items          []mcpMetaPromptSummary `json:"items"`
	MigrationItems []mcpMigrationItem     `json:"migration_items,omitempty"`
}

// metaPromptAsks tracks save_meta_prompt requests waiting for user approval,
// keyed by approval ID.
type metaPromptAsks struct {
	mu      sync.Mutex
	waiting map[string]metaPromptWait
}

type metaPromptWait struct {
	answers   chan metaPromptAnswer
	finished  chan struct{}
	syncReply bool
	session   string
}

type metaPromptAnswer struct {
	decision, option, message string
	reply                     chan error
}

func (a *metaPromptAsks) open(id, session string) <-chan metaPromptAnswer {
	return a.openWait(id, session, false).answers
}

func (a *metaPromptAsks) openAsync(id, session string) metaPromptWait {
	return a.openWait(id, session, true)
}

func (a *metaPromptAsks) openWait(id, session string, syncReply bool) metaPromptWait {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.waiting == nil {
		a.waiting = map[string]metaPromptWait{}
	}
	w := metaPromptWait{
		answers:   make(chan metaPromptAnswer, 1),
		finished:  make(chan struct{}),
		syncReply: syncReply,
		session:   session,
	}
	a.waiting[id] = w
	return w
}

func (a *metaPromptAsks) close(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.waiting, id)
}

func (a *metaPromptAsks) owns(id string) bool {
	_, ok := a.sessionOf(id)
	return ok
}

func (a *metaPromptAsks) sessionOf(id string) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	w, ok := a.waiting[id]
	return w.session, ok
}

func (a *metaPromptAsks) answer(id string, ans metaPromptAnswer) error {
	a.mu.Lock()
	w, ok := a.waiting[id]
	a.mu.Unlock()
	if !ok {
		return fmt.Errorf("no meta prompt waits as %q", id)
	}
	var reply chan error
	if w.syncReply {
		reply = make(chan error, 1)
		ans.reply = reply
	}
	select {
	case w.answers <- ans:
	default:
		return fmt.Errorf("meta prompt %q was already answered", id)
	}
	if reply != nil {
		select {
		case err := <-reply:
			return err
		case <-w.finished:
			return nil
		}
	}
	return nil
}

func (d *Daemon) mcpSaveMetaPrompt(ctx context.Context, peer *agentPeer, in saveMetaPromptArgs) (saveMetaPromptResult, error) {
	s, err := d.projectCaller(peer)
	if err != nil {
		return saveMetaPromptResult{}, err
	}
	return d.saveMetaPromptMCP(ctx, s, in)
}

func (d *Daemon) mcpListMetaPrompts(peer *agentPeer, in listMetaPromptsArgs) (listMetaPromptsResult, error) {
	s, err := d.projectCaller(peer)
	if err != nil {
		return listMetaPromptsResult{}, err
	}
	return d.listMetaPromptsMCP(s, in)
}

func (d *Daemon) checkMetaPromptForMCP(s *session.Session, in saveMetaPromptArgs) (*metaprompt.MetaPrompt, string, error) {
	v, err := d.validateMetaPromptWrite(in.Scope, s.Info().GetProject(), in.Name, []byte(in.Content), in.Replace, false)
	if err != nil {
		return nil, "", err
	}
	return v.mp, v.scope, nil
}

// metaPromptWindowOpen reports whether a Mako window or approval watcher is
// connected to review and approve a save_meta_prompt request.
func (d *Daemon) metaPromptWindowOpen() bool {
	return d.approvals.watching() || d.layouts.watched()
}

func (d *Daemon) daemonDone() <-chan struct{} {
	if d.ctx != nil {
		return d.ctx.Done()
	}
	return nil
}

func (d *Daemon) saveMetaPromptMCP(_ context.Context, s *session.Session, in saveMetaPromptArgs) (saveMetaPromptResult, error) {
	mp, scope, err := d.checkMetaPromptForMCP(s, in)
	if err != nil {
		return saveMetaPromptResult{}, err
	}
	if !d.metaPromptWindowOpen() {
		return saveMetaPromptResult{}, errMetaPromptNoWindow
	}
	id := approvalID()
	w := d.metaPromptAsks.openAsync(id, s.ID())

	input, _ := json.Marshal(metaPromptInput{
		Name:    mp.Name,
		Content: in.Content,
		Scope:   scope,
		Replace: in.Replace,
	})
	call := "//" + mp.Name
	if u := mp.Usage(); u != "" {
		call += " " + u
	}
	replaced, ok := s.HoldDetachedApproval(&protocol.Approval{
		Id:     id,
		Tool:   toolSaveMetaPrompt,
		Detail: call,
		Input:  string(input),
		Since:  timestamppb.Now(),
		Kind:   protocol.ToolMetaPrompt,
	})
	if !ok {
		d.metaPromptAsks.close(id)
		return saveMetaPromptResult{}, errors.New("the session cannot ask the user now")
	}

	project := s.Info().GetProject()
	contentBytes := []byte(in.Content)
	replace := in.Replace
	name := mp.Name
	daemonDone := d.daemonDone()

	go func() {
		defer close(w.finished)
		defer d.metaPromptAsks.close(id)
		defer s.ClearDetachedApproval(id)

		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		give := time.After(metaPromptAskFor)
		for {
			select {
			case a := <-w.answers:
				var writeErr error
				if a.decision == protocol.DecisionAllow {
					_, writeErr = d.writeMetaPromptFile(scope, project, name, contentBytes, replace, false)
				}
				d.metaPromptAsks.close(id)
				s.ClearDetachedApproval(id)
				if a.reply != nil {
					a.reply <- writeErr
				}
				return
			case <-tick.C:
				if !d.metaPromptWindowOpen() {
					return
				}
			case <-give:
				return
			case <-replaced:
				return
			case <-s.Done():
				return
			case <-daemonDone:
				return
			}
		}
	}()

	return saveMetaPromptResult{
		Name:       name,
		Scope:      scope,
		Status:     "pending_approval",
		ApprovalID: id,
		Call:       call,
	}, nil
}

func (d *Daemon) listMetaPromptsMCP(s *session.Session, in listMetaPromptsArgs) (listMetaPromptsResult, error) {
	res, err := d.listMetaPromptsLocal(&protocol.ListMetaPrompts{
		SessionId:        s.ID(),
		ProjectDir:       s.Info().GetProject(),
		IncludeMigration: in.IncludeMigration,
	})
	if err != nil {
		return listMetaPromptsResult{}, err
	}
	items := make([]mcpMetaPromptSummary, 0, len(res.GetItems()))
	for _, it := range res.GetItems() {
		items = append(items, mcpMetaPromptSummary{
			Name:             it.GetName(),
			Scope:            it.GetScope(),
			Description:      it.GetDescription(),
			Mode:             it.GetMode(),
			Agents:           it.GetAgents(),
			Tags:             it.GetTags(),
			NeedsTrust:       it.GetNeedsTrust(),
			Trusted:          it.GetTrusted(),
			OverridesBuiltin: it.GetOverridesBuiltin(),
			ParseError:       it.GetParseError(),
		})
	}
	out := listMetaPromptsResult{Items: items}
	if in.IncludeMigration {
		for _, mi := range res.GetMigrationItems() {
			if mi.GetStatus() != string(migrate.StatusNeedsAgent) {
				continue
			}
			out.MigrationItems = append(out.MigrationItems, mcpMigrationItem{
				Kind:        mi.GetKind(),
				Name:        mi.GetName(),
				Path:        mi.GetPath(),
				Status:      mi.GetStatus(),
				Original:    mi.GetOriginal(),
				Diagnostics: mi.GetDiagnostics(),
			})
		}
	}
	return out, nil
}
