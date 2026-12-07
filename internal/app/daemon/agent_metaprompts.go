package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/agent/metaprompt"
	"github.com/ironpark/mako/internal/agent/metaprompt/migrate"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/sys/repotrust"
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
	Name  string `json:"name"`
	Scope string `json:"scope"`
	Path  string `json:"path,omitempty"`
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
	answers chan metaPromptAnswer
	session string
}

type metaPromptAnswer struct{ decision, option, message string }

func (a *metaPromptAsks) open(id, session string) <-chan metaPromptAnswer {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.waiting == nil {
		a.waiting = map[string]metaPromptWait{}
	}
	ch := make(chan metaPromptAnswer, 1)
	a.waiting[id] = metaPromptWait{answers: ch, session: session}
	return ch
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
	defer a.mu.Unlock()
	w, ok := a.waiting[id]
	if !ok {
		return fmt.Errorf("no meta prompt waits as %q", id)
	}
	select {
	case w.answers <- ans:
	default:
	}
	return nil
}

// addMetaPromptTools registers save_meta_prompt and list_meta_prompts on the
// agent's built-in MCP server.
func (d *Daemon) addMetaPromptTools(server *sdk.Server, peer *agentPeer) {
	sdk.AddTool(server, &sdk.Tool{
		Name:        toolSaveMetaPrompt,
		Description: "Validate and save a Mako Meta Prompt (v2), called in Chat as //name. Content is checked with full front matter, static, and QuickJS syntax validation first; on error, fix the reported issue and call again. The user is shown an approval card in Mako; once approved, the daemon atomically writes the file to user scope (~/.mako/meta-prompts/<name>.md, default) or project scope (<repo>/.mako/meta-prompts/<name>.md, auto-trusted on approval). Existing names or built-ins require replace=true.",
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in saveMetaPromptArgs) (*sdk.CallToolResult, saveMetaPromptResult, error) {
		s, err := d.projectCaller(peer)
		if err != nil {
			return nil, saveMetaPromptResult{}, err
		}
		out, err := d.saveMetaPromptMCP(ctx, s, in)
		return nil, out, err
	})

	sdk.AddTool(server, &sdk.Tool{
		Name:        toolListMetaPrompts,
		Description: "List resolved Meta Prompts (v2) available in this session across project, user, and builtin scopes. Set include_migration=true to also inspect legacy v1 templates and api=1 plugins that require agent-assisted migration, including their original source and validation diagnostics.",
		Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *sdk.CallToolRequest, in listMetaPromptsArgs) (*sdk.CallToolResult, listMetaPromptsResult, error) {
		s, err := d.projectCaller(peer)
		if err != nil {
			return nil, listMetaPromptsResult{}, err
		}
		out, err := d.listMetaPromptsMCP(s, in)
		return nil, out, err
	})
}

