package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/mesh/daemonctl"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/workspace"
)

const whoamiCmdUsage = `Usage:
  mako whoami [--json]

Show the current target node, daemon connection mode, and active session or
project context without starting the local daemon.
`

const whoamiTimeout = 3 * time.Second

type whoamiOptions struct {
	daemonAddr string
	nodeRef    string
	project    string
	cwd        string
	getenv     func(string) string
	timeout    time.Duration
}

type whoamiDaemon struct {
	Connected bool   `json:"connected"`
	Status    string `json:"status"`
	Mode      string `json:"mode"`
	Socket    string `json:"socket,omitempty"`
	Home      string `json:"home,omitempty"`
	PID       int    `json:"pid,omitempty"`
	Version   string `json:"version,omitempty"`
	Error     string `json:"error,omitempty"`
}

type whoamiNode struct {
	ID           string `json:"id,omitempty"`
	ShortID      string `json:"short_id,omitempty"`
	Ref          string `json:"ref,omitempty"`
	Resolved     bool   `json:"resolved"`
	Name         string `json:"name,omitempty"`
	Platform     string `json:"platform,omitempty"`
	Version      string `json:"version,omitempty"`
	Revision     int64  `json:"revision,omitempty"`
	Source       string `json:"source,omitempty"`
	Addr         string `json:"addr,omitempty"`
	Link         string `json:"link,omitempty"`
	Via          string `json:"via,omitempty"`
	Hops         uint32 `json:"hops,omitempty"`
	Remote       *bool  `json:"remote,omitempty"`
	TargetSource string `json:"target_source,omitempty"`
}

type whoamiSession struct {
	ID              string `json:"id"`
	Source          string `json:"source"`
	Live            *bool  `json:"live,omitempty"`
	NodeID          string `json:"node_id,omitempty"`
	Agent           string `json:"agent,omitempty"`
	Profile         string `json:"profile,omitempty"`
	Name            string `json:"name,omitempty"`
	Title           string `json:"title,omitempty"`
	State           string `json:"state,omitempty"`
	Status          string `json:"status,omitempty"`
	Mode            string `json:"mode,omitempty"`
	ParentSessionID string `json:"parent_session_id,omitempty"`
	ParentNodeID    string `json:"parent_node_id,omitempty"`
	Project         string `json:"project,omitempty"`
	Branch          string `json:"branch,omitempty"`
	Repo            string `json:"repo,omitempty"`
	WorktreePath    string `json:"worktree_path,omitempty"`
	WorktreeBranch  string `json:"worktree_branch,omitempty"`
}

type whoamiProject struct {
	Path       string `json:"path,omitempty"`
	Source     string `json:"source,omitempty"`
	CWD        string `json:"cwd,omitempty"`
	Registered *bool  `json:"registered,omitempty"`
	ID         string `json:"id,omitempty"`
	Name       string `json:"name,omitempty"`
	Root       string `json:"root,omitempty"`
	Remote     string `json:"remote,omitempty"`
	Owner      string `json:"owner,omitempty"`
}

type whoamiReport struct {
	ConnectionMode string         `json:"connection_mode"`
	Daemon         whoamiDaemon   `json:"daemon"`
	Node           *whoamiNode    `json:"node,omitempty"`
	LocalNode      *whoamiNode    `json:"local_node,omitempty"`
	Session        *whoamiSession `json:"session,omitempty"`
	Project        whoamiProject  `json:"project"`
	Warnings       []string       `json:"warnings,omitempty"`
}

func whoamiCmd(ctx context.Context, opts whoamiOptions, args []string, stdout, stderr io.Writer) error {
	fs := newSilentFlagSet("whoami")
	asJSON := fs.Bool("json", false, "output JSON")
	pos, err := parseCLIFlags(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, werr := io.WriteString(stdout, whoamiCmdUsage)
			return werr
		}
		return err
	}
	if len(pos) > 0 {
		return usageErrorf("whoami takes no positional arguments (got %q)", pos[0])
	}

	report, err := inspectWhoami(ctx, opts)
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(report)
	}
	if err := renderWhoamiText(stdout, report); err != nil {
		return err
	}
	for _, warn := range report.Warnings {
		if _, err := fmt.Fprintf(stderr, "warning: %s\n", protocol.PrintableLine(warn)); err != nil {
			return err
		}
	}
	return nil
}

