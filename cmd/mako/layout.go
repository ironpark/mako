package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/sys/pathscope"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/workspace"
)

const layoutCmdUsage = `Usage:
  mako layout [show] [--space <space>] [--context <ctx>] [--window <doc>] [--all] [--json]
                                     inspect the active pane tree or a window layout document
  mako layout split [-h|-v|--direction horizontal|vertical] [--ratio 0.5] [--target <pane-or-session>] [--session <session-id>] [--space <space>] [--context <ctx>] [--json]
                                     split a pane horizontally or vertically
  mako layout focus <pane-id|session-id|left|right|up|down|next|prev> [--space <space>] [--context <ctx>] [--json]
                                     focus a pane or session, or move focus directionally
  mako layout zoom [--on|--off|--toggle] [<pane-id|session-id>] [--space <space>] [--context <ctx>] [--json]
                                     maximize or restore a pane within its layout
  mako layout move <src-pane-or-session> <dst-pane-or-target> [--position left|right|top|bottom|tab] [--space <space>] [--context <ctx>] [--json]
                                     move a session or pane into or beside another pane
  mako layout swap <pane-or-session-a> <pane-or-session-b> [--space <space>] [--context <ctx>] [--json]
                                     swap two panes or session tabs in place
  mako layout resize [<pane-or-split-id>] <--ratio <0.1..0.9> | --delta <+/-float>> [--space <space>] [--context <ctx>] [--json]
                                     adjust a pane split ratio absolutely or relatively
`

type layoutPaneJSON struct {
	ID      int                `json:"id"`
	Tabs    []string           `json:"tabs"`
	Active  string             `json:"active,omitempty"`
	Focused bool               `json:"focused"`
	Zoomed  bool               `json:"zoomed"`
	Bounds  workspace.PaneRect `json:"bounds"`
}

type layoutTreeJSON struct {
	ID        int             `json:"id"`
	Kind      string          `json:"kind"` // "pane" or "split"
	PaneID    int             `json:"pane_id,omitempty"`
	Tabs      []string        `json:"tabs,omitempty"`
	Active    string          `json:"active,omitempty"`
	Direction string          `json:"direction,omitempty"` // "horizontal" or "vertical"
	Ratio     float64         `json:"ratio,omitempty"`
	First     *layoutTreeJSON `json:"first,omitempty"`
	Second    *layoutTreeJSON `json:"second,omitempty"`
}

type layoutViewJSON struct {
	Action        string           `json:"action,omitempty"`
	Key           string           `json:"key"`
	SpaceID       string           `json:"space_id"`
	Context       string           `json:"context"`
	Persisted     bool             `json:"persisted"`
	FocusedPane   int              `json:"focused_pane"`
	ZoomedPane    int              `json:"zoomed_pane"`
	Zoomed        bool             `json:"zoomed"`
	ActiveSession string           `json:"active_session,omitempty"`
	OpenedSession string           `json:"opened_session,omitempty"`
	Panes         []layoutPaneJSON `json:"panes"`
	Tree          *layoutTreeJSON  `json:"tree"`
}

type windowLayoutSpaceJSON struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Document string `json:"document"`
}

type windowLayoutViewJSON struct {
	Document  string                  `json:"document"`
	Builtin   bool                    `json:"builtin"`
	Doc       map[string]any          `json:"doc"`
	Documents []string                `json:"documents"`
	Spaces    []windowLayoutSpaceJSON `json:"spaces"`
}

func layoutCmd(ctx context.Context, c *client.Client, nodeID, defaultProject string, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return layoutShowCmd(ctx, c, nodeID, nil, stdout)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "-h", "-help", "--help", "help":
		_, err := io.WriteString(stdout, layoutCmdUsage)
		return err
	case "show", "ls", "list":
		return layoutShowCmd(ctx, c, nodeID, rest, stdout)
	case "split":
		return layoutSplitCmd(ctx, c, nodeID, defaultProject, rest, stdout)
	case "focus":
		return layoutFocusCmd(ctx, c, nodeID, rest, stdout)
	case "zoom":
		return layoutZoomCmd(ctx, c, nodeID, rest, stdout)
	case "move":
		return layoutMoveCmd(ctx, c, nodeID, rest, stdout)
	case "swap":
		return layoutSwapCmd(ctx, c, nodeID, rest, stdout)
	case "resize":
		return layoutResizeCmd(ctx, c, nodeID, rest, stdout)
	default:
		if strings.HasPrefix(sub, "-") {
			return layoutShowCmd(ctx, c, nodeID, args, stdout)
		}
		return usageErrorf("unknown layout subcommand %q (expected show, split, focus, zoom, move, swap, or resize)", sub)
	}
}

// layoutHelpIfRequested checks whether args requests --help/-h for `mako layout`
// or any layout subcommand (respecting subcommand flag definitions, such as `-h`
// being horizontal split on `layout split`, and skipping flag values and `--`).
// This allows `--help` to succeed offline before dialing the daemon.
func layoutHelpIfRequested(args []string, stdout io.Writer) (bool, error) {
	if len(args) == 0 {
		return false, nil
	}
	sub, rest := args[0], args[1:]
	checkSub := func(canonical string, subArgs []string) (bool, error) {
		fs := newCatalogSilentFlagSet("layout "+canonical, "layout", canonical)
		_, err := parseCLIFlags(fs, subArgs)
		if errors.Is(err, flag.ErrHelp) {
			_, werr := io.WriteString(stdout, layoutCmdUsage)
			return true, werr
		}
		return false, nil
	}
	switch sub {
	case "-h", "-help", "--help", "help":
		_, err := io.WriteString(stdout, layoutCmdUsage)
		return true, err
	case "show", "ls", "list":
		return checkSub("show", rest)
	case "split", "focus", "zoom", "move", "swap", "resize":
		return checkSub(sub, rest)
	default:
		if strings.HasPrefix(sub, "-") {
			return checkSub("show", args)
		}
		return false, nil
	}
}

func layoutShowCmd(ctx context.Context, c *client.Client, nodeID string, args []string, stdout io.Writer) error {
	fs := newSilentFlagSet("layout show")
	spaceFlag := fs.String("space", "", "target space ID or name")
	ctxFlag := fs.String("context", "", "target layout context")
	winFlag := fs.String("window", "", "inspect named window layout document")
	allFlag := fs.Bool("all", false, "list all persisted pane layouts")
	asJSON := fs.Bool("json", false, "output JSON")

	var winVisited, ctxVisited bool
	pos, err := parseCLIFlags(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, werr := io.WriteString(stdout, layoutCmdUsage)
			return werr
		}
		return err
	}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "window":
			winVisited = true
		case "context":
			ctxVisited = true
		}
	})
	if len(pos) > 0 {
		return usageErrorf("layout show takes no positional arguments (got %q)", pos[0])
	}
	if err := rejectDirectSSHNode("show", nodeID); err != nil {
		return err
	}

	st, sessions, err := fetchLayoutWorkspaceAndSessions(ctx, c, nodeID)
	if err != nil {
		return err
	}

	if winVisited {
		docName := strings.TrimSpace(*winFlag)
		if docName == "" {
			docName = layoutdoc.DefaultName
		}
		return renderWindowLayoutView(st, docName, *asJSON, stdout)
	}

	envSession, _ := envSessionContext(os.Getenv)

	if *allFlag {
		views, err := collectAllLayoutViews(st, sessions, *spaceFlag, envSession, nodeID)
		if err != nil {
			return err
		}
		if *asJSON {
			return writeIndentedJSON(stdout, views)
		}
		for i, v := range views {
			if i > 0 {
				fmt.Fprintln(stdout)
			}
			if err := renderPaneLayoutText(stdout, v); err != nil {
				return err
			}
		}
		return nil
	}

	key, err := resolveTargetLayoutKey(st, *spaceFlag, *ctxFlag, ctxVisited, envSession)
	if err != nil {
		return err
	}
	root, _, persisted := loadOrSeedPaneLayout(st, key, sessions, nodeID)
	view := buildLayoutViewJSON("", key, root, persisted, envSession, "")
	if *asJSON {
		return writeIndentedJSON(stdout, view)
	}
	return renderPaneLayoutText(stdout, view)
}