func (d *Daemon) checkMetaPromptForMCP(s *session.Session, in saveMetaPromptArgs) (*metaprompt.MetaPrompt, string, error) {
	name := strings.TrimSpace(in.Name)
	if !metaprompt.ValidName(name) {
		return nil, "", fmt.Errorf("the name %q is not valid for a meta prompt: must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$", in.Name)
	}
	if len(in.Content) > maxMetaPromptBytes {
		return nil, "", fmt.Errorf("the meta prompt is %d bytes; maximum allowed is %d bytes", len(in.Content), maxMetaPromptBytes)
	}
	scope := strings.TrimSpace(in.Scope)
	if scope == "" {
		scope = string(metaprompt.ScopeUser)
	}
	if scope != string(metaprompt.ScopeUser) && scope != string(metaprompt.ScopeProject) {
		return nil, "", fmt.Errorf("unsupported scope %q (want %q or %q)", scope, metaprompt.ScopeUser, metaprompt.ScopeProject)
	}

	mp, err := metaprompt.Parse(name, []byte(in.Content))
	if err != nil {
		return nil, "", fmt.Errorf("the meta prompt does not read: %w", err)
	}

	d.ensureMetaPromptsMigrated()
	switch scope {
	case string(metaprompt.ScopeUser):
		if !in.Replace {
			if metaprompt.BuiltinMetaPrompt(name) != nil {
				return nil, "", fmt.Errorf("//%s is a built-in meta prompt; choose another name, or set replace to override it", name)
			}
			if dir := d.metaPromptsDir(); dir != "" {
				if _, err := os.Lstat(filepath.Join(dir, name+".md")); err == nil {
					return nil, "", fmt.Errorf("//%s already exists in user scope; choose another name, or set replace to overwrite it", name)
				}
			}
		}
	case string(metaprompt.ScopeProject):
		projectDir := s.Info().GetProject()
		repoRoot, err := resolveMetaPromptRepoRootStrict(projectDir)
		if err != nil {
			return nil, "", fmt.Errorf("project scope unavailable: %w", err)
		}
		if !in.Replace {
			realRoot, canonRel, err := repotrust.Key(repoRoot, projectMetaRelPath(name))
			if err != nil {
				return nil, "", err
			}
			if rootFS, err := os.OpenRoot(realRoot); err == nil {
				_, statErr := rootFS.Lstat(filepath.FromSlash(canonRel))
				_ = rootFS.Close()
				if statErr == nil {
					return nil, "", fmt.Errorf("//%s already exists in project scope; choose another name, or set replace to overwrite it", name)
				} else if !errors.Is(statErr, fs.ErrNotExist) {
					return nil, "", statErr
				}
			}
		}
	}
	return mp, scope, nil
}

// metaPromptWindowOpen reports whether a Mako window or approval watcher is
// connected to review and approve a save_meta_prompt request.
func (d *Daemon) metaPromptWindowOpen() bool {
	return d.approvals.watching() || d.layouts.watched()
}

func (d *Daemon) saveMetaPromptMCP(ctx context.Context, s *session.Session, in saveMetaPromptArgs) (saveMetaPromptResult, error) {
	mp, scope, err := d.checkMetaPromptForMCP(s, in)
	if err != nil {
		return saveMetaPromptResult{}, err
	}
	if !d.metaPromptWindowOpen() {
		return saveMetaPromptResult{}, errMetaPromptNoWindow
	}
	id := approvalID()
	answers := d.metaPromptAsks.open(id, s.ID())
	defer d.metaPromptAsks.close(id)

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
	seq, _, ok := s.HoldApproval(&protocol.Approval{
		Id:     id,
		Tool:   toolSaveMetaPrompt,
		Detail: call,
		Input:  string(input),
		Since:  timestamppb.Now(),
		Kind:   protocol.ToolMetaPrompt,
	})
	if !ok {
		return saveMetaPromptResult{}, errors.New("the session cannot ask the user now")
	}
	defer s.FinishApproval(seq, id, protocol.AgentWorking)

	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	give := time.After(metaPromptAskFor)
	for {
		select {
		case a := <-answers:
			switch {
			case a.decision == protocol.DecisionAllow:
				info, err := d.writeMetaPromptFile(scope, s.Info().GetProject(), mp.Name, []byte(in.Content), in.Replace, false)
				if err != nil {
					return saveMetaPromptResult{}, err
				}
				return saveMetaPromptResult{
					Name:  mp.Name,
					Scope: scope,
					Path:  info.GetPath(),
					Call:  call,
				}, nil
			case a.message != "":
				return saveMetaPromptResult{}, fmt.Errorf("%w: %s", errMetaPromptDeclined, a.message)
			default:
				return saveMetaPromptResult{}, errMetaPromptDeclined
			}
		case <-tick.C:
			if !d.metaPromptWindowOpen() {
				return saveMetaPromptResult{}, errMetaPromptNoWindow
			}
		case <-give:
			return saveMetaPromptResult{}, fmt.Errorf("the user did not answer within %v; nothing was saved", metaPromptAskFor)
		case <-s.Done():
			return saveMetaPromptResult{}, errors.New("the session ended")
		case <-ctx.Done():
			return saveMetaPromptResult{}, ctx.Err()
		}
	}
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