func inspectWhoami(ctx context.Context, opts whoamiOptions) (whoamiReport, error) {
	timeout := opts.timeout
	if timeout <= 0 {
		timeout = whoamiTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	getenv := opts.getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	cwd := opts.cwd
	if cwd == "" {
		cwd, _ = os.Getwd()
	}

	homeDir, _ := config.Dir()
	defaultSocket := daemonctl.IsDefaultSocket(opts.daemonAddr)
	socketPath := opts.daemonAddr
	var sockErr error
	if socketPath == "" {
		socketPath, sockErr = config.SocketPathFor("")
	}

	report := whoamiReport{
		ConnectionMode: "disconnected",
		Daemon: whoamiDaemon{
			Status: "stopped",
			Mode:   "disconnected",
			Socket: socketPath,
			Home:   homeDir,
		},
		Project: whoamiProject{
			CWD: cwd,
		},
	}

	if defaultSocket && homeDir != "" {
		if held, pid := daemonctl.LockStatus(homeDir); held {
			report.Daemon.PID = pid
			report.Daemon.Status = "starting"
		}
	}

	sessionID, sessionSource := envSessionContext(getenv)
	if sessionID != "" {
		report.Session = &whoamiSession{
			ID:              sessionID,
			Source:          sessionSource,
			NodeID:          strings.TrimSpace(getenv("AGENT_MAKO_NODE")),
			Profile:         strings.TrimSpace(getenv("AGENT_MAKO_PROFILE")),
			Mode:            strings.TrimSpace(getenv("AGENT_MAKO_MODE")),
			ParentSessionID: strings.TrimSpace(getenv("AGENT_MAKO_PARENT")),
			ParentNodeID:    strings.TrimSpace(getenv("AGENT_MAKO_PARENT_NODE")),
			Project:         strings.TrimSpace(getenv("AGENT_MAKO_PROJECT")),
		}
	}

	var (
		c       *client.Client
		dialErr error
	)
	if sockErr != nil {
		dialErr = sockErr
	} else if socketPath == "" {
		dialErr = errors.New("daemon socket path unavailable")
	} else {
		c, dialErr = client.Dial(ctx, socketPath)
	}

	if dialErr != nil {
		if !defaultSocket {
			report.Daemon.Status = "unreachable"
		}
		report.Daemon.Error = dialErr.Error()
		fillOfflineWhoami(&report, opts, defaultSocket)
		return report, nil
	}
	defer c.Close()

	daemonMode := "local-socket"
	if !defaultSocket {
		daemonMode = "external-socket"
	}
	localProto := c.Node()
	report.Daemon.Connected = true
	report.Daemon.Status = "running"
	report.Daemon.Mode = daemonMode
	if localProto != nil {
		report.Daemon.Version = localProto.GetVersion()
	}

	nodes, nodesErr := c.Nodes(ctx)
	if nodesErr != nil {
		report.Warnings = append(report.Warnings, fmt.Sprintf("list nodes failed: %v", nodesErr))
	}
	if len(nodes) == 0 && localProto != nil {
		nodes = []*protocol.Node{localProto}
	}

	if report.Session != nil {
		sessions, sessErr := c.Sessions(ctx)
		if sessErr != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf("list sessions failed: %v", sessErr))
		} else {
			var matched *protocol.SessionInfo
			for _, s := range sessions {
				if s.GetId() == report.Session.ID {
					matched = s
					break
				}
			}
			if matched != nil {
				enrichWhoamiSession(report.Session, matched)
			} else {
				report.Session.Live = new(false)
			}
		}
	}

	localNode := nodeToWhoami(localProto, false, "local")
	targetProto, targetNode, warning, err := resolveWhoamiTargetNode(localProto, nodes, opts.nodeRef, nodesErr)
	if err != nil {
		return whoamiReport{}, err
	}
	if warning != "" {
		report.Warnings = append(report.Warnings, warning)
	}

	report.Node = targetNode
	if targetNode != nil && (!targetNode.Resolved || (targetNode.Remote != nil && *targetNode.Remote)) {
		report.LocalNode = localNode
	}
	if targetNode != nil && !targetNode.Resolved {
		report.ConnectionMode = "unresolved"
	} else {
		report.ConnectionMode = classifyWhoamiConnectionMode(defaultSocket, localProto, targetProto)
	}

	isRemote := targetNode != nil && targetNode.Remote != nil && *targetNode.Remote
	applyWhoamiProjectPath(&report.Project, opts.project, isRemote)

	if targetNode == nil || targetNode.Resolved {
		ws, wsErr := c.Workspace(ctx)
		if wsErr != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf("get workspace failed: %v", wsErr))
		} else if ws != nil && report.Project.Path != "" {
			matchWorkspaceProject(&report.Project, ws.GetState(), targetNode, localNode)
		}
	}
	return report, nil
}