func layoutSplitCmd(ctx context.Context, c *client.Client, nodeID, defaultProject string, args []string, stdout io.Writer) error {
	fs := newSilentFlagSet("layout split")
	horiz := fs.Bool("h", false, "split horizontally (side by side)")
	vert := fs.Bool("v", false, "split vertically (top and bottom)")
	direction := fs.String("direction", "", "split direction: horizontal, vertical, left, right, top, bottom")
	ratio := fs.Float64("ratio", 0.5, "split ratio (0.1..0.9)")
	targetFlag := fs.String("target", "", "target pane ID or session ID")
	sessionFlag := fs.String("session", "", "session ID for the new split pane")
	spaceFlag := fs.String("space", "", "target space ID or name")
	ctxFlag := fs.String("context", "", "target layout context")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := parseCLIFlags(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, werr := io.WriteString(stdout, layoutCmdUsage)
			return werr
		}
		return err
	}
	if len(pos) > 0 {
		return usageErrorf("layout split takes no positional arguments (got %q)", pos[0])
	}
	var ctxVisited bool
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "context" {
			ctxVisited = true
		}
	})

	edge, err := resolveSplitEdge(*horiz, *vert, *direction)
	if err != nil {
		return err
	}
	if err := workspace.ValidateSplitRatio(*ratio); err != nil {
		return usageError(err)
	}
	if err := rejectDirectSSHNode("split", nodeID); err != nil {
		return err
	}

	envSession, _ := envSessionContext(os.Getenv)
	targetRef := strings.TrimSpace(*targetFlag)
	sessionRef := strings.TrimSpace(*sessionFlag)

	resolveSplitTarget := func(st *protocol.WorkspaceState, sessions []*protocol.SessionInfo) (string, *workspace.PaneNode, map[string]string, int, *workspace.PaneGroup, error) {
		if targetRef != "" {
			if s := matchLayoutSession(sessions, targetRef); s != nil && isDirectSSHSession(s) {
				return "", nil, nil, 0, nil, rejectDirectSSHSession("split", s)
			}
		}
		if sessionRef != "" {
			if s := matchLayoutSession(sessions, sessionRef); s != nil && isDirectSSHSession(s) {
				return "", nil, nil, 0, nil, rejectDirectSSHSession("split", s)
			}
		}
		hintSession := envSession
		if targetRef != "" {
			if s := matchLayoutSession(sessions, targetRef); s != nil {
				hintSession = s.GetId()
			} else {
				hintSession = targetRef
			}
		} else if sessionRef != "" {
			if matched := matchLayoutSession(sessions, sessionRef); matched != nil {
				hintSession = matched.GetId()
			}
		}

		key, err := resolveTargetLayoutKey(st, *spaceFlag, *ctxFlag, ctxVisited, hintSession)
		if err != nil {
			return "", nil, nil, 0, nil, err
		}
		root, tabNodes, _ := loadOrSeedPaneLayout(st, key, sessions, nodeID)

		var targetGroupID int
		if targetRef != "" {
			gid, _, ok := resolvePaneOrTabInTree(root, sessions, targetRef)
			if !ok {
				if s := matchLayoutSession(sessions, targetRef); s != nil && len(root.Groups()) == 1 && len(root.Groups()[0].Tabs) == 0 {
					g := root.Groups()[0]
					g.Tabs = []string{s.GetId()}
					g.Active = s.GetId()
					tabNodes[s.GetId()] = s.GetNodeId()
					gid = g.ID
				} else {
					return "", nil, nil, 0, nil, notFoundErrorf("unknown target pane or session %q", targetRef)
				}
			}
			targetGroupID = gid
		} else {
			targetGroupID = root.EffectiveFocus(envSession)
		}

		targetGroup := root.FindGroup(targetGroupID)
		if targetGroup == nil {
			return "", nil, nil, 0, nil, notFoundErrorf("unknown target pane %d", targetGroupID)
		}
		return key, root, tabNodes, targetGroupID, targetGroup, nil
	}

	var openedSessionID, openedNodeID string
	if sessionRef == "" {
		st, sessions, err := fetchLayoutWorkspaceAndSessions(ctx, c, nodeID)
		if err != nil {
			return err
		}
		_, _, _, _, targetGroup, err := resolveSplitTarget(st, sessions)
		if err != nil {
			return err
		}
		if len(targetGroup.Tabs) == 0 {
			return errors.New("cannot split an empty pane; start a session first or pass --session")
		}
		openNodeID, openProject, err := resolveSplitSpawnLocation(c, nodeID, defaultProject, targetGroup, sessions)
		if err != nil {
			return err
		}
		if err := rejectDirectSSHNode("split", openNodeID); err != nil {
			return err
		}
		cols, rows := client.WindowSize()
		opened, err := c.Open(ctx, &protocol.OpenSession{
			NodeId:  openNodeID,
			Agent:   agentspec.ShellName,
			Project: openProject,
			Cols:    uint32(cols),
			Rows:    uint32(rows),
		})
		if err != nil {
			return err
		}
		openedSessionID = opened.GetId()
		openedNodeID = cmp.Or(opened.GetNodeId(), openNodeID)
	}

	key, nextRoot, err := mutatePaneLayoutWithCAS(ctx, c, nodeID, func(st *protocol.WorkspaceState, sessions []*protocol.SessionInfo) (string, *workspace.PaneNode, map[string]string, error) {
		key, root, tabNodes, targetGroupID, _, err := resolveSplitTarget(st, sessions)
		if err != nil {
			return "", nil, nil, err
		}
		var splitSessionID string
		if openedSessionID != "" {
			splitSessionID = openedSessionID
			if openedNodeID != "" && !config.IsSSHNodeID(openedNodeID) {
				tabNodes[splitSessionID] = openedNodeID
			}
		} else {
			if s := matchLayoutSession(sessions, sessionRef); s != nil && isDirectSSHSession(s) {
				return "", nil, nil, rejectDirectSSHSession("split", s)
			}
			if g := root.GroupOf(sessionRef); g != nil {
				splitSessionID = sessionRef
			} else if s := matchLayoutSession(sessions, sessionRef); s != nil {
				splitSessionID = s.GetId()
				tabNodes[splitSessionID] = s.GetNodeId()
			} else {
				return "", nil, nil, notFoundErrorf("unknown session %q", sessionRef)
			}
		}
		nextRoot, _, err := workspace.SplitPane(root, targetGroupID, []string{splitSessionID}, splitSessionID, edge, *ratio)
		if err != nil {
			return "", nil, nil, mapPaneMutationError(err)
		}
		return key, nextRoot, tabNodes, nil
	})
	if err != nil {
		if openedSessionID != "" {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			_ = c.Kill(cleanupCtx, &protocol.CloseSession{
				SessionId: openedSessionID,
				NodeId:    openedNodeID,
			})
			cancel()
		}
		return err
	}

	view := buildLayoutViewJSON("split", key, nextRoot, true, envSession, openedSessionID)
	if *asJSON {
		return writeIndentedJSON(stdout, view)
	}
	return renderPaneMutationText(stdout, view)
}

