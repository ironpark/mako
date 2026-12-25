package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const clientCmdUsage = `Usage:
  mako client [list] [--json]
  mako client action [--client <id|name>] [--json] <action> [args...]

Inspect connected UI clients and trigger opt-in UI actions on a desktop client.

Supported actions (requires "Allow remote control" in Settings ▸ Permissions):
  focus-session <session-id>   focus a session tab in the desktop window
  zoom-pane                    maximize the focused split pane
  unzoom-pane                  restore split panes from zoom
  toggle-zoom                  toggle zoom on the focused split pane
  switch-space <space>         switch sidebar space by name, ID, index, or "all"
  open-settings [section]      open Settings (optionally at a section)
  open-palette [query]         open the command palette (optionally with query)
  focus-window                 bring the Mako desktop window to the front
`

type clientJSON struct {
	ClientID             string   `json:"client_id"`
	ClientName           string   `json:"client_name"`
	Kind                 string   `json:"kind"`
	Hostname             string   `json:"hostname,omitempty"`
	PID                  int64    `json:"pid,omitempty"`
	NodeID               string   `json:"node_id,omitempty"`
	Version              string   `json:"version,omitempty"`
	RemoteControlEnabled bool     `json:"remote_control_enabled"`
	Focused              bool     `json:"focused,omitempty"`
	ActiveSpace          string   `json:"active_space,omitempty"`
	ActiveSessionID      string   `json:"active_session_id,omitempty"`
	Zoomed               bool     `json:"zoomed"`
	ConnectedAt          string   `json:"connected_at,omitempty"`
	SupportedActions     []string `json:"supported_actions,omitempty"`
}

type clientListOutputJSON struct {
	Clients []clientJSON `json:"clients"`
}

type clientActionOutputJSON struct {
	OK      bool        `json:"ok"`
	Action  string      `json:"action"`
	Message string      `json:"message,omitempty"`
	Client  *clientJSON `json:"client,omitempty"`
}

func toClientJSON(c *protocol.ConnectedClientInfo) clientJSON {
	if c == nil {
		return clientJSON{}
	}
	var connectedAt string
	if t := protocol.TimeOf(c.GetConnectedAt()); !t.IsZero() {
		connectedAt = t.UTC().Format(time.RFC3339)
	}
	return clientJSON{
		ClientID:             c.GetClientId(),
		ClientName:           c.GetClientName(),
		Kind:                 c.GetKind(),
		Hostname:             c.GetHostname(),
		PID:                  c.GetPid(),
		NodeID:               c.GetNodeId(),
		Version:              c.GetVersion(),
		RemoteControlEnabled: c.GetRemoteControlEnabled(),
		Focused:              c.GetFocused(),
		ActiveSpace:          c.GetActiveSpace(),
		ActiveSessionID:      c.GetActiveSessionId(),
		Zoomed:               c.GetZoomed(),
		ConnectedAt:          connectedAt,
		SupportedActions:     slices.Clone(c.GetSupportedActions()),
	}
}

func hasHelpFlagBeforeDashDash(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == "-h" || a == "--help" {
			return true
		}
	}
	return false
}

// tryClientHelp intercepts `mako client` help requests offline before run()
// connects to or auto-starts makod.
func tryClientHelp(args []string, stdout io.Writer) (bool, error) {
	if len(args) == 0 {
		return false, nil
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "-h", "--help":
		_, err := io.WriteString(stdout, clientCmdUsage)
		return true, err
	case "help":
		if len(rest) > 0 {
			switch rest[0] {
			case "list", "ls":
				return true, clientListCmd(context.Background(), nil, "", []string{"--help"}, stdout)
			case "action", "act":
				return true, clientActionCmd(context.Background(), nil, "", []string{"--help"}, stdout)
			}
		}
		_, err := io.WriteString(stdout, clientCmdUsage)
		return true, err
	case "list", "ls":
		if hasHelpFlagBeforeDashDash(rest) {
			return true, clientListCmd(context.Background(), nil, "", []string{"--help"}, stdout)
		}
	case "action", "act":
		if hasHelpFlagBeforeDashDash(rest) {
			return true, clientActionCmd(context.Background(), nil, "", []string{"--help"}, stdout)
		}
	default:
		if strings.HasPrefix(sub, "-") && hasHelpFlagBeforeDashDash(args) {
			return true, clientListCmd(context.Background(), nil, "", []string{"--help"}, stdout)
		}
	}
	return false, nil
}