func fillOfflineWhoami(report *whoamiReport, opts whoamiOptions, defaultSocket bool) {
	if ref := strings.TrimSpace(opts.nodeRef); ref != "" {
		report.Node = &whoamiNode{
			Ref:          ref,
			Resolved:     false,
			TargetSource: "flag",
		}
	} else if defaultSocket {
		nodeID, name, ok, err := config.ReadIdentity()
		if err != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf("read local config identity: %v", err))
		} else if ok {
			report.Node = &whoamiNode{
				ID:           nodeID,
				ShortID:      short(nodeID),
				Name:         name,
				Resolved:     true,
				Remote:       new(false),
				TargetSource: "config",
			}
		}
	}

	// If an explicit -node flag is unresolved offline and -project looks like a
	// remote path, clean it lexically instead of grounding it on the local host.
	remote := report.Node != nil && !report.Node.Resolved && isRemoteAbsPath(strings.TrimSpace(opts.project))
	applyWhoamiProjectPath(&report.Project, opts.project, remote)
}

func envSessionContext(getenv func(string) string) (id, source string) {
	for _, key := range []string{"AGENT_MAKO_SESSION", "MAKO_SESSION", "MAKO_SESSION_ID"} {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			return v, key
		}
	}
	return "", ""
}

func isLiveSessionState(state string) bool {
	return state == protocol.StateStarting || state == protocol.StateRunning
}

func enrichWhoamiSession(dst *whoamiSession, info *protocol.SessionInfo) {
	live := isLiveSessionState(info.GetState())
	dst.Live = &live
	dst.NodeID = cmp.Or(info.GetNodeId(), dst.NodeID)
	dst.Agent = info.GetAgent()
	dst.Profile = cmp.Or(info.GetProfile(), dst.Profile)
	// The user may have changed its team since the session's environment was set.
	dst.ParentSessionID, dst.ParentNodeID = info.GetParentSessionId(), info.GetParentNodeId()
	switch dst.Mode {
	case "", "main", "subagent":
		dst.Mode = "main"
		if dst.ParentSessionID != "" {
			dst.Mode = "subagent"
		}
	}
	dst.Name = info.GetName()
	dst.Title = info.GetTitle()
	dst.State = info.GetState()
	dst.Status = info.GetStatus()
	dst.Project = cmp.Or(info.GetProject(), dst.Project)
	dst.Branch = info.GetBranch()
	dst.Repo = info.GetRepo()
	if wt := info.GetWorktree(); wt != nil {
		dst.WorktreePath = wt.GetPath()
		dst.WorktreeBranch = wt.GetBranch()
	}
}