func layoutFocusCmd(ctx context.Context, c *client.Client, nodeID string, args []string, stdout io.Writer) error {
	fs := newSilentFlagSet("layout focus")
	spaceFlag := fs.String("space", "", "target space ID or name")
	ctxFlag := fs.String("context", "", "target layout context")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := parseCLIFlags(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, werr := io.WriteString(stdout, layoutCmdUsage)
			return werr
		}
		return err
	}
	if len(pos) != 1 {
		return usageErrorf("layout focus needs a pane ID, session ID, or direction (left, right, up, down, next, prev)")
	}
	var ctxVisited bool
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "context" {
			ctxVisited = true
		}
	})

	target := strings.TrimSpace(pos[0])
	if target == "" {
		return usageErrorf("layout focus needs a non-empty target")
	}
	if err := rejectDirectSSHNode("focus", nodeID); err != nil {
		return err
	}

	envSession, _ := envSessionContext(os.Getenv)

	key, nextRoot, err := mutatePaneLayoutWithCAS(ctx, c, nodeID, func(st *protocol.WorkspaceState, sessions []*protocol.SessionInfo) (string, *workspace.PaneNode, map[string]string, error) {
		hint := envSession
		if !isFocusDirection(target) {
			if s := matchLayoutSession(sessions, target); s != nil {
				if isDirectSSHSession(s) {
					return "", nil, nil, rejectDirectSSHSession("focus", s)
				}
				hint = s.GetId()
			} else {
				hint = target
			}
		}
		key, err := resolveTargetLayoutKey(st, *spaceFlag, *ctxFlag, ctxVisited, hint)
		if err != nil {
			return "", nil, nil, err
		}
		root, tabNodes, _ := loadOrSeedPaneLayout(st, key, sessions, nodeID)
		base := root.Clone()

		var nextRoot *workspace.PaneNode
		if isFocusDirection(target) {
			fromID := base.EffectiveFocus(envSession)
			toID, err := base.NavigateDirection(fromID, target)
			if err != nil {
				return "", nil, nil, mapPaneMutationError(err)
			}
			nextRoot, err = workspace.FocusPane(base, toID, "")
			if err != nil {
				return "", nil, nil, mapPaneMutationError(err)
			}
		} else if gid, tabID, ok := resolvePaneOrTabInTree(base, sessions, target); ok {
			nextRoot, err = workspace.FocusPane(base, gid, tabID)
			if err != nil {
				return "", nil, nil, mapPaneMutationError(err)
			}
		} else if s := matchLayoutSession(sessions, target); s != nil {
			focusID := base.EffectiveFocus(envSession)
			g := base.FindGroup(focusID)
			if g == nil {
				if groups := base.Groups(); len(groups) > 0 {
					g = groups[0]
				} else {
					base = workspace.NewPaneTree()
					g = base.Groups()[0]
				}
			}
			if !slices.Contains(g.Tabs, s.GetId()) {
				g.Tabs = append(g.Tabs, s.GetId())
			}
			tabNodes[s.GetId()] = s.GetNodeId()
			nextRoot, err = workspace.FocusPane(base, g.ID, s.GetId())
			if err != nil {
				return "", nil, nil, mapPaneMutationError(err)
			}
		} else {
			return "", nil, nil, notFoundErrorf("unknown pane or session %q", target)
		}
		return key, nextRoot, tabNodes, nil
	})
	if err != nil {
		return err
	}
	view := buildLayoutViewJSON("focus", key, nextRoot, true, envSession, "")
	if *asJSON {
		return writeIndentedJSON(stdout, view)
	}
	return renderPaneMutationText(stdout, view)
}

func layoutZoomCmd(ctx context.Context, c *client.Client, nodeID string, args []string, stdout io.Writer) error {
	fs := newSilentFlagSet("layout zoom")
	onFlag := fs.Bool("on", false, "enable pane zoom")
	offFlag := fs.Bool("off", false, "disable pane zoom")
	toggleFlag := fs.Bool("toggle", false, "toggle pane zoom")
	spaceFlag := fs.String("space", "", "target space ID or name")
	ctxFlag := fs.String("context", "", "target layout context")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := parseCLIFlags(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, werr := io.WriteString(stdout, layoutCmdUsage)
			return werr
		}
		return err
	}
	if len(pos) > 1 {
		return usageErrorf("layout zoom takes at most one pane or session target (got %d)", len(pos))
	}
	modeCount := 0
	for _, b := range []bool{*onFlag, *offFlag, *toggleFlag} {
		if b {
			modeCount++
		}
	}
	if modeCount > 1 {
		return usageErrorf("layout zoom accepts only one of --on, --off, or --toggle")
	}
	mode := workspace.ZoomToggle
	switch {
	case *onFlag:
		mode = workspace.ZoomOn
	case *offFlag:
		mode = workspace.ZoomOff
	}

	var ctxVisited bool
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "context" {
			ctxVisited = true
		}
	})
	if err := rejectDirectSSHNode("zoom", nodeID); err != nil {
		return err
	}

	envSession, _ := envSessionContext(os.Getenv)

	key, nextRoot, err := mutatePaneLayoutWithCAS(ctx, c, nodeID, func(st *protocol.WorkspaceState, sessions []*protocol.SessionInfo) (string, *workspace.PaneNode, map[string]string, error) {
		hint := envSession
		if len(pos) == 1 {
			if s := matchLayoutSession(sessions, pos[0]); s != nil {
				if isDirectSSHSession(s) {
					return "", nil, nil, rejectDirectSSHSession("zoom", s)
				}
				hint = s.GetId()
			} else {
				hint = pos[0]
			}
		}
		key, err := resolveTargetLayoutKey(st, *spaceFlag, *ctxFlag, ctxVisited, hint)
		if err != nil {
			return "", nil, nil, err
		}
		root, tabNodes, _ := loadOrSeedPaneLayout(st, key, sessions, nodeID)
		base := root.Clone()

		var targetGroupID int
		if len(pos) == 1 {
			gid, tabID, ok := resolvePaneOrTabInTree(base, sessions, pos[0])
			if !ok {
				return "", nil, nil, notFoundErrorf("unknown pane or session %q", pos[0])
			}
			targetGroupID = gid
			if tabID != "" {
				if g := base.FindGroup(gid); g != nil && slices.Contains(g.Tabs, tabID) {
					g.Active = tabID
				}
			}
		} else if mode != workspace.ZoomOff {
			targetGroupID = base.EffectiveFocus(envSession)
		}

		nextRoot, _, err := workspace.ZoomPane(base, targetGroupID, mode)
		if err != nil {
			return "", nil, nil, mapPaneMutationError(err)
		}
		return key, nextRoot, tabNodes, nil
	})
	if err != nil {
		return err
	}
	view := buildLayoutViewJSON("zoom", key, nextRoot, true, envSession, "")
	if *asJSON {
		return writeIndentedJSON(stdout, view)
	}
	return renderPaneMutationText(stdout, view)
}

