package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"text/tabwriter"
	"time"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type cliNodeJSON struct {
	ID       string   `json:"id"`
	ShortID  string   `json:"short_id"`
	Name     string   `json:"name"`
	OS       string   `json:"os,omitempty"`
	Arch     string   `json:"arch,omitempty"`
	Platform string   `json:"platform"`
	Version  string   `json:"version,omitempty"`
	Revision int64    `json:"revision,omitempty"`
	Address  string   `json:"address,omitempty"`
	Source   string   `json:"source,omitempty"`
	Via      string   `json:"via,omitempty"`
	Hops     uint32   `json:"hops,omitempty"`
	Standing string   `json:"standing"`
	Access   string   `json:"access"`
	Link     string   `json:"link,omitempty"`
	LastSeen string   `json:"last_seen,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

type cliSessionApprovalJSON struct {
	ID     string `json:"id"`
	Kind   string `json:"kind,omitempty"`
	Tool   string `json:"tool,omitempty"`
	Detail string `json:"detail,omitempty"`
}

type cliSessionAuthErrorJSON struct {
	Kind     string `json:"kind,omitempty"`
	Provider string `json:"provider,omitempty"`
	Summary  string `json:"summary,omitempty"`
	Guidance string `json:"guidance,omitempty"`
}

type cliSessionJSON struct {
	ID              string                   `json:"id"`
	NodeID          string                   `json:"node_id"`
	ShortNodeID     string                   `json:"short_node_id"`
	Agent           string                   `json:"agent"`
	Profile         string                   `json:"profile,omitempty"`
	Target          string                   `json:"target"`
	Name            string                   `json:"name,omitempty"`
	Title           string                   `json:"title,omitempty"`
	Project         string                   `json:"project,omitempty"`
	Repo            string                   `json:"repo,omitempty"`
	Branch          string                   `json:"branch,omitempty"`
	State           string                   `json:"state"`
	Status          string                   `json:"status,omitempty"`
	ExitCode        *int64                   `json:"exit_code,omitempty"`
	StartedAt       string                   `json:"started_at,omitempty"`
	ParentSessionID string                   `json:"parent_session_id,omitempty"`
	WorktreePath    string                   `json:"worktree_path,omitempty"`
	WorktreeBranch  string                   `json:"worktree_branch,omitempty"`
	Approval        *cliSessionApprovalJSON  `json:"approval,omitempty"`
	AuthError       *cliSessionAuthErrorJSON `json:"auth_error,omitempty"`
}

type cliAgentTargetJSON struct {
	Target  string `json:"target"`
	Agent   string `json:"agent"`
	Profile string `json:"profile,omitempty"`
}

func agentsHelpIfRequested(args []string, stdout io.Writer) (bool, error) {
	fs := newSilentFlagSet("agents")
	_ = fs.Bool("json", false, "output JSON")
	_, err := parseCLIFlags(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return true, writeFlagUsage(stdout, "Usage: mako agents [--json]", fs)
	}
	return false, nil
}

func listAgentsCmd(cfg *config.Config, args []string, stdout io.Writer) error {
	fs := newSilentFlagSet("agents")
	asJSON := fs.Bool("json", false, "output JSON")
	pos, err := parseCLIFlags(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return writeFlagUsage(stdout, "Usage: mako agents [--json]", fs)
		}
		return err
	}
	if len(pos) > 0 {
		return usageErrorf("agents takes no positional arguments (got %q)", pos[0])
	}
	var agents map[string]agentspec.Agent
	if cfg != nil {
		agents = cfg.Agents
	}
	targets := agentspec.Targets(agents)
	if *asJSON {
		items := make([]cliAgentTargetJSON, 0, len(targets))
		for _, t := range targets {
			agent, profile := agentspec.SplitTarget(t)
			items = append(items, cliAgentTargetJSON{
				Target:  t,
				Agent:   agent,
				Profile: profile,
			})
		}
		return writeIndentedJSON(stdout, items)
	}
	for _, target := range targets {
		if _, err := io.WriteString(stdout, target+"\n"); err != nil {
			return err
		}
	}
	return nil
}

func nodesHelpIfRequested(args []string, stdout io.Writer) (bool, error) {
	fs := newSilentFlagSet("nodes")
	_ = fs.Bool("json", false, "output JSON")
	_, err := parseCLIFlags(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return true, writeFlagUsage(stdout, "Usage: mako nodes [--json]", fs)
	}
	return false, nil
}

func listNodesCmd(ctx context.Context, c *client.Client, args []string, stdout, stderr io.Writer) error {
	fs := newSilentFlagSet("nodes")
	asJSON := fs.Bool("json", false, "output JSON")
	pos, err := parseCLIFlags(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return writeFlagUsage(stdout, "Usage: mako nodes [--json]", fs)
		}
		return err
	}
	if len(pos) > 0 {
		return usageErrorf("nodes takes no positional arguments (got %q)", pos[0])
	}
	nodes, err := c.Nodes(ctx)
	if err != nil {
		return err
	}
	if *asJSON {
		items := make([]cliNodeJSON, 0, len(nodes))
		for _, n := range nodes {
			var warnings []string
			if note := outdatedNote(n); note != "" {
				warnings = append(warnings, note)
			}
			if note := legacyDaemonNote(n); note != "" {
				warnings = append(warnings, note)
			}
			var lastSeen string
			if ts := protocol.TimeOf(n.GetLastSeen()); !ts.IsZero() {
				lastSeen = ts.UTC().Format(time.RFC3339)
			}
			items = append(items, cliNodeJSON{
				ID:       n.GetId(),
				ShortID:  short(n.GetId()),
				Name:     n.GetName(),
				OS:       n.GetOs(),
				Arch:     n.GetArch(),
				Platform: n.Platform(),
				Version:  n.GetVersion(),
				Revision: n.GetRevision(),
				Address:  n.GetAddr(),
				Source:   n.GetSource(),
				Via:      n.GetVia(),
				Hops:     n.GetHops(),
				Standing: n.Standing(),
				Access:   trustLabel(n, nodes),
				Link:     n.GetLink(),
				LastSeen: lastSeen,
				Warnings: warnings,
			})
		}
		return writeIndentedJSON(stdout, items)
	}
	w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	_, _ = io.WriteString(w, "ID\tNAME\tPLATFORM\tADDRESS\tVIA\tACCESS\tLAST SEEN\n")
	for _, n := range nodes {
		_, _ = io.WriteString(w, short(n.GetId())+"\t"+n.GetName()+"\t"+n.Platform()+"\t"+n.GetAddr()+"\t"+n.GetSource()+"\t"+trustLabel(n, nodes)+"\t"+ago(protocol.TimeOf(n.GetLastSeen()))+"\n")
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if stderr != nil {
		for _, n := range nodes {
			if note := outdatedNote(n); note != "" {
				_, _ = io.WriteString(stderr, note+"\n")
			}
			if note := legacyDaemonNote(n); note != "" {
				_, _ = io.WriteString(stderr, note+"\n")
			}
		}
	}
	return nil
}

func lsHelpIfRequested(args []string, stdout io.Writer) (bool, error) {
	fs := newSilentFlagSet("ls")
	_ = fs.Bool("json", false, "output JSON")
	_, err := parseCLIFlags(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return true, writeFlagUsage(stdout, "Usage: mako ls [--json]", fs)
	}
	return false, nil
}

func listSessionsCmd(ctx context.Context, c *client.Client, args []string, stdout io.Writer) error {
	fs := newSilentFlagSet("ls")
	asJSON := fs.Bool("json", false, "output JSON")
	pos, err := parseCLIFlags(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return writeFlagUsage(stdout, "Usage: mako ls [--json]", fs)
		}
		return err
	}
	if len(pos) > 0 {
		return usageErrorf("ls takes no positional arguments (got %q)", pos[0])
	}
	sessions, err := c.Sessions(ctx)
	if err != nil {
		return err
	}
	if *asJSON {
		items := make([]cliSessionJSON, 0, len(sessions))
		for _, s := range sessions {
			var startedAt string
			if ts := protocol.TimeOf(s.GetStartedAt()); !ts.IsZero() {
				startedAt = ts.UTC().Format(time.RFC3339)
			}
			var exitCode *int64
			if s.ExitCode != nil {
				code := s.GetExitCode()
				exitCode = &code
			}
			var wtPath, wtBranch string
			if wt := s.GetWorktree(); wt != nil {
				wtPath = wt.GetPath()
				wtBranch = wt.GetBranch()
			}
			var approval *cliSessionApprovalJSON
			if app := s.GetApproval(); app != nil {
				approval = &cliSessionApprovalJSON{
					ID:     app.GetId(),
					Kind:   app.GetKind(),
					Tool:   app.GetTool(),
					Detail: app.GetDetail(),
				}
			}
			var authErr *cliSessionAuthErrorJSON
			if ae := s.GetAuthError(); ae != nil {
				authErr = &cliSessionAuthErrorJSON{
					Kind:     ae.GetKind(),
					Provider: ae.GetProvider(),
					Summary:  ae.GetSummary(),
					Guidance: ae.GetGuidance(),
				}
			}
			items = append(items, cliSessionJSON{
				ID:              s.GetId(),
				NodeID:          s.GetNodeId(),
				ShortNodeID:     short(s.GetNodeId()),
				Agent:           s.GetAgent(),
				Profile:         s.GetProfile(),
				Target:          agentspec.Target(s.GetAgent(), s.GetProfile()),
				Name:            s.GetName(),
				Title:           s.GetTitle(),
				Project:         s.GetProject(),
				Repo:            s.GetRepo(),
				Branch:          s.GetBranch(),
				State:           s.GetState(),
				Status:          s.GetStatus(),
				ExitCode:        exitCode,
				StartedAt:       startedAt,
				ParentSessionID: s.GetParentSessionId(),
				WorktreePath:    wtPath,
				WorktreeBranch:  wtBranch,
				Approval:        approval,
				AuthError:       authErr,
			})
		}
		return writeIndentedJSON(stdout, items)
	}
	if len(sessions) == 0 {
		_, err := io.WriteString(stdout, "no sessions\n")
		return err
	}
	w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	_, _ = io.WriteString(w, "SESSION\tNODE\tAGENT\tNAME\tPROJECT\tSTATE\tUPTIME\n")
	var authSessions []*protocol.SessionInfo
	for _, s := range sessions {
		name := s.GetName()
		if name == "" {
			name = "-"
		}
		state := string(s.GetState())
		if s.GetAuthError() != nil {
			state += " (auth required)"
			authSessions = append(authSessions, s)
		}
		_, _ = io.WriteString(w, s.GetId()+"\t"+short(s.GetNodeId())+"\t"+agentspec.Target(s.GetAgent(), s.GetProfile())+"\t"+name+"\t"+s.GetProject()+"\t"+state+"\t"+ago(protocol.TimeOf(s.GetStartedAt()))+"\n")
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if len(authSessions) > 0 {
		_, _ = io.WriteString(stdout, "\n")
		for _, s := range authSessions {
			ae := s.GetAuthError()
			_, _ = io.WriteString(stdout, "auth required ["+s.GetId()+" "+s.GetAgent()+"]: "+ae.GetSummary()+"\n")
			if ae.GetGuidance() != "" {
				_, _ = io.WriteString(stdout, "  "+ae.GetGuidance()+"\n")
			}
		}
	}
	return nil
}