func resolveWhoamiTargetNode(local *protocol.Node, nodes []*protocol.Node, nodeRef string, nodesErr error) (*protocol.Node, *whoamiNode, string, error) {
	localID := local.GetId()
	if ref := strings.TrimSpace(nodeRef); ref != "" {
		id, count := resolveNodeRef(localID, nodes, ref)
		switch {
		case count == 1:
			target := findNodeProtoByID(nodes, id)
			if target == nil && id == localID {
				target = local
			}
			isRemote := local != nil && target.GetId() != localID
			return target, nodeToWhoami(target, isRemote, "flag"), "", nil
		case count > 1:
			return nil, nil, "", fmt.Errorf("-node %q names %d nodes; give more of its ID", ref, count)
		default:
			var warning string
			if nodesErr == nil {
				warning = fmt.Sprintf("unknown node %q", ref)
			}
			return nil, &whoamiNode{
				Ref:          ref,
				Resolved:     false,
				TargetSource: "flag",
			}, warning, nil
		}
	}
	target := findNodeProtoByID(nodes, localID)
	if target == nil {
		target = local
	}
	return target, nodeToWhoami(target, false, "local"), "", nil
}

func findNodeProtoByID(nodes []*protocol.Node, id string) *protocol.Node {
	if id == "" {
		return nil
	}
	for _, n := range nodes {
		if n.GetId() == id {
			return n
		}
	}
	return nil
}

func nodeToWhoami(n *protocol.Node, remote bool, targetSource string) *whoamiNode {
	if n == nil {
		return nil
	}
	return &whoamiNode{
		ID:           n.GetId(),
		ShortID:      short(n.GetId()),
		Resolved:     true,
		Name:         n.GetName(),
		Platform:     n.Platform(),
		Version:      n.GetVersion(),
		Revision:     n.GetRevision(),
		Source:       n.GetSource(),
		Addr:         n.GetAddr(),
		Link:         n.GetLink(),
		Via:          n.GetVia(),
		Hops:         n.GetHops(),
		Remote:       new(remote),
		TargetSource: targetSource,
	}
}

func classifyWhoamiConnectionMode(defaultSocket bool, local, target *protocol.Node) string {
	if target == nil || local == nil || target.GetId() == local.GetId() {
		if defaultSocket {
			return "local-socket"
		}
		return "external-socket"
	}
	features := target.GetFeatures()
	if slices.Contains(features, sshremote.FeatureSSHDirect) {
		return "ssh-direct"
	}
	if slices.Contains(features, sshremote.FeatureSSHDaemon) || slices.Contains(features, sshremote.FeatureSSH) {
		return "ssh-daemon"
	}
	if target.GetHops() > 1 || target.GetVia() != "" {
		return "mesh-relay"
	}
	return "mesh"
}

func applyWhoamiProjectPath(dst *whoamiProject, flagProject string, remote bool) {
	resolved, source, err := resolveProjectPath(flagProject, dst.CWD, remote)
	if err != nil {
		raw := strings.TrimSpace(flagProject)
		if raw != "" {
			dst.Source = "flag"
			dst.Path = filepath.Clean(raw)
		} else if dst.CWD != "" {
			dst.Source = "cwd"
			dst.Path = filepath.Clean(dst.CWD)
		}
		return
	}
	dst.Path = resolved
	dst.Source = source
}