func layoutMoveCmd(ctx context.Context, c *client.Client, nodeID string, args []string, stdout io.Writer) error {
	fs := newSilentFlagSet("layout move")
	posFlag := fs.String("position", "tab", "destination position: left, right, top, bottom, or tab")
	spaceFlag := fs.String("space", "", "target space ID or name")
	ctxFlag := fs.String("context", "", "target layout context")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := parseCLIFlags(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, werr := io.WriteString(stdout, layoutCmdUsage)
			return werr
		}
		return err
	}
	if len(pos) != 2 {
		return usageErrorf("layout move requires <src-pane-or-session> and <dst-pane-or-target>")
	}
	edge, err := parseMovePosition(*posFlag)
	if err != nil {
		return err
	}
	var ctxVisited bool
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "context" {
			ctxVisited = true
		}
	})
	if err := rejectDirectSSHNode("move", nodeID); err != nil {
		return err
	}

	envSession, _ := envSessionContext(os.Getenv)

	key, nextRoot, err := mutatePaneLayoutWithCAS(ctx, c, nodeID, func(st *protocol.WorkspaceState, sessions []*protocol.SessionInfo) (string, *workspace.PaneNode, map[string]string, error) {
		for _, ref := range pos {
			if s := matchLayoutSession(sessions, ref); s != nil && isDirectSSHSession(s) {
				return "", nil, nil, rejectDirectSSHSession("move", s)
			}
		}
		hint := envSession
		if s := matchLayoutSession(sessions, pos[1]); s != nil {
			hint = s.GetId()
		} else if s := matchLayoutSession(sessions, pos[0]); s != nil {
			hint = s.GetId()
		}
		key, err := resolveTargetLayoutKey(st, *spaceFlag, *ctxFlag, ctxVisited, hint)
		if err != nil {
			return "", nil, nil, err
		}
		root, tabNodes, _ := loadOrSeedPaneLayout(st, key, sessions, nodeID)

		var moveTabs []string
		var moveActive string
		if srcPaneID, ok := parseExplicitPaneID(root, pos[0]); ok {
			g := root.FindGroup(srcPaneID)
			if len(g.Tabs) == 0 {
				return "", nil, nil, fmt.Errorf("source pane %d has no session tabs to move", srcPaneID)
			}
			moveTabs = slices.Clone(g.Tabs)
			moveActive = g.Active
		} else if _, tabID, ok := resolvePaneOrTabInTree(root, sessions, pos[0]); ok && tabID != "" {
			moveTabs = []string{tabID}
			moveActive = tabID
		} else if s := matchLayoutSession(sessions, pos[0]); s != nil {
			moveTabs = []string{s.GetId()}
			moveActive = s.GetId()
			tabNodes[s.GetId()] = s.GetNodeId()
		} else {
			return "", nil, nil, notFoundErrorf("unknown source pane or session %q", pos[0])
		}

		dstGroupID, _, ok := resolvePaneOrTabInTree(root, sessions, pos[1])
		if !ok {
			return "", nil, nil, notFoundErrorf("unknown destination pane or session %q", pos[1])
		}

		nextRoot, _, err := workspace.MoveToPane(root, moveTabs, moveActive, dstGroupID, edge, 0.5)
		if err != nil {
			return "", nil, nil, mapPaneMutationError(err)
		}
		return key, nextRoot, tabNodes, nil
	})
	if err != nil {
		return err
	}
	view := buildLayoutViewJSON("move", key, nextRoot, true, envSession, "")
	if *asJSON {
		return writeIndentedJSON(stdout, view)
	}
	return renderPaneMutationText(stdout, view)
}

func layoutSwapCmd(ctx context.Context, c *client.Client, nodeID string, args []string, stdout io.Writer) error {
	fs := newSilentFlagSet("layout swap")
	spaceFlag := fs.String("space", "", "target space ID or name")
	ctxFlag := fs.String("context", "", "target layout context")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := parseCLIFlags(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, werr := io.WriteString(stdout, layoutCmdUsage)
			return werr
		}
		return err
	}
	if len(pos) != 2 {
		return usageErrorf("layout swap requires <pane-or-session-a> and <pane-or-session-b>")
	}
	var ctxVisited bool
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "context" {
			ctxVisited = true
		}
	})
	if err := rejectDirectSSHNode("swap", nodeID); err != nil {
		return err
	}

	envSession, _ := envSessionContext(os.Getenv)

	key, nextRoot, err := mutatePaneLayoutWithCAS(ctx, c, nodeID, func(st *protocol.WorkspaceState, sessions []*protocol.SessionInfo) (string, *workspace.PaneNode, map[string]string, error) {
		for _, ref := range pos {
			if s := matchLayoutSession(sessions, ref); s != nil && isDirectSSHSession(s) {
				return "", nil, nil, rejectDirectSSHSession("swap", s)
			}
		}
		hint := envSession
		if s := matchLayoutSession(sessions, pos[0]); s != nil {
			hint = s.GetId()
		}
		key, err := resolveTargetLayoutKey(st, *spaceFlag, *ctxFlag, ctxVisited, hint)
		if err != nil {
			return "", nil, nil, err
		}
		root, tabNodes, _ := loadOrSeedPaneLayout(st, key, sessions, nodeID)

		paneAID, isExplicitPaneA := parseExplicitPaneID(root, pos[0])
		paneBID, isExplicitPaneB := parseExplicitPaneID(root, pos[1])

		var nextRoot *workspace.PaneNode
		if !isExplicitPaneA && !isExplicitPaneB {
			gidA, tabA, okA := resolvePaneOrTabInTree(root, sessions, pos[0])
			if !okA {
				return "", nil, nil, notFoundErrorf("unknown pane or session %q", pos[0])
			}
			gidB, tabB, okB := resolvePaneOrTabInTree(root, sessions, pos[1])
			if !okB {
				return "", nil, nil, notFoundErrorf("unknown pane or session %q", pos[1])
			}
			if tabA != "" && tabB != "" {
				nextRoot, err = workspace.SwapTabs(root, tabA, tabB)
			} else {
				nextRoot, err = workspace.SwapPanes(root, gidA, gidB)
			}
		} else {
			if !isExplicitPaneA {
				gid, _, ok := resolvePaneOrTabInTree(root, sessions, pos[0])
				if !ok {
					return "", nil, nil, notFoundErrorf("unknown pane or session %q", pos[0])
				}
				paneAID = gid
			}
			if !isExplicitPaneB {
				gid, _, ok := resolvePaneOrTabInTree(root, sessions, pos[1])
				if !ok {
					return "", nil, nil, notFoundErrorf("unknown pane or session %q", pos[1])
				}
				paneBID = gid
			}
			nextRoot, err = workspace.SwapPanes(root, paneAID, paneBID)
		}
		if err != nil {
			return "", nil, nil, mapPaneMutationError(err)
		}
		return key, nextRoot, tabNodes, nil
	})
	if err != nil {
		return err
	}
	view := buildLayoutViewJSON("swap", key, nextRoot, true, envSession, "")
	if *asJSON {
		return writeIndentedJSON(stdout, view)
	}
	return renderPaneMutationText(stdout, view)
}