func clientCmd(ctx context.Context, c *client.Client, nodeID string, args []string, stdout io.Writer) error {
	if handled, err := tryClientHelp(args, stdout); handled {
		return err
	}
	if len(args) == 0 {
		return clientListCmd(ctx, c, nodeID, nil, stdout)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list", "ls":
		return clientListCmd(ctx, c, nodeID, rest, stdout)
	case "action", "act":
		return clientActionCmd(ctx, c, nodeID, rest, stdout)
	default:
		if strings.HasPrefix(sub, "-") {
			return clientListCmd(ctx, c, nodeID, args, stdout)
		}
		return fmt.Errorf("unknown client command %q (expected list or action)", sub)
	}
}

func clientListCmd(ctx context.Context, c *client.Client, nodeID string, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("client list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	jsonOut := fs.Bool("json", false, "output JSON")

	pos, err := parseInterleaved(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return writeFlagUsage(stdout, "Usage: mako client [list] [--json]", fs)
		}
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("client list takes no positional arguments (got %q)", pos[0])
	}

	res, err := c.ListConnectedClients(ctx, &protocol.ListConnectedClients{NodeId: nodeID})
	if err != nil {
		return err
	}
	clients := res.GetClients()
	if *jsonOut {
		items := make([]clientJSON, len(clients))
		for i, cl := range clients {
			items[i] = toClientJSON(cl)
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(clientListOutputJSON{Clients: items})
	}

	if len(clients) == 0 {
		fmt.Fprintln(stdout, "no connected UI clients")
		return nil
	}

	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tKIND\tREMOTE\tSPACE\tSESSION\tZOOMED\tHOST")
	for _, cl := range clients {
		remote := "off"
		if cl.GetRemoteControlEnabled() {
			remote = "on"
		}
		zoomed := "no"
		if cl.GetZoomed() {
			zoomed = "yes"
		}
		host := cl.GetHostname()
		if cl.GetPid() > 0 {
			if host != "" {
				host = fmt.Sprintf("%s (pid %d)", host, cl.GetPid())
			} else {
				host = fmt.Sprintf("pid %d", cl.GetPid())
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			cl.GetClientId(),
			cl.GetClientName(),
			cl.GetKind(),
			remote,
			cmp.Or(cl.GetActiveSpace(), "-"),
			cmp.Or(cl.GetActiveSessionId(), "-"),
			zoomed,
			cmp.Or(host, "-"),
		)
	}
	return tw.Flush()
}

func clientActionCmd(ctx context.Context, c *client.Client, nodeID string, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("client action", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	clientFlag := fs.String("client", "", "target client ID or name")
	jsonOut := fs.Bool("json", false, "output JSON")

	pos, err := parseInterleaved(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return writeFlagUsage(stdout, "Usage: mako client action [--client <id|name>] [--json] <action> [args...]", fs)
		}
		return err
	}
	if len(pos) == 0 {
		return &exitCodeError{
			code: 2,
			msg:  "usage: mako client action [--client <id|name>] [--json] <action> [args...]",
		}
	}

	action, actionArgs := pos[0], pos[1:]
	canon, err := protocol.ValidateClientAction(action, actionArgs)
	if err != nil {
		return err
	}

	res, err := c.TriggerClientAction(ctx, &protocol.TriggerClientAction{
		NodeId: nodeID,
		Client: strings.TrimSpace(*clientFlag),
		Action: canon,
		Args:   actionArgs,
	})
	if err != nil {
		return err
	}

	if *jsonOut {
		var cl *clientJSON
		if res.GetClient() != nil {
			cj := toClientJSON(res.GetClient())
			cl = &cj
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(clientActionOutputJSON{
			OK:      res.GetOk(),
			Action:  res.GetAction(),
			Message: res.GetMessage(),
			Client:  cl,
		})
	}

	clientLabel := ""
	if res.GetClient() != nil && res.GetClient().GetClientId() != "" {
		clientLabel = " [" + res.GetClient().GetClientId() + "]"
	}
	fmt.Fprintf(stdout, "%s%s\n", cmp.Or(res.GetMessage(), res.GetAction()), clientLabel)
	return nil
}