func matchWorkspaceProject(dst *whoamiProject, st *protocol.WorkspaceState, target, local *whoamiNode) {
	if dst.Path == "" {
		return
	}
	dst.Registered = new(false)
	if st == nil {
		return
	}
	nodeID := ""
	if target != nil {
		if !target.Resolved {
			return
		}
		nodeID = target.ID
	} else if local != nil {
		nodeID = local.ID
	}
	isRemote := target != nil && target.Remote != nil && *target.Remote
	candidate := dst.Path
	if !isRemote {
		candidate = cleanLocalPath(dst.Path)
	}

	bestLen := -1
	for _, p := range workspace.Projects(st) {
		for _, r := range workspace.Roots(p) {
			for _, key := range workspace.Members(r.GetLocations()) {
				locNode, locPath, ok := workspace.SplitLocation(key)
				if !ok || locPath == "" {
					continue
				}
				if nodeID != "" && locNode != "" && locNode != nodeID {
					continue
				}
				var (
					matched bool
					rootLen int
				)
				if isRemote {
					matched = remotePathWithinRoot(candidate, locPath)
					canonRoot, _ := canonicalRemotePath(locPath)
					rootLen = len(canonRoot)
				} else {
					rootPath := cleanLocalPath(locPath)
					matched = localPathWithinRoot(candidate, rootPath)
					rootLen = len(rootPath)
				}
				if !matched || rootLen <= bestLen {
					continue
				}
				bestLen = rootLen
				name := p.GetName().GetValue()
				if name == "" {
					if isRemote {
						name = remoteBase(locPath)
					} else {
						name = filepath.Base(locPath)
					}
				}
				dst.Registered = new(true)
				dst.ID = p.GetId()
				dst.Name = name
				dst.Root = locPath
				dst.Remote = r.GetRemote().GetValue()
				dst.Owner = r.GetOwner().GetValue()
			}
		}
	}
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isWindowsDrivePath(p string) bool {
	return len(p) >= 2 && isASCIIAlpha(p[0]) && p[1] == ':'
}

func isWindowsUNCPath(p string) bool {
	return len(p) >= 2 && p[0] == '\\' && p[1] == '\\'
}

func isRemoteAbsPath(p string) bool {
	if strings.HasPrefix(p, "/") {
		return true
	}
	if isWindowsUNCPath(p) {
		return true
	}
	return len(p) >= 3 && isWindowsDrivePath(p) && (p[2] == '\\' || p[2] == '/')
}

func canonicalRemotePath(p string) (string, bool) {
	if p == "" {
		return "", false
	}
	if isWindowsDrivePath(p) {
		s := strings.ReplaceAll(p, `\`, `/`)
		drive := strings.ToUpper(s[:2])
		rest := s[2:]
		if rest == "" {
			return drive, true
		}
		return drive + path.Clean(rest), true
	}
	if isWindowsUNCPath(p) {
		s := strings.ReplaceAll(p, `\`, `/`)
		trimmed := strings.TrimLeft(s, "/")
		if trimmed == "" {
			return "//", true
		}
		return "//" + strings.TrimPrefix(path.Clean("/"+trimmed), "/"), true
	}
	if strings.HasPrefix(p, "/") {
		return path.Clean(p), false
	}
	if strings.Contains(p, `\`) {
		return path.Clean(strings.ReplaceAll(p, `\`, `/`)), true
	}
	return path.Clean(p), false
}

func cleanRemotePath(p string) string {
	canon, win := canonicalRemotePath(p)
	if canon == "" {
		return ""
	}
	if win && strings.Contains(p, `\`) {
		return strings.ReplaceAll(canon, `/`, `\`)
	}
	return canon
}

func remotePathWithinRoot(candidate, root string) bool {
	c, cWin := canonicalRemotePath(candidate)
	r, rWin := canonicalRemotePath(root)
	if c == "" || r == "" {
		return false
	}
	if isRemoteAbsPath(candidate) != isRemoteAbsPath(root) {
		return false
	}
	if c == r {
		return true
	}
	if r == "/" {
		return !cWin && strings.HasPrefix(c, "/") && !strings.HasPrefix(c, "//")
	}
	if rWin && len(r) == 3 && r[1] == ':' && r[2] == '/' {
		return strings.HasPrefix(c, r)
	}
	if r == "//" {
		return strings.HasPrefix(c, "//") && len(c) > 2
	}
	return strings.HasPrefix(c, r+"/")
}

func remoteBase(p string) string {
	canon, _ := canonicalRemotePath(p)
	if canon == "" {
		return ""
	}
	return path.Base(canon)
}

func localPathWithinRoot(candidate, root string) bool {
	if candidate == root {
		return true
	}
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func pathWithinRoot(candidate, root string, remote bool) bool {
	if remote {
		return remotePathWithinRoot(candidate, root)
	}
	return localPathWithinRoot(candidate, root)
}

func renderWhoamiText(w io.Writer, r whoamiReport) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "connection:\t%s\n", protocol.PrintableLine(r.ConnectionMode))
	daemonSummary := r.Daemon.Status
	if r.Daemon.Connected {
		daemonSummary = fmt.Sprintf("running (%s)", r.Daemon.Mode)
	}
	if r.Daemon.PID > 0 {
		daemonSummary += fmt.Sprintf(" [pid %d]", r.Daemon.PID)
	}
	fmt.Fprintf(tw, "daemon:\t%s\n", protocol.PrintableLine(daemonSummary))
	if r.Daemon.Socket != "" {
		fmt.Fprintf(tw, "socket:\t%s\n", protocol.PrintableLine(r.Daemon.Socket))
	}
	if r.Daemon.Home != "" {
		fmt.Fprintf(tw, "home:\t%s\n", protocol.PrintableLine(r.Daemon.Home))
	}
	if r.Daemon.Error != "" {
		fmt.Fprintf(tw, "daemon_error:\t%s\n", protocol.PrintableLine(r.Daemon.Error))
	}

	if r.Node != nil {
		fmt.Fprintf(tw, "node:\t%s\n", formatWhoamiNode(r.Node))
	}
	if r.LocalNode != nil {
		fmt.Fprintf(tw, "local_node:\t%s\n", formatWhoamiNode(r.LocalNode))
	}

	if r.Session != nil {
		label := r.Session.ID
		var details []string
		if r.Session.Agent != "" {
			details = append(details, agentspec.Target(r.Session.Agent, r.Session.Profile))
		}
		if r.Session.State != "" {
			details = append(details, r.Session.State)
		} else if r.Session.Live != nil && !*r.Session.Live {
			details = append(details, "not active on daemon")
		} else if r.Session.Live == nil {
			details = append(details, "status unknown")
		}
		if r.Session.Name != "" {
			details = append(details, fmt.Sprintf("name=%s", r.Session.Name))
		}
		if r.Session.Branch != "" {
			details = append(details, fmt.Sprintf("branch=%s", r.Session.Branch))
		}
		if r.Session.NodeID != "" && (r.Node == nil || r.Session.NodeID != r.Node.ID) {
			details = append(details, fmt.Sprintf("node=%s", short(r.Session.NodeID)))
		}
		if r.Session.Project != "" && r.Session.Project != r.Project.Path {
			details = append(details, fmt.Sprintf("project=%s", r.Session.Project))
		}
		if len(details) > 0 {
			label = fmt.Sprintf("%s (%s)", label, strings.Join(details, ", "))
		}
		fmt.Fprintf(tw, "session:\t%s\n", protocol.PrintableLine(label))
	} else {
		fmt.Fprintf(tw, "session:\tnone\n")
	}

	if r.Project.Path != "" {
		var details []string
		if r.Project.Name != "" {
			details = append(details, r.Project.Name)
		}
		if r.Project.Registered != nil {
			if *r.Project.Registered {
				details = append(details, "registered")
			} else {
				details = append(details, "unregistered")
			}
		}
		if r.Project.Source != "" {
			details = append(details, "via "+r.Project.Source)
		}
		line := r.Project.Path
		if len(details) > 0 {
			line = fmt.Sprintf("%s (%s)", line, strings.Join(details, ", "))
		}
		fmt.Fprintf(tw, "project:\t%s\n", protocol.PrintableLine(line))
	}
	return tw.Flush()
}

func formatWhoamiNode(n *whoamiNode) string {
	if !n.Resolved {
		ref := cmp.Or(n.Ref, n.ID, n.Name)
		return protocol.PrintableLine(fmt.Sprintf("%s (unresolved)", ref))
	}
	var base string
	switch {
	case n.Name != "" && n.ID != "":
		base = fmt.Sprintf("%s (%s)", n.Name, n.ID)
	case n.ID != "":
		base = n.ID
	default:
		base = n.Name
	}
	var details []string
	if n.Platform != "" {
		details = append(details, n.Platform)
	}
	if n.Version != "" {
		details = append(details, n.Version)
	}
	if n.Source != "" && n.Source != "self" {
		details = append(details, n.Source)
	}
	if n.Via != "" {
		details = append(details, "via "+short(n.Via))
	}
	if len(details) > 0 {
		return protocol.PrintableLine(fmt.Sprintf("%s [%s]", base, strings.Join(details, ", ")))
	}
	return protocol.PrintableLine(base)
}