func layoutResizeCmd(ctx context.Context, c *client.Client, nodeID string, args []string, stdout io.Writer) error {
	fs := newSilentFlagSet("layout resize")
	ratioFlag := fs.Float64("ratio", 0, "target split ratio (0.1..0.9)")
	deltaFlag := fs.Float64("delta", 0, "relative split ratio adjustment (+/-float)")
	spaceFlag := fs.String("space", "", "target space ID or name")
	ctxFlag := fs.String("context", "", "target layout context")
	asJSON := fs.Bool("json", false, "output JSON")

	pos, err := parseCLIFlags(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, werr := io.WriteString(stdout, layoutCmdUsage)
			return werr
		}
		return err
	}
	if len(pos) > 1 {
		return usageErrorf("layout resize takes at most one pane or split target (got %d)", len(pos))
	}
	var hasRatio, hasDelta, ctxVisited bool
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "ratio":
			hasRatio = true
		case "delta":
			hasDelta = true
		case "context":
			ctxVisited = true
		}
	})
	if hasRatio == hasDelta {
		return usageErrorf("layout resize requires exactly one of --ratio or --delta")
	}

	var ratioPtr, deltaPtr *float64
	if hasRatio {
		if err := workspace.ValidateSplitRatio(*ratioFlag); err != nil {
			return usageError(err)
		}
		ratioPtr = ratioFlag
	} else {
		if math.IsNaN(*deltaFlag) || math.IsInf(*deltaFlag, 0) {
			return usageErrorf("invalid resize delta %v", *deltaFlag)
		}
		deltaPtr = deltaFlag
	}
	if err := rejectDirectSSHNode("resize", nodeID); err != nil {
		return err
	}

	envSession, _ := envSessionContext(os.Getenv)

	key, nextRoot, err := mutatePaneLayoutWithCAS(ctx, c, nodeID, func(st *protocol.WorkspaceState, sessions []*protocol.SessionInfo) (string, *workspace.PaneNode, map[string]string, error) {
		hint := envSession
		if len(pos) == 1 {
			if s := matchLayoutSession(sessions, pos[0]); s != nil {
				if isDirectSSHSession(s) {
					return "", nil, nil, rejectDirectSSHSession("resize", s)
				}
				hint = s.GetId()
			}
		}
		key, err := resolveTargetLayoutKey(st, *spaceFlag, *ctxFlag, ctxVisited, hint)
		if err != nil {
			return "", nil, nil, err
		}
		root, tabNodes, _ := loadOrSeedPaneLayout(st, key, sessions, nodeID)

		var nextRoot *workspace.PaneNode
		if len(pos) == 0 {
			targetGroupID := root.EffectiveFocus(envSession)
			nextRoot, _, _, err = workspace.ResizePane(root, targetGroupID, ratioPtr, deltaPtr)
		} else {
			ref := strings.TrimSpace(pos[0])
			if rest, ok := strings.CutPrefix(strings.ToLower(ref), "split:"); ok {
				sid, perr := strconv.Atoi(rest)
				if perr != nil || sid <= 0 {
					return "", nil, nil, usageErrorf("invalid split ID %q", ref)
				}
				nextRoot, _, err = workspace.ResizeSplit(root, sid, ratioPtr, deltaPtr)
			} else if gid, _, ok := resolvePaneOrTabInTree(root, sessions, ref); ok {
				nextRoot, _, _, err = workspace.ResizePane(root, gid, ratioPtr, deltaPtr)
			} else if sid, perr := strconv.Atoi(strings.TrimPrefix(ref, "#")); perr == nil && root.SplitNode(sid) != nil {
				nextRoot, _, err = workspace.ResizeSplit(root, sid, ratioPtr, deltaPtr)
			} else {
				return "", nil, nil, notFoundErrorf("unknown pane or split %q", ref)
			}
		}
		if err != nil {
			return "", nil, nil, mapPaneMutationError(err)
		}
		return key, nextRoot, tabNodes, nil
	})
	if err != nil {
		return err
	}
	view := buildLayoutViewJSON("resize", key, nextRoot, true, envSession, "")
	if *asJSON {
		return writeIndentedJSON(stdout, view)
	}
	return renderPaneMutationText(stdout, view)
}

// --- Helpers ---

const maxLayoutCASAttempts = 16

func isDirectSSHSession(s *protocol.SessionInfo) bool {
	if s == nil {
		return false
	}
	return config.IsSSHNodeID(s.GetNodeId()) || s.GetCaps()&protocol.CapDirectSSH != 0
}

func rejectDirectSSHNode(sub, nodeID string) error {
	trimmed := strings.TrimSpace(nodeID)
	if config.IsSSHNodeID(trimmed) {
		return usageErrorf("layout %s does not support direct-SSH node %q; direct-SSH sessions are not persisted in shared workspace layouts", sub, trimmed)
	}
	return nil
}

func rejectDirectSSHSession(sub string, s *protocol.SessionInfo) error {
	if isDirectSSHSession(s) {
		return usageErrorf("layout %s does not support direct-SSH session %q; direct-SSH sessions are not persisted in shared workspace layouts", sub, s.GetId())
	}
	return nil
}

func isRemoteWorkspaceNode(c *client.Client, nodeID string) bool {
	if nodeID == "" || config.IsSSHNodeID(nodeID) {
		return false
	}
	return c != nil && c.Node() != nil && nodeID != c.Node().GetId()
}

func isRemoteSessionNode(c *client.Client, targetNode string) bool {
	if targetNode == "" {
		return false
	}
	if config.IsSSHNodeID(targetNode) {
		return true
	}
	return c != nil && c.Node() != nil && targetNode != c.Node().GetId()
}

func isLayoutCASConflict(err error) bool {
	if coded, ok := errors.AsType[*protocol.CodedError](err); ok {
		return coded.Code == protocol.CodeChanged
	}
	return false
}

func mutatePaneLayoutWithCAS(
	ctx context.Context,
	c *client.Client,
	nodeID string,
	apply func(st *protocol.WorkspaceState, sessions []*protocol.SessionInfo) (key string, nextRoot *workspace.PaneNode, tabNodes map[string]string, err error),
) (string, *workspace.PaneNode, error) {
	for attempt := range maxLayoutCASAttempts {
		st, sessions, err := fetchLayoutWorkspaceAndSessions(ctx, c, nodeID)
		if err != nil {
			return "", nil, err
		}
		key, nextRoot, tabNodes, err := apply(st, sessions)
		if err != nil {
			return "", nil, err
		}
		expectedClock := workspace.ExpectedLayoutClock(st, key)
		err = savePaneLayout(ctx, c, nodeID, key, nextRoot, tabNodes, expectedClock)
		if err == nil {
			return key, nextRoot, nil
		}
		if !isLayoutCASConflict(err) || attempt == maxLayoutCASAttempts-1 {
			return "", nil, err
		}
	}
	return "", nil, errors.New("layout changed concurrently; please retry")
}

func fetchLayoutWorkspaceAndSessions(ctx context.Context, c *client.Client, nodeID string) (*protocol.WorkspaceState, []*protocol.SessionInfo, error) {
	var (
		ws  *protocol.Workspace
		err error
	)
	if isRemoteWorkspaceNode(c, nodeID) {
		ws, err = c.WorkspaceOf(ctx, nodeID)
	} else {
		ws, err = c.Workspace(ctx)
	}
	if err != nil {
		return nil, nil, err
	}
	sessions, err := c.Sessions(ctx)
	if err != nil {
		return nil, nil, err
	}
	st := ws.GetState()
	if st == nil {
		st = &protocol.WorkspaceState{}
	}
	return st, sessions, nil
}

var testSavePaneLayoutHook func(key string) error

func savePaneLayout(ctx context.Context, c *client.Client, nodeID, key string, root *workspace.PaneNode, tabNodes map[string]string, expectedClock *protocol.HLC) error {
	if testSavePaneLayoutHook != nil {
		if err := testSavePaneLayoutHook(key); err != nil {
			return err
		}
	}
	docBytes, err := workspace.MarshalPaneTree(root)
	if err != nil {
		return err
	}
	keptNodes := map[string]string{}
	for _, t := range root.Tabs() {
		if n := tabNodes[t]; n != "" && !config.IsSSHNodeID(n) {
			keptNodes[t] = n
		}
	}
	if len(keptNodes) == 0 {
		keptNodes = nil
	}
	delta := &protocol.WorkspaceState{
		Layouts: map[string]*protocol.LayoutEntry{
			key: {
				Doc:      docBytes,
				TabNodes: keptNodes,
				Clock:    expectedClock,
			},
		},
	}
	toNode := ""
	if isRemoteWorkspaceNode(c, nodeID) {
		toNode = nodeID
	}
	_, err = c.SetWorkspace(ctx, &protocol.Workspace{
		State:  delta,
		ToNode: toNode,
	})
	return err
}

func resolveSpaceID(st *protocol.WorkspaceState, spaceRef string) (string, error) {
	ref := strings.TrimSpace(spaceRef)
	if ref == "" || strings.EqualFold(ref, workspace.AllSpaceID) {
		return workspace.AllSpaceID, nil
	}
	for _, sp := range workspace.Spaces(st) {
		if sp.GetId() == ref {
			return sp.GetId(), nil
		}
	}
	for _, sp := range workspace.Spaces(st) {
		if strings.EqualFold(sp.GetName().GetValue(), ref) {
			return sp.GetId(), nil
		}
	}
	return "", notFoundErrorf("unknown space %q", ref)
}

