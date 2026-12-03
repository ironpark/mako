package daemon

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/prompttmpl"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

var errTemplatePeer = errors.New("prompt template execution is local to this daemon")

func (d *Daemon) handleRunTemplate(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	if fromPeer {
		return errTemplatePeer
	}
	req, err := protocol.Body[*protocol.RunTemplate](env)
	if err != nil {
		return err
	}
	name := strings.TrimSpace(req.GetName())
	var t *prompttmpl.Template
	if len(req.GetSource()) > 0 {
		t, err = prompttmpl.Parse(cmp.Or(name, "template"), req.GetSource())
	} else {
		dir, derr := config.TemplatesDir()
		if derr != nil {
			return derr
		}
		t, err = prompttmpl.Find(dir, name)
	}
	if err != nil {
		return err
	}

	host := d.newTemplateHost(req)
	out, err := t.ExpandWith(ctx, req.GetArgs(), req.GetBuiltins(), host)
	if err != nil {
		return err
	}
	return stream.Send(protocol.TypeTemplateResult, env.GetId(), &protocol.TemplateResult{
		Output:  out,
		Spawned: host.spawnedSessions(),
	})
}

type daemonTemplateHost struct {
	d          *Daemon
	sessionID  string
	nodeID     string
	remoteNode string
	defAgent   string
	defProfile string
	defProject string

	mu      sync.Mutex
	spawned []*protocol.SessionInfo
}

func (d *Daemon) newTemplateHost(req *protocol.RunTemplate) *daemonTemplateHost {
	builtins := req.GetBuiltins()
	sessionID := req.GetSessionId()
	nodeID := req.GetNodeId()
	defAgent := builtins["agent"]
	defProfile := builtins["profile"]
	defProject := builtins["project"]

	if sessionID != "" {
		if s, ok := d.sessions.get(sessionID); ok {
			info := s.Info()
			nodeID = cmp.Or(nodeID, info.GetNodeId())
			defAgent = cmp.Or(info.GetAgent(), defAgent)
			defProfile = cmp.Or(info.GetProfile(), defProfile)
			defProject = cmp.Or(info.GetProject(), defProject)
		}
	}
	if nodeID == "" {
		nodeID = d.Self().GetId()
	}
	remoteNode := ""
	if !d.local(nodeID) {
		remoteNode = nodeID
	}
	return &daemonTemplateHost{
		d:          d,
		sessionID:  sessionID,
		nodeID:     nodeID,
		remoteNode: remoteNode,
		defAgent:   defAgent,
		defProfile: defProfile,
		defProject: defProject,
	}
}

func (h *daemonTemplateHost) recordSpawned(info *protocol.SessionInfo) {
	if info == nil {
		return
	}
	h.mu.Lock()
	h.spawned = append(h.spawned, info)
	h.mu.Unlock()
}

func (h *daemonTemplateHost) spawnedSessions() []*protocol.SessionInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.spawned)
}

func (h *daemonTemplateHost) targetAgentInfos() []*protocol.AgentInfo {
	if h.remoteNode == "" {
		return h.d.Self().GetAgents()
	}
	for _, n := range h.d.nodes() {
		if n.GetId() == h.nodeID {
			return n.GetAgents()
		}
	}
	return nil
}

