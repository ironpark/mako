package main

import (
	"cmp"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/mesh/daemonctl"
	"github.com/ironpark/mako/internal/mesh/daemonlock"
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

type whoamiOptions struct {
	daemonAddr string
	nodeRef    string
	project    string
	cwd        string
	getenv     func(string) string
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
	Name         string `json:"name,omitempty"`
	Platform     string `json:"platform,omitempty"`
	Version      string `json:"version,omitempty"`
	Revision     int64  `json:"revision,omitempty"`
	Source       string `json:"source,omitempty"`
	Addr         string `json:"addr,omitempty"`
	Link         string `json:"link,omitempty"`
	Via          string `json:"via,omitempty"`
	Hops         uint32 `json:"hops,omitempty"`
	Remote       bool   `json:"remote"`
	TargetSource string `json:"target_source,omitempty"`
}

type whoamiSession struct {
	ID              string `json:"id"`
	Source          string `json:"source"`
	Live            bool   `json:"live"`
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
	Registered bool   `json:"registered"`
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
}

func whoamiCmd(ctx context.Context, opts whoamiOptions, args []string, stdout, stderr io.Writer) error {
	for _, a := range args {
		if a == "-h" || a == "--help" || a == "help" {
			_, err := io.WriteString(stdout, whoamiCmdUsage)
			return err
		}
	}
	fs := flag.NewFlagSet("whoami", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "output JSON")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("whoami takes no positional arguments (got %q)", pos[0])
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
	return renderWhoamiText(stdout, report)
}

func inspectWhoami(ctx context.Context, opts whoamiOptions) (whoamiReport, error) {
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
	if socketPath == "" {
		socketPath, _ = config.SocketPath("")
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
		if pid, ok := daemonlock.LockPID(homeDir); ok {
			report.Daemon.PID = pid
			report.Daemon.Status = "starting"
		} else if daemonlock.DirLockHeld(homeDir) {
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

	dialCtx, dialCancel := context.WithTimeout(ctx, 2*time.Second)
	c, dialErr := client.Dial(dialCtx, opts.daemonAddr)
	dialCancel()

	if dialErr != nil {
		if !defaultSocket {
			report.Daemon.Status = "unreachable"
		}
		report.Daemon.Error = dialErr.Error()
		fillOfflineWhoami(&report, opts, getenv)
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

	nodes, _ := c.Nodes(ctx)
	if len(nodes) == 0 && localProto != nil {
		nodes = []*protocol.Node{localProto}
	}

	if report.Session != nil {
		if sessions, err := c.Sessions(ctx); err == nil {
			for _, s := range sessions {
				if s.GetId() == report.Session.ID {
					enrichWhoamiSession(report.Session, s)
					break
				}
			}
		}
	}

	targetProto, targetSource, err := resolveWhoamiTargetNode(localProto, nodes, opts.nodeRef, report.Session, getenv)
	if err != nil {
		return whoamiReport{}, err
	}

	localNode := nodeToWhoami(localProto, false, "local")
	isRemote := targetProto != nil && localProto != nil && targetProto.GetId() != localProto.GetId()
	targetNode := nodeToWhoami(targetProto, isRemote, targetSource)
	report.Node = targetNode
	if isRemote {
		report.LocalNode = localNode
	}
	report.ConnectionMode = classifyWhoamiConnectionMode(defaultSocket, localProto, targetProto)

	resolveWhoamiProjectPath(&report.Project, opts.project, report.Session, getenv, isRemote)
	if ws, err := c.Workspace(ctx); err == nil && ws != nil {
		matchWorkspaceProject(&report.Project, ws.GetState(), targetNode, localNode)
	}
	return report, nil
}

func fillOfflineWhoami(report *whoamiReport, opts whoamiOptions, getenv func(string) string) {
	var cfgNodeID, cfgNodeName string
	if cfg, err := config.Load(); err == nil && cfg != nil {
		cfgNodeID = cfg.NodeID
		cfgNodeName = cfg.Name
	}

	switch {
	case strings.TrimSpace(opts.nodeRef) != "":
		ref := strings.TrimSpace(opts.nodeRef)
		report.Node = &whoamiNode{
			ID:           ref,
			ShortID:      short(ref),
			Remote:       cfgNodeID != "" && ref != cfgNodeID && ref != cfgNodeName,
			TargetSource: "flag",
		}
	case strings.TrimSpace(getenv("AGENT_MAKO_NODE")) != "":
		ref := strings.TrimSpace(getenv("AGENT_MAKO_NODE"))
		report.Node = &whoamiNode{
			ID:           ref,
			ShortID:      short(ref),
			Name:         matchNameIfSame(ref, cfgNodeID, cfgNodeName),
			Remote:       cfgNodeID != "" && ref != cfgNodeID,
			TargetSource: "env",
		}
	case cfgNodeID != "" || cfgNodeName != "":
		report.Node = &whoamiNode{
			ID:           cfgNodeID,
			ShortID:      short(cfgNodeID),
			Name:         cfgNodeName,
			TargetSource: "config",
		}
	}

	isRemote := report.Node != nil && report.Node.Remote
	resolveWhoamiProjectPath(&report.Project, opts.project, report.Session, getenv, isRemote)
}

func matchNameIfSame(ref, cfgID, cfgName string) string {
	if ref != "" && ref == cfgID {
		return cfgName
	}
	return ""
}

func envSessionContext(getenv func(string) string) (id, source string) {
	for _, key := range []string{"AGENT_MAKO_SESSION", "MAKO_SESSION", "MAKO_SESSION_ID"} {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			return v, key
		}
	}
	return "", ""
}

func enrichWhoamiSession(dst *whoamiSession, info *protocol.SessionInfo) {
	dst.Live = true
	dst.NodeID = cmp.Or(info.GetNodeId(), dst.NodeID)
	dst.Agent = info.GetAgent()
	dst.Profile = cmp.Or(info.GetProfile(), dst.Profile)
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

func resolveWhoamiTargetNode(local *protocol.Node, nodes []*protocol.Node, nodeRef string, sess *whoamiSession, getenv func(string) string) (*protocol.Node, string, error) {
	if ref := strings.TrimSpace(nodeRef); ref != "" {
		if local != nil && ref == local.GetId() {
			return local, "flag", nil
		}
		id, count := matchNode(nodes, ref)
		switch {
		case count == 1:
			return findNodeProtoByID(nodes, id), "flag", nil
		case count > 1:
			return nil, "", fmt.Errorf("-node %q matches %d nodes, provide a longer ID prefix", ref, count)
		default:
			return nil, "", fmt.Errorf("unknown node %q", ref)
		}
	}
	if sess != nil && sess.NodeID != "" {
		if n := findNodeProtoByID(nodes, sess.NodeID); n != nil {
			source := "env"
			if sess.Live {
				source = "session"
			}
			return n, source, nil
		}
	}
	if ref := strings.TrimSpace(getenv("AGENT_MAKO_NODE")); ref != "" {
		if id, count := matchNode(nodes, ref); count == 1 {
			return findNodeProtoByID(nodes, id), "env", nil
		}
	}
	return local, "local", nil
}

func findNodeProtoByID(nodes []*protocol.Node, id string) *protocol.Node {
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
		Name:         n.GetName(),
		Platform:     n.Platform(),
		Version:      n.GetVersion(),
		Revision:     n.GetRevision(),
		Source:       n.GetSource(),
		Addr:         n.GetAddr(),
		Link:         n.GetLink(),
		Via:          n.GetVia(),
		Hops:         n.GetHops(),
		Remote:       remote,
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

func resolveWhoamiProjectPath(dst *whoamiProject, flagProject string, sess *whoamiSession, getenv func(string) string, remote bool) {
	var raw string
	switch {
	case strings.TrimSpace(flagProject) != "":
		raw = strings.TrimSpace(flagProject)
		dst.Source = "flag"
	case strings.TrimSpace(getenv("AGENT_MAKO_PROJECT")) != "":
		raw = strings.TrimSpace(getenv("AGENT_MAKO_PROJECT"))
		dst.Source = "env"
	case sess != nil && sess.Project != "":
		raw = sess.Project
		dst.Source = "session"
	case dst.CWD != "":
		raw = dst.CWD
		dst.Source = "cwd"
	}
	if raw == "" {
		return
	}
	if remote && strings.HasPrefix(raw, "/") {
		dst.Path = filepath.ToSlash(filepath.Clean(raw))
		return
	}
	if abs, err := filepath.Abs(expandHome(raw)); err == nil {
		dst.Path = filepath.Clean(abs)
	} else {
		dst.Path = filepath.Clean(raw)
	}
}

func matchWorkspaceProject(dst *whoamiProject, st *protocol.WorkspaceState, target, local *whoamiNode) {
	if st == nil || dst.Path == "" {
		return
	}
	nodeID := ""
	if target != nil {
		nodeID = target.ID
	} else if local != nil {
		nodeID = local.ID
	}
	isRemote := target != nil && target.Remote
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
				rootPath := locPath
				if !isRemote {
					rootPath = cleanLocalPath(locPath)
				} else {
					rootPath = cleanRemotePath(locPath)
				}
				if !pathWithinRoot(candidate, rootPath, isRemote) {
					continue
				}
				if len(rootPath) <= bestLen {
					continue
				}
				bestLen = len(rootPath)
				name := p.GetName().GetValue()
				if name == "" {
					name = filepath.Base(locPath)
				}
				dst.Registered = true
				dst.ID = p.GetId()
				dst.Name = name
				dst.Root = locPath
				dst.Remote = r.GetRemote().GetValue()
				dst.Owner = r.GetOwner().GetValue()
			}
		}
	}
}

func cleanRemotePath(p string) string {
	if strings.HasPrefix(p, "/") {
		return strings.TrimSuffix(filepath.ToSlash(filepath.Clean(p)), "/")
	}
	return filepath.Clean(p)
}

func pathWithinRoot(candidate, root string, remote bool) bool {
	if remote && strings.HasPrefix(candidate, "/") && strings.HasPrefix(root, "/") {
		c := cleanRemotePath(candidate)
		r := cleanRemotePath(root)
		if c == r {
			return true
		}
		if r == "" {
			return strings.HasPrefix(c, "/")
		}
		return strings.HasPrefix(c, r+"/")
	}
	if candidate == root {
		return true
	}
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func renderWhoamiText(w io.Writer, r whoamiReport) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "connection:\t%s\n", r.ConnectionMode)
	daemonSummary := r.Daemon.Status
	if r.Daemon.Connected {
		daemonSummary = fmt.Sprintf("running (%s)", r.Daemon.Mode)
	}
	if r.Daemon.PID > 0 {
		daemonSummary += fmt.Sprintf(" [pid %d]", r.Daemon.PID)
	}
	fmt.Fprintf(tw, "daemon:\t%s\n", daemonSummary)
	if r.Daemon.Socket != "" {
		fmt.Fprintf(tw, "socket:\t%s\n", r.Daemon.Socket)
	}
	if r.Daemon.Home != "" {
		fmt.Fprintf(tw, "home:\t%s\n", r.Daemon.Home)
	}
	if r.Daemon.Error != "" {
		fmt.Fprintf(tw, "daemon_error:\t%s\n", protocol.Printable(r.Daemon.Error))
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
		} else if !r.Session.Live {
			details = append(details, "not active on daemon")
		}
		if r.Session.Name != "" {
			details = append(details, fmt.Sprintf("name=%s", r.Session.Name))
		}
		if r.Session.Branch != "" {
			details = append(details, fmt.Sprintf("branch=%s", r.Session.Branch))
		}
		if len(details) > 0 {
			label = fmt.Sprintf("%s (%s)", label, strings.Join(details, ", "))
		}
		fmt.Fprintf(tw, "session:\t%s\n", protocol.Printable(label))
	} else {
		fmt.Fprintf(tw, "session:\tnone\n")
	}

	if r.Project.Path != "" {
		label := r.Project.Path
		var details []string
		if r.Project.Name != "" {
			details = append(details, r.Project.Name)
		}
		if r.Project.Registered {
			details = append(details, "registered")
		} else {
			details = append(details, "unregistered")
		}
		if r.Project.Source != "" {
			details = append(details, "via "+r.Project.Source)
		}
		fmt.Fprintf(tw, "project:\t%s (%s)\n", protocol.Printable(label), strings.Join(details, ", "))
	}
	return tw.Flush()
}

func formatWhoamiNode(n *whoamiNode) string {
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
		return protocol.Printable(fmt.Sprintf("%s [%s]", base, strings.Join(details, ", ")))
	}
	return protocol.Printable(base)
}