func resolveContextRef(st *protocol.WorkspaceState, ctxRef string) string {
	ref := strings.TrimSpace(ctxRef)
	if ref == "" {
		return ""
	}
	if projRef, ok := strings.CutPrefix(ref, "project:"); ok {
		for _, p := range workspace.Projects(st) {
			if p.GetId() == projRef {
				return "project:" + p.GetId()
			}
		}
		for _, p := range workspace.Projects(st) {
			if strings.EqualFold(p.GetName().GetValue(), projRef) {
				return "project:" + p.GetId()
			}
		}
		return ref
	}
	for _, p := range workspace.Projects(st) {
		if p.GetId() == ref || strings.EqualFold(p.GetName().GetValue(), ref) {
			return "project:" + p.GetId()
		}
	}
	return ref
}

func visibleLayoutKeys(st *protocol.WorkspaceState, filterSpaceID string) []string {
	var keys []string
	for k := range st.GetLayouts() {
		if workspace.Layout(st, k) == nil {
			continue
		}
		normKey := k
		if !strings.Contains(normKey, "|") {
			normKey = workspace.LayoutKey(normKey, "")
		}
		sp, _ := workspace.SplitLayoutKey(normKey)
		if filterSpaceID != "" && sp != filterSpaceID {
			continue
		}
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func resolveTargetLayoutKey(st *protocol.WorkspaceState, spaceFlag, ctxFlag string, ctxExplicit bool, hintSession string) (string, error) {
	rawSpace := strings.TrimSpace(spaceFlag)
	if sp, inlineCtx, hasBar := strings.Cut(rawSpace, "|"); hasBar && !ctxExplicit {
		spaceID, err := resolveSpaceID(st, sp)
		if err != nil {
			return "", err
		}
		return workspace.LayoutKey(spaceID, resolveContextRef(st, inlineCtx)), nil
	}

	var spaceID string
	if rawSpace != "" {
		var err error
		spaceID, err = resolveSpaceID(st, rawSpace)
		if err != nil {
			return "", err
		}
	}

	if ctxExplicit {
		if spaceID == "" {
			spaceID = workspace.AllSpaceID
		}
		return workspace.LayoutKey(spaceID, resolveContextRef(st, ctxFlag)), nil
	}

	candidates := visibleLayoutKeys(st, spaceID)
	if hintSession != "" {
		for _, k := range candidates {
			entry := workspace.Layout(st, k)
			if tree, err := workspace.ParsePaneTree(entry.GetDoc()); err == nil && tree.GroupOf(hintSession) != nil {
				return normalizeStoredLayoutKey(k), nil
			}
		}
	}

	if spaceID != "" {
		whole := workspace.LayoutKey(spaceID, "")
		if workspace.Layout(st, whole) != nil {
			return whole, nil
		}
		if len(candidates) == 1 {
			return normalizeStoredLayoutKey(candidates[0]), nil
		}
		return whole, nil
	}

	allWhole := workspace.LayoutKey(workspace.AllSpaceID, "")
	if workspace.Layout(st, allWhole) != nil {
		return allWhole, nil
	}
	if def := st.GetDefaultSpace().GetValue(); def != "" {
		defWhole := workspace.LayoutKey(def, "")
		if workspace.Layout(st, defWhole) != nil {
			return defWhole, nil
		}
	}
	if len(candidates) > 0 {
		return normalizeStoredLayoutKey(candidates[0]), nil
	}
	return allWhole, nil
}

func normalizeStoredLayoutKey(k string) string {
	if !strings.Contains(k, "|") {
		return workspace.LayoutKey(k, "")
	}
	return k
}

func loadOrSeedPaneLayout(st *protocol.WorkspaceState, key string, sessions []*protocol.SessionInfo, nodeID string) (*workspace.PaneNode, map[string]string, bool) {
	tabNodes := map[string]string{}
	for _, s := range sessions {
		if s.GetId() != "" && s.GetNodeId() != "" && !config.IsSSHNodeID(s.GetNodeId()) {
			tabNodes[s.GetId()] = s.GetNodeId()
		}
	}

	entry := workspace.Layout(st, key)
	if entry == nil {
		if sp, ctx := workspace.SplitLayoutKey(key); ctx == "" {
			entry = workspace.Layout(st, sp)
		}
	}
	if entry != nil {
		maps.Copy(tabNodes, entry.GetTabNodes())
		if tree, err := workspace.ParsePaneTree(entry.GetDoc()); err == nil {
			return tree, tabNodes, true
		}
	}

	// Precompute GUI-equivalent section IDs and repository owners so unpersisted
	// layouts only seed sessions belonging to the target space and project context.
	projs := workspace.Projects(st)
	sectionByID := make(map[string]string, len(sessions))
	ownersBySec := map[string][]string{}
	for _, p := range projs {
		for _, r := range workspace.Roots(p) {
			if o := r.GetOwner().GetValue(); o != "" && !slices.Contains(ownersBySec[p.GetId()], o) {
				ownersBySec[p.GetId()] = append(ownersBySec[p.GetId()], o)
			}
		}
	}
	for _, s := range sessions {
		if s.GetId() == "" {
			continue
		}
		sec := sessionSectionID(projs, s)
		sectionByID[s.GetId()] = sec
		if o := s.GetOwner(); o != "" && sec != "" && !slices.Contains(ownersBySec[sec], o) {
			ownersBySec[sec] = append(ownersBySec[sec], o)
		}
	}

	tree := workspace.NewPaneTree()
	g := tree.Groups()[0]
	for _, s := range sessions {
		if s.GetId() == "" || s.GetParentSessionId() != "" {
			continue
		}
		if config.IsSSHNodeID(s.GetNodeId()) || s.GetCaps()&protocol.CapDirectSSH != 0 {
			continue
		}
		if nodeID != "" && s.GetNodeId() != nodeID {
			continue
		}
		state := s.GetState()
		if state != protocol.StateRunning && state != protocol.StateStarting {
			continue
		}
		sec := sectionByID[s.GetId()]
		if !sessionMatchesLayoutKey(st, projs, key, s, sec, ownersBySec[sec]) {
			continue
		}
		g.Tabs = append(g.Tabs, s.GetId())
		if g.Active == "" {
			g.Active = s.GetId()
		}
	}
	return tree, tabNodes, false
}

// sessionSectionID mirrors internal/app/gui.sectionID so CLI layout seeding
// classifies every session into the exact same project/sidebar section as the GUI.
func sessionSectionID(projs []*protocol.ProjectEntry, s *protocol.SessionInfo) string {
	node := s.GetNodeId()
	dir := s.GetProject()
	repo := s.GetRepo()
	remote := s.GetRemote()

	bestProj := ""
	bestDepth := -1
	for _, p := range projs {
		for _, r := range workspace.Roots(p) {
			for _, locKey := range workspace.Members(r.GetLocations()) {
				locNode, locPath, ok := workspace.SplitLocation(locKey)
				if ok && locNode == node && pathscope.Covers(locPath, dir, repo) && len(locPath) > bestDepth {
					bestProj = p.GetId()
					bestDepth = len(locPath)
				}
			}
		}
	}
	if bestDepth >= 0 {
		return bestProj
	}
	if remote != "" {
		atKey := workspace.LocationKey(node, cmp.Or(repo, dir))
		claims := 0
		remoteProj := ""
		for _, p := range projs {
			for _, r := range workspace.Roots(p) {
				if !strings.EqualFold(r.GetRemote().GetValue(), remote) {
					continue
				}
				claims++
				if !p.GetNoJoin().GetValue() && !slices.Contains(workspace.Members(r.GetDeclined()), atKey) {
					remoteProj = p.GetId()
				}
			}
		}
		if claims == 1 && remoteProj != "" {
			return remoteProj
		}
	}

	projFolder := cmp.Or(repo, dir)
	var impKey string
	if remote != "" {
		impKey = "repo:" + remote
	} else {
		impKey = workspace.LocationKey(node, projFolder)
	}
	for _, p := range projs {
		if p.GetId() == impKey {
			return "free:" + impKey
		}
	}
	return impKey
}

// sectionSpaceID mirrors internal/app/gui.spaceSet.placeOf to determine which
// custom space owns section sec. When no custom spaces exist, it returns AllSpaceID.
func sectionSpaceID(st *protocol.WorkspaceState, sec string, owners []string) string {
	spaces := workspace.Spaces(st)
	if len(spaces) == 0 {
		return workspace.AllSpaceID
	}
	for _, sp := range spaces {
		if slices.Contains(workspace.SpaceProjects(st, sp), sec) {
			return sp.GetId()
		}
	}
	for _, sp := range spaces {
		if slices.Contains(workspace.SpaceHidden(st, sp), sec) {
			continue
		}
		spOwners := workspace.Members(sp.GetOwners())
		hasMatch := slices.ContainsFunc(owners, func(o string) bool {
			return slices.ContainsFunc(spOwners, func(so string) bool {
				return strings.EqualFold(o, so)
			})
		})
		if hasMatch {
			return sp.GetId()
		}
	}
	def := st.GetDefaultSpace().GetValue()
	for _, sp := range spaces {
		if sp.GetId() == def {
			return sp.GetId()
		}
	}
	return spaces[0].GetId()
}

func sessionMatchesLayoutKey(st *protocol.WorkspaceState, projs []*protocol.ProjectEntry, key string, s *protocol.SessionInfo, sec string, owners []string) bool {
	spaceID, ctxStr := workspace.SplitLayoutKey(key)
	if spaceID != "" && spaceID != workspace.AllSpaceID {
		if sectionSpaceID(st, sec, owners) != spaceID {
			return false
		}
	}
	if ctxStr == "" {
		return true
	}
	targetSec, ok := strings.CutPrefix(ctxStr, "project:")
	if !ok {
		return sec == ctxStr
	}
	if sec == targetSec {
		return true
	}
	// If targetSec names no registered project ID, also accept an exact folder path match.
	isRegisteredID := slices.ContainsFunc(projs, func(p *protocol.ProjectEntry) bool { return p.GetId() == targetSec })
	if !isRegisteredID && targetSec != "" && cmp.Or(s.GetRepo(), s.GetProject()) == targetSec {
		return true
	}
	return false
}

func collectAllLayoutViews(st *protocol.WorkspaceState, sessions []*protocol.SessionInfo, spaceFlag, envSession, nodeID string) ([]layoutViewJSON, error) {
	var filterSpace string
	if strings.TrimSpace(spaceFlag) != "" {
		var err error
		filterSpace, err = resolveSpaceID(st, spaceFlag)
		if err != nil {
			return nil, err
		}
	}
	keys := visibleLayoutKeys(st, filterSpace)
	if len(keys) == 0 {
		defSpace := cmp.Or(filterSpace, workspace.AllSpaceID)
		defKey := workspace.LayoutKey(defSpace, "")
		root, _, persisted := loadOrSeedPaneLayout(st, defKey, sessions, nodeID)
		return []layoutViewJSON{buildLayoutViewJSON("", defKey, root, persisted, envSession, "")}, nil
	}
	seen := map[string]bool{}
	var out []layoutViewJSON
	for _, k := range keys {
		norm := normalizeStoredLayoutKey(k)
		if seen[norm] {
			continue
		}
		seen[norm] = true
		root, _, persisted := loadOrSeedPaneLayout(st, norm, sessions, nodeID)
		out = append(out, buildLayoutViewJSON("", norm, root, persisted, envSession, ""))
	}
	return out, nil
}

func parseExplicitPaneID(root *workspace.PaneNode, ref string) (int, bool) {
	s := strings.TrimSpace(ref)
	lower := strings.ToLower(s)
	switch {
	case strings.HasPrefix(lower, "pane:"):
		id, err := strconv.Atoi(s[len("pane:"):])
		if err == nil && root.FindGroup(id) != nil {
			return id, true
		}
	case strings.HasPrefix(lower, "#"):
		id, err := strconv.Atoi(s[1:])
		if err == nil && root.FindGroup(id) != nil {
			return id, true
		}
	case strings.HasPrefix(lower, "g") && len(s) > 1:
		id, err := strconv.Atoi(s[1:])
		if err == nil && root.FindGroup(id) != nil {
			return id, true
		}
	default:
		if id, err := strconv.Atoi(s); err == nil && root.FindGroup(id) != nil {
			return id, true
		}
	}
	return 0, false
}

func resolvePaneOrTabInTree(root *workspace.PaneNode, sessions []*protocol.SessionInfo, ref string) (groupID int, tabID string, ok bool) {
	ref = strings.TrimSpace(ref)
	if ref == "" || root == nil {
		return 0, "", false
	}
	if pid, isPane := parseExplicitPaneID(root, ref); isPane {
		return pid, "", true
	}
	if g := root.GroupOf(ref); g != nil {
		return g.ID, ref, true
	}
	if s := matchLayoutSession(sessions, ref); s != nil {
		if g := root.GroupOf(s.GetId()); g != nil {
			return g.ID, s.GetId(), true
		}
	}
	// Unique prefix match against tabs present in root.
	var matchedTab string
	var matchedGroup int
	matches := 0
	for _, g := range root.Groups() {
		for _, t := range g.Tabs {
			if strings.HasPrefix(t, ref) {
				matchedTab = t
				matchedGroup = g.ID
				matches++
			}
		}
	}
	if matches == 1 {
		return matchedGroup, matchedTab, true
	}
	return 0, "", false
}

func matchLayoutSession(sessions []*protocol.SessionInfo, ref string) *protocol.SessionInfo {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil
	}
	for _, s := range sessions {
		if s.GetId() == ref {
			return s
		}
	}
	var byName []*protocol.SessionInfo
	for _, s := range sessions {
		if s.GetName() != "" && s.GetName() == ref {
			byName = append(byName, s)
		}
	}
	if len(byName) == 1 {
		return byName[0]
	}
	var byPrefix []*protocol.SessionInfo
	for _, s := range sessions {
		if strings.HasPrefix(s.GetId(), ref) {
			byPrefix = append(byPrefix, s)
		}
	}
	if len(byPrefix) == 1 {
		return byPrefix[0]
	}
	return nil
}

func isFocusDirection(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "left", "right", "up", "down", "top", "bottom", "next", "prev", "previous":
		return true
	default:
		return false
	}
}