func (h *daemonTemplateHost) Agents(ctx context.Context, agentName string, refresh bool) (prompttmpl.AgentCatalog, error) {
	infos := h.targetAgentInfos()
	configured := h.d.agents()

	out := prompttmpl.AgentCatalog{NodeID: h.nodeID}
	for _, ai := range infos {
		name := ai.GetName()
		if agentName != "" && name != agentName {
			continue
		}
		ae := prompttmpl.AgentEntry{
			Name:          name,
			Yolo:          ai.GetYolo(),
			AllowAgent:    ai.AllowAgent == nil || ai.GetAllowAgent(),
			AllowTemplate: ai.AllowTemplate == nil || ai.GetAllowTemplate(),
		}
		if h.remoteNode == "" {
			if a, ok := agentspec.Lookup(name, configured); ok {
				if len(a.Command) > 0 {
					ae.Command = a.Command[0]
				}
				if a.IsACP() {
					ae.SupportsYolo = true
					ae.SupportsModel = true
					ae.SupportsEffort = true
					ae.SupportsOneShot = true
					ae.SupportsSpawn = true
				}
			}
		}
		if _, ok := agentreg.As[agent.YoloFlag](name); ok {
			ae.SupportsYolo = true
		}
		if mf, ok := agentreg.As[agent.ModelFlag](name); ok && mf.ModelArgs("x") != nil {
			ae.SupportsModel = true
		}
		if ef, ok := agentreg.As[agent.EffortFlag](name); ok && ef.EffortArgs("high") != nil {
			ae.SupportsEffort = true
		}
		if _, ok := agentreg.As[agent.OneShot](name); ok {
			ae.SupportsOneShot = true
		}
		if _, ok := agentreg.As[agent.Prompter](name); ok {
			ae.SupportsSpawn = true
		}

		if details := ai.GetProfileDetails(); len(details) > 0 {
			for _, p := range details {
				allowAgent := p.AllowAgent == nil || p.GetAllowAgent()
				allowTemplate := p.AllowTemplate == nil || p.GetAllowTemplate()
				ae.Profiles = append(ae.Profiles, prompttmpl.ProfileEntry{
					Name:          p.GetName(),
					Description:   p.GetDescription(),
					Model:         p.GetModel(),
					Effort:        p.GetEffort(),
					Yolo:          p.GetYolo(),
					Spawnable:     p.GetSpawnable(),
					AllowAgent:    allowAgent,
					AllowTemplate: allowTemplate,
				})
			}
		} else {
			for _, pName := range ai.GetProfiles() {
				ae.Profiles = append(ae.Profiles, prompttmpl.ProfileEntry{Name: pName, AllowAgent: true, AllowTemplate: true})
			}
		}

		var models []*protocol.AgentModel
		if h.remoteNode == "" {
			if res, err := h.d.listAgentModelsLocal(ctx, name, refresh); err == nil {
				models = res.GetModels()
			}
		} else {
			if res, err := forward[*protocol.AgentModels](ctx, h.d, protocol.TypeListAgentModels, &protocol.ListAgentModels{
				NodeId:  h.remoteNode,
				Agent:   name,
				Refresh: refresh,
			}); err == nil {
				models = res.GetModels()
			}
		}
		for _, m := range models {
			ae.Models = append(ae.Models, prompttmpl.ModelEntry{
				ID:      m.GetId(),
				Name:    m.GetName(),
				Efforts: slices.Clone(m.GetEfforts()),
			})
		}
		out.Agents = append(out.Agents, ae)
	}
	return out, nil
}

func (h *daemonTemplateHost) checkTemplateProfileAllowed(agentName, profile string) error {
	for _, ai := range h.targetAgentInfos() {
		if ai.GetName() != agentName {
			continue
		}
		if profile == "" {
			if ai.AllowTemplate != nil && !ai.GetAllowTemplate() {
				return errors.New("agent " + agentName + " default configuration is not enabled for prompt templates")
			}
			return nil
		}
		for _, p := range ai.GetProfileDetails() {
			if p.GetName() == profile && p.AllowTemplate != nil && !p.GetAllowTemplate() {
				return errors.New("profile " + agentspec.Target(agentName, profile) + " is not enabled for prompt templates")
			}
		}
	}
	return nil
}