func resolveSplitEdge(horiz, vert bool, dir string) (workspace.PaneEdge, error) {
	if horiz && vert {
		return "", usageErrorf("cannot combine -h and -v")
	}
	d := strings.ToLower(strings.TrimSpace(dir))
	if d != "" {
		switch d {
		case "horizontal", "horiz", "h", "right":
			if vert {
				return "", usageErrorf("cannot combine -v with --direction %s", dir)
			}
			return workspace.PaneEdgeRight, nil
		case "left":
			if vert {
				return "", usageErrorf("cannot combine -v with --direction %s", dir)
			}
			return workspace.PaneEdgeLeft, nil
		case "vertical", "vert", "v", "bottom", "down":
			if horiz {
				return "", usageErrorf("cannot combine -h with --direction %s", dir)
			}
			return workspace.PaneEdgeBottom, nil
		case "top", "up":
			if horiz {
				return "", usageErrorf("cannot combine -h with --direction %s", dir)
			}
			return workspace.PaneEdgeTop, nil
		default:
			return "", usageErrorf("unsupported split direction %q (use horizontal, vertical, left, right, top, or bottom)", dir)
		}
	}
	if vert {
		return workspace.PaneEdgeBottom, nil
	}
	return workspace.PaneEdgeRight, nil
}

func parseMovePosition(pos string) (workspace.PaneEdge, error) {
	switch strings.ToLower(strings.TrimSpace(pos)) {
	case "", "tab", "center":
		return workspace.PaneEdgeTab, nil
	case "left":
		return workspace.PaneEdgeLeft, nil
	case "right":
		return workspace.PaneEdgeRight, nil
	case "top", "up":
		return workspace.PaneEdgeTop, nil
	case "bottom", "down":
		return workspace.PaneEdgeBottom, nil
	default:
		return "", usageErrorf("unsupported move position %q (use left, right, top, bottom, or tab)", pos)
	}
}