func (h *daemonTemplateHost) Spawn(ctx context.Context, req prompttmpl.SpawnRequest) (prompttmpl.SpawnResult, error) {
	agentName, profile := prompttmpl.SplitTarget(req.Target, req.Agent, req.Profile)
	if agentName == "" {
		agentName = h.defAgent
		if profile == "" {
			profile = h.defProfile
		}
	}
	if agentName == "" {
		return prompttmpl.SpawnResult{}, errors.New("spawn requires an agent")
	}
	if err := h.checkTemplateProfileAllowed(agentName, profile); err != nil {
		return prompttmpl.SpawnResult{}, err
	}
	project := cmp.Or(strings.TrimSpace(req.Project), h.defProject)
	openReq := &protocol.OpenSession{
		NodeId:          h.remoteNode,
		Agent:           agentName,
		Profile:         profile,
		Model:           strings.TrimSpace(req.Model),
		Effort:          strings.TrimSpace(req.Effort),
		Yolo:            req.Yolo,
		Name:            strings.TrimSpace(req.Name),
		Project:         project,
		Prompt:          req.Prompt,
		ParentSessionId: h.sessionID,
		Cols:            120,
		Rows:            36,
	}

	var (
		info *protocol.SessionInfo
		err  error
	)
	switch {
	case h.remoteNode == "":
		var s *session.Session
		s, err = h.d.openSession(ctx, openReq)
		if err == nil {
			info = h.d.withHead(s.Info())
		}
	case h.d.isDirectSSH(h.remoteNode):
		var s *session.Session
		s, err = h.d.openDirectSSHSession(ctx, openReq)
		if errors.Is(err, errSSHDirectModeEnded) {
			info, err = forward[*protocol.SessionInfo](ctx, h.d, protocol.TypeOpenSession, openReq)
		} else if err == nil {
			info = h.d.withHead(s.Info())
		}
	default:
		info, err = forward[*protocol.SessionInfo](ctx, h.d, protocol.TypeOpenSession, openReq)
	}
	if err != nil {
		return prompttmpl.SpawnResult{}, err
	}
	h.recordSpawned(info)
	return prompttmpl.SpawnResult{
		SessionID: info.GetId(),
		Agent:     info.GetAgent(),
		Profile:   info.GetProfile(),
		Name:      info.GetName(),
		Project:   info.GetProject(),
	}, nil
}

func (h *daemonTemplateHost) Ask(ctx context.Context, req prompttmpl.AskRequest) (prompttmpl.AskResult, error) {
	agentName, profile := prompttmpl.SplitTarget(req.Target, req.Agent, req.Profile)
	if req.Target == "" && req.Agent == "" {
		agentName = h.defAgent
		if profile == "" {
			profile = h.defProfile
		}
	}
	if agentName == "" {
		return prompttmpl.AskResult{}, errors.New("ask requires an agent")
	}
	if err := h.checkTemplateProfileAllowed(agentName, profile); err != nil {
		return prompttmpl.AskResult{}, err
	}
	schemaJSON, err := prompttmpl.SchemaJSON(req.Schema)
	if err != nil {
		return prompttmpl.AskResult{}, err
	}
	format := strings.TrimSpace(req.Format)
	if format == "" && schemaJSON != "" {
		format = "json"
	}
	project := cmp.Or(strings.TrimSpace(req.Project), h.defProject)
	askReq := &protocol.RunAgentPrompt{
		NodeId:          h.remoteNode,
		Agent:           agentName,
		Profile:         profile,
		Model:           strings.TrimSpace(req.Model),
		Effort:          strings.TrimSpace(req.Effort),
		Yolo:            req.Yolo,
		Project:         project,
		Prompt:          req.Prompt,
		Format:          format,
		JsonSchema:      schemaJSON,
		ParentSessionId: h.sessionID,
	}

	var res *protocol.AgentPromptResult
	if h.remoteNode == "" {
		res, err = h.d.runAgentPrompt(ctx, askReq)
	} else {
		res, err = forward[*protocol.AgentPromptResult](ctx, h.d, protocol.TypeRunAgentPrompt, askReq)
	}
	if err != nil {
		return prompttmpl.AskResult{}, err
	}
	return prompttmpl.AskResult{Output: res.GetOutput(), Format: res.GetFormat()}, nil
}

func (h *daemonTemplateHost) Decide(ctx context.Context, rawJSON []byte) ([]byte, error) {
	return h.d.decisionStore().Evaluate(ctx, rawJSON, h.d.decisionConfig())
}