func resolveSplitSpawnLocation(c *client.Client, nodeID, defaultProject string, targetGroup *workspace.PaneGroup, sessions []*protocol.SessionInfo) (string, string, error) {
	if targetGroup != nil && targetGroup.Active != "" {
		for _, s := range sessions {
			if s.GetId() == targetGroup.Active {
				targetNode := cmp.Or(nodeID, s.GetNodeId())
				proj := s.GetProject()
				if strings.TrimSpace(defaultProject) != "" {
					remote := isRemoteSessionNode(c, targetNode)
					p, _, err := resolveProjectPath(defaultProject, "", remote)
					if err != nil {
						return "", "", err
					}
					proj = p
				}
				return targetNode, proj, nil
			}
		}
	}
	remote := isRemoteSessionNode(c, nodeID)
	if remote && strings.TrimSpace(defaultProject) == "" {
		return nodeID, "", nil
	}
	proj, _, err := resolveProjectPath(defaultProject, "", remote)
	if err != nil {
		return "", "", err
	}
	return nodeID, proj, nil
}

func mapPaneMutationError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, workspace.ErrPaneNotFound), errors.Is(err, workspace.ErrSplitNotFound):
		return wrapNotFoundError(err)
	case errors.Is(err, workspace.ErrInvalidRatio), errors.Is(err, workspace.ErrInvalidPosition):
		return usageError(err)
	default:
		return err
	}
}

func viewFocusedPane(root *workspace.PaneNode, envSession string) int {
	if root == nil {
		return 0
	}
	if root.Focused > 0 && root.FindGroup(root.Focused) != nil {
		return root.Focused
	}
	return root.EffectiveFocus(envSession)
}

func buildLayoutViewJSON(action, key string, root *workspace.PaneNode, persisted bool, envSession, openedSession string) layoutViewJSON {
	if root == nil {
		root = workspace.NewPaneTree()
	}
	spaceID, context := workspace.SplitLayoutKey(key)
	focusID := viewFocusedPane(root, envSession)
	zoomID := root.Zoomed
	if zoomID != 0 && root.FindGroup(zoomID) == nil {
		zoomID = 0
	}

	rects := root.Rects()
	rectByGroup := make(map[int]workspace.PaneRect, len(rects))
	for _, r := range rects {
		rectByGroup[r.GroupID] = r
	}

	groups := root.Groups()
	panes := make([]layoutPaneJSON, 0, len(groups))
	var activeSession string
	for _, g := range groups {
		tabs := slices.Clone(g.Tabs)
		if tabs == nil {
			tabs = []string{}
		}
		isFocused := g.ID == focusID
		if isFocused {
			activeSession = g.Active
		}
		panes = append(panes, layoutPaneJSON{
			ID:      g.ID,
			Tabs:    tabs,
			Active:  g.Active,
			Focused: isFocused,
			Zoomed:  zoomID != 0 && g.ID == zoomID,
			Bounds:  rectByGroup[g.ID],
		})
	}

	return layoutViewJSON{
		Action:        action,
		Key:           key,
		SpaceID:       spaceID,
		Context:       context,
		Persisted:     persisted,
		FocusedPane:   focusID,
		ZoomedPane:    zoomID,
		Zoomed:        zoomID != 0,
		ActiveSession: activeSession,
		OpenedSession: openedSession,
		Panes:         panes,
		Tree:          buildLayoutTreeNodeJSON(root),
	}
}

func buildLayoutTreeNodeJSON(n *workspace.PaneNode) *layoutTreeJSON {
	if n == nil {
		return nil
	}
	if n.Group != nil {
		tabs := slices.Clone(n.Group.Tabs)
		if tabs == nil {
			tabs = []string{}
		}
		return &layoutTreeJSON{
			ID:     n.ID,
			Kind:   "pane",
			PaneID: n.Group.ID,
			Tabs:   tabs,
			Active: n.Group.Active,
		}
	}
	dir := "horizontal"
	if n.Vertical {
		dir = "vertical"
	}
	ratio := n.Ratio
	if ratio <= 0 || ratio >= 1 {
		ratio = 0.5
	}
	return &layoutTreeJSON{
		ID:        n.ID,
		Kind:      "split",
		Direction: dir,
		Ratio:     ratio,
		First:     buildLayoutTreeNodeJSON(n.First),
		Second:    buildLayoutTreeNodeJSON(n.Second),
	}
}

func renderPaneLayoutText(w io.Writer, v layoutViewJSON) error {
	header := fmt.Sprintf("layout: %s (space=%s", v.Key, v.SpaceID)
	if v.Context != "" {
		header += fmt.Sprintf(", context=%s", v.Context)
	}
	header += fmt.Sprintf(", panes=%d, focused=%d", len(v.Panes), v.FocusedPane)
	if v.Zoomed {
		header += fmt.Sprintf(", zoomed=%d", v.ZoomedPane)
	}
	header += ")"
	if _, err := fmt.Fprintln(w, header); err != nil {
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "PANE\tFLAGS\tACTIVE\tTABS\tBOUNDS")
	for _, p := range v.Panes {
		var flags []string
		if p.Focused {
			flags = append(flags, "focused")
		}
		if p.Zoomed {
			flags = append(flags, "zoomed")
		}
		flagStr := "-"
		if len(flags) > 0 {
			flagStr = strings.Join(flags, ",")
		}
		active := cmp.Or(p.Active, "-")
		tabs := "-"
		if len(p.Tabs) > 0 {
			tabs = strings.Join(p.Tabs, ",")
		}
		bounds := fmt.Sprintf("%.2f,%.2f %.2fx%.2f", p.Bounds.X, p.Bounds.Y, p.Bounds.W, p.Bounds.H)
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\n", p.ID, flagStr, active, tabs, bounds)
	}
	return tw.Flush()
}

func renderPaneMutationText(w io.Writer, v layoutViewJSON) error {
	return renderPaneLayoutText(w, v)
}

func renderWindowLayoutView(st *protocol.WorkspaceState, docName string, asJSON bool, stdout io.Writer) error {
	entry := workspace.WindowLayout(st, docName)
	var docMap map[string]any
	builtin := false
	if entry != nil {
		if err := json.Unmarshal(entry.GetDoc(), &docMap); err != nil {
			return fmt.Errorf("decode window layout %q: %w", docName, err)
		}
	} else if docName == layoutdoc.DefaultName {
		raw, _ := json.Marshal(layoutdoc.Default())
		_ = json.Unmarshal(raw, &docMap)
		builtin = true
	} else {
		return notFoundErrorf("unknown window layout document %q", docName)
	}

	docs := []string{}
	for name := range st.GetWindowLayouts() {
		if workspace.WindowLayout(st, name) != nil {
			docs = append(docs, name)
		}
	}
	slices.Sort(docs)

	spaces := []windowLayoutSpaceJSON{}
	for _, sp := range workspace.Spaces(st) {
		spaces = append(spaces, windowLayoutSpaceJSON{
			ID:       sp.GetId(),
			Name:     sp.GetName().GetValue(),
			Document: cmp.Or(sp.GetLayout().GetValue(), layoutdoc.DefaultName),
		})
	}

	view := windowLayoutViewJSON{
		Document:  docName,
		Builtin:   builtin,
		Doc:       docMap,
		Documents: docs,
		Spaces:    spaces,
	}
	if asJSON {
		return writeIndentedJSON(stdout, view)
	}
	label := docName
	if builtin {
		label += " (builtin)"
	}
	if _, err := fmt.Fprintf(stdout, "window layout: %s\n", label); err != nil {
		return err
	}
	return writeIndentedJSON(stdout, view.Doc)
}
