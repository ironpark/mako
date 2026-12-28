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
	"os/signal"
	"strings"
	"text/tabwriter"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/apicatalog"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const apiCmdUsage = `Usage:
  mako api list [--json] [--offline] [--filter <substr>]
  mako api describe <method> [--json] [--offline]
  mako api call [--node <node>] [--stream] [--limit <n>] [--timeout <dur>] <method> [json-body | @path | -]

Inspect live makod RPC methods, request/response schemas, enum values, and
examples at runtime, or invoke any daemon RPC directly with JSON.
`

type apiCmdOptions struct {
	daemonAddr string
	autoStart  bool
	nodeRef    string
	dial       func(ctx context.Context) (*client.Client, error)
}

func (o apiCmdOptions) connect(ctx context.Context, stderr io.Writer) (*client.Client, error) {
	if o.dial != nil {
		return o.dial(ctx)
	}
	return dialOrStartDaemon(ctx, o.daemonAddr, o.autoStart, stderr)
}

func apiCmd(ctx context.Context, opts apiCmdOptions, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return apiListCmd(ctx, opts, nil, stdout, stderr)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "-h", "--help":
		_, err := io.WriteString(stdout, apiCmdUsage)
		return err
	case "help":
		if len(rest) > 0 {
			switch rest[0] {
			case "list", "ls":
				return apiListCmd(ctx, opts, []string{"--help"}, stdout, stderr)
			case "describe", "desc", "show":
				return apiDescribeCmd(ctx, opts, []string{"--help"}, stdout, stderr)
			case "call", "invoke":
				return apiCallCmd(ctx, opts, []string{"--help"}, stdin, stdout, stderr)
			}
		}
		_, err := io.WriteString(stdout, apiCmdUsage)
		return err
	case "list", "ls":
		return apiListCmd(ctx, opts, rest, stdout, stderr)
	case "describe", "desc", "show":
		return apiDescribeCmd(ctx, opts, rest, stdout, stderr)
	case "call", "invoke":
		return apiCallCmd(ctx, opts, rest, stdin, stdout, stderr)
	default:
		if strings.HasPrefix(sub, "-") {
			return apiListCmd(ctx, opts, args, stdout, stderr)
		}
		return fmt.Errorf("unknown api command %q (expected list, describe, or call)", sub)
	}
}

type apiListEntryJSON struct {
	Name              string                    `json:"name"`
	MessageName       string                    `json:"message_name"`
	RequestFullName   string                    `json:"request_full_name"`
	RequestTag        int                       `json:"request_tag"`
	ResponseMessage   string                    `json:"response_message,omitempty"`
	Responses         []apicatalog.ResponseSpec `json:"responses,omitempty"`
	Mode              apicatalog.Mode           `json:"mode"`
	MinRevision       int64                     `json:"min_revision"`
	RoutedMinRevision int64                     `json:"routed_min_revision,omitempty"`
	Category          string                    `json:"category"`
	Summary           string                    `json:"summary"`
	Routed            bool                      `json:"routed"`
	LocalOnly         bool                      `json:"local_only,omitempty"`
	Supported         *bool                     `json:"supported,omitempty"`
}

type apiListOutputJSON struct {
	Daemon  apicatalog.DaemonCompatibility `json:"daemon"`
	Methods []apiListEntryJSON             `json:"methods"`
}

func inspectAPIDaemonCompat(ctx context.Context, opts apiCmdOptions, offline bool, stderr io.Writer) (apicatalog.DaemonCompatibility, bool, error) {
	compat := apicatalog.DaemonCompatibility{
		Offline:        offline,
		ClientRevision: protocol.Revision,
	}
	if offline {
		return compat, false, nil
	}
	c, err := opts.connect(ctx, stderr)
	if err != nil {
		return compat, false, err
	}
	defer c.Close()

	localNode := c.Node()
	node := localNode
	routed := false
	if strings.TrimSpace(opts.nodeRef) != "" {
		targetID, rerr := resolveNode(ctx, c, opts.nodeRef)
		if rerr != nil {
			return compat, false, rerr
		}
		routed = localNode == nil || localNode.GetId() == "" || targetID != localNode.GetId()
		if nodes, nerr := c.Nodes(ctx); nerr == nil {
			for _, n := range nodes {
				if n.GetId() == targetID {
					node = n
					break
				}
			}
		}
	}
	compat.Connected = true
	if node != nil {
		compat.NodeID = node.GetId()
		compat.NodeName = node.GetName()
		compat.Version = node.GetVersion()
		compat.DaemonRevision = node.GetRevision()
	}
	return compat, routed, nil
}

func apiMethodSupported(m *apicatalog.Method, rev int64, routed bool) bool {
	if routed && (!m.Routed || m.LocalOnly) {
		return false
	}
	return m.SupportedForCall(rev, routed)
}

func apiListCmd(ctx context.Context, opts apiCmdOptions, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("api list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	jsonOut := fs.Bool("json", false, "output JSON")
	offline := fs.Bool("offline", false, "inspect built-in schema catalog without connecting to makod")
	filter := fs.String("filter", "", "filter methods by substring")

	pos, err := parseInterleaved(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return writeFlagUsage(stdout, "Usage: mako api list [--json] [--offline] [--filter <substr>]", fs)
		}
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("api list takes no positional arguments (got %q; use --filter <substr>)", pos[0])
	}

	compat, routed, err := inspectAPIDaemonCompat(ctx, opts, *offline, stderr)
	if err != nil {
		return err
	}

	methods := apicatalog.Filter(*filter)
	if *jsonOut {
		entries := make([]apiListEntryJSON, len(methods))
		for i, m := range methods {
			var sup *bool
			if compat.Connected {
				v := apiMethodSupported(m, compat.DaemonRevision, routed)
				sup = &v
			}
			entries[i] = apiListEntryJSON{
				Name:              m.Name,
				MessageName:       m.MessageName,
				RequestFullName:   m.RequestFullName,
				RequestTag:        m.RequestTag,
				ResponseMessage:   m.ResponseMessage,
				Responses:         m.Responses,
				Mode:              m.Mode,
				MinRevision:       m.MinRevision,
				RoutedMinRevision: m.RoutedMinRevision,
				Category:          m.Category,
				Summary:           m.Summary,
				Routed:            m.Routed,
				LocalOnly:         m.LocalOnly,
				Supported:         sup,
			}
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(apiListOutputJSON{
			Daemon:  compat,
			Methods: entries,
		})
	}

	if compat.Connected {
		fmt.Fprintf(stdout, "Daemon: %s (%s)  version=%s  revision=%d  (cli revision=%d)\n\n",
			cmp.Or(compat.NodeName, "makod"), shortID(compat.NodeID), cmp.Or(compat.Version, "unknown"), compat.DaemonRevision, compat.ClientRevision)
	} else {
		fmt.Fprintf(stdout, "Daemon: offline  (cli revision=%d)\n\n", compat.ClientRevision)
	}

	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "METHOD\tMESSAGES\tMODE\tMIN_REV\tSUPPORTED\tSUMMARY")
	for _, m := range methods {
		resp := cmp.Or(m.ResponseMessage, "-")
		sup := "-"
		if compat.Connected {
			if apiMethodSupported(m, compat.DaemonRevision, routed) {
				sup = "yes"
			} else {
				sup = "no"
			}
		}
		revLabel := fmt.Sprintf("r%d", m.MinRevision)
		if m.RoutedMinRevision > m.MinRevision {
			revLabel = fmt.Sprintf("r%d (routed r%d)", m.MinRevision, m.RoutedMinRevision)
		}
		fmt.Fprintf(tw, "%s\t%s -> %s\t%s\t%s\t%s\t%s\n",
			m.Name, m.MessageName, resp, m.Mode, revLabel, sup, m.Summary)
	}
	return tw.Flush()
}

func apiDescribeCmd(ctx context.Context, opts apiCmdOptions, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("api describe", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	jsonOut := fs.Bool("json", false, "output JSON")
	offline := fs.Bool("offline", false, "describe method without connecting to makod")

	pos, err := parseInterleaved(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return writeFlagUsage(stdout, "Usage: mako api describe <method> [--json] [--offline]", fs)
		}
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: mako api describe <method> [--json] [--offline]")
	}

	m, err := apicatalog.Resolve(pos[0])
	if err != nil {
		return err
	}

	compat, routed, err := inspectAPIDaemonCompat(ctx, opts, *offline, stderr)
	if err != nil {
		return err
	}
	if compat.Connected {
		v := apiMethodSupported(m, compat.DaemonRevision, routed)
		compat.Supported = &v
	}

	desc := apicatalog.DescribeMethod(m, compat)
	if *jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(desc)
	}

	printMethodDescriptionText(stdout, desc)
	return nil
}

func printMethodDescriptionText(w io.Writer, d apicatalog.MethodDescription) {
	respNames := make([]string, 0, len(d.Responses))
	for _, r := range d.Responses {
		respNames = append(respNames, fmt.Sprintf("%s (tag %d)", r.MessageName, r.Tag))
	}
	respLabel := "none"
	if len(respNames) > 0 {
		respLabel = strings.Join(respNames, ", ")
	}

	fmt.Fprintf(w, "Method:      %s (%s, tag %d)\n", d.Name, d.MessageName, d.RequestTag)
	fmt.Fprintf(w, "Response:    %s\n", respLabel)
	fmt.Fprintf(w, "Mode:        %s\n", d.Mode)
	fmt.Fprintf(w, "Category:    %s\n", d.Category)
	if d.RoutedMinRevision > d.MinRevision {
		fmt.Fprintf(w, "Min Rev:     r%d (routed: r%d)\n", d.MinRevision, d.RoutedMinRevision)
	} else {
		fmt.Fprintf(w, "Min Rev:     r%d\n", d.MinRevision)
	}
	scope := "local daemon"
	if d.LocalOnly {
		scope = "local socket only"
	} else if d.Routed {
		scope = "mesh-routed (supports --node / node_id)"
	}
	fmt.Fprintf(w, "Routing:     %s\n", scope)
	if d.Daemon.Connected && d.Daemon.Supported != nil {
		status := "supported"
		if !*d.Daemon.Supported {
			status = "UNSUPPORTED"
		}
		fmt.Fprintf(w, "Live Status: %s on %s (version %s, revision r%d)\n",
			status, cmp.Or(d.Daemon.NodeName, d.Daemon.NodeID, "makod"), cmp.Or(d.Daemon.Version, "unknown"), d.Daemon.DaemonRevision)
	} else {
		fmt.Fprintf(w, "Live Status: offline (CLI revision r%d)\n", d.Daemon.ClientRevision)
	}
	fmt.Fprintf(w, "Summary:     %s\n", d.Summary)

	fmt.Fprintf(w, "\nRequest Schema (%s):\n", d.Request.FullName)
	printMessageFieldsTable(w, d.Request)

	for _, rs := range d.ResponseSchemas {
		fmt.Fprintf(w, "\nResponse Schema (%s):\n", rs.FullName)
		printMessageFieldsTable(w, rs)
	}

	if len(d.NestedMessages) > 0 {
		fmt.Fprintln(w, "\nNested Messages:")
		for _, nm := range d.NestedMessages {
			fmt.Fprintf(w, "\n  %s (%s):\n", nm.Name, nm.FullName)
			printMessageFieldsTableIndented(w, nm, "    ")
		}
	}

	if len(d.Enums) > 0 {
		fmt.Fprintln(w, "\nEnums:")
		for _, ed := range d.Enums {
			vals := make([]string, len(ed.Values))
			for i, v := range ed.Values {
				vals[i] = fmt.Sprintf("%s=%d", v.Name, v.Number)
			}
			fmt.Fprintf(w, "  %s (%s): %s\n", ed.Name, ed.FullName, strings.Join(vals, ", "))
		}
	}

	fmt.Fprintf(w, "\nExample:\n  %s\n", d.ExampleCommand)
}

func printMessageFieldsTable(w io.Writer, doc apicatalog.MessageDoc) {
	printMessageFieldsTableIndented(w, doc, "  ")
}

func printMessageFieldsTableIndented(w io.Writer, doc apicatalog.MessageDoc, indent string) {
	if len(doc.Fields) == 0 {
		fmt.Fprintf(w, "%s(empty message)\n", indent)
		return
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintf(tw, "%sFIELD\tJSON\tTAG\tTYPE\tNOTES\n", indent)
	for _, f := range doc.Fields {
		var notes []string
		if f.Optional {
			notes = append(notes, "optional")
		}
		if f.Oneof != "" {
			notes = append(notes, "oneof:"+f.Oneof)
		}
		fmt.Fprintf(tw, "%s%s\t%s\t%d\t%s\t%s\n",
			indent, f.Name, f.JSONName, f.Number, f.Type, strings.Join(notes, ", "))
	}
	_ = tw.Flush()
}

func apiCallCmd(ctx context.Context, opts apiCmdOptions, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("api call", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	nodeFlag := fs.String("node", "", "target node ID or name")
	streamFlag := fs.Bool("stream", false, "stream multi-frame NDJSON responses")
	limitFlag := fs.Int("limit", 0, "maximum number of stream frames to read")
	timeoutFlag := fs.Duration("timeout", 0, "request timeout (e.g. 10s)")

	pos, err := parseInterleaved(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return writeFlagUsage(stdout, "Usage: mako api call [--node <node>] [--stream] [--limit <n>] [--timeout <dur>] <method> [json-body | @path | -]", fs)
		}
		return err
	}
	if len(pos) < 1 || len(pos) > 2 {
		return &exitCodeError{
			code: 2,
			msg:  "usage: mako api call [--node <node>] [--stream] [--limit <n>] [--timeout <dur>] <method> [json-body | @path | -]",
		}
	}
	if *limitFlag < 0 {
		return &exitCodeError{code: 2, msg: "--limit must be >= 0"}
	}

	m, err := apicatalog.Resolve(pos[0])
	if err != nil {
		return err
	}
	if os.Getenv("AGENT_MAKO_SESSION") != "" {
		switch m.Name {
		case string(protocol.TypeSetSessionParent):
			return errors.New("an agent cannot change who leads another: only the user can, from a mako window")
		case string(protocol.TypeTakeStoppedChats):
			return errors.New("an agent cannot take the notices of the chats that leads closed: they are the user's, for a mako window")
		}
	}
	if *streamFlag && m.Mode == apicatalog.ModeUnary {
		return &exitCodeError{
			code: 2,
			msg:  fmt.Sprintf("method %q (%s) is unary and does not support --stream", m.Name, m.MessageName),
		}
	}
	if *limitFlag > 0 && m.Mode == apicatalog.ModeUnary {
		return &exitCodeError{
			code: 2,
			msg:  fmt.Sprintf("method %q (%s) is unary and does not support --limit", m.Name, m.MessageName),
		}
	}

	var rawBody []byte
	if len(pos) == 2 {
		rawBody, err = readAPIBodyArg(pos[1], stdin)
		if err != nil {
			return err
		}
	}

	// Validate JSON payload before opening a connection when no --node resolution is needed.
	targetNodeRef := cmp.Or(strings.TrimSpace(*nodeFlag), strings.TrimSpace(opts.nodeRef))
	if targetNodeRef != "" && !m.Routed {
		_, err := apicatalog.PrepareRequest(m, rawBody, targetNodeRef)
		return err
	}

	callCtx, stopSig := signal.NotifyContext(ctx, os.Interrupt)
	defer stopSig()
	if *timeoutFlag > 0 {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(callCtx, *timeoutFlag)
		defer cancel()
	}

	c, err := opts.connect(callCtx, stderr)
	if err != nil {
		return err
	}
	defer c.Close()

	daemonNode := c.Node()
	resolvedNodeID := ""
	if targetNodeRef != "" {
		resolvedNodeID, err = resolveNode(callCtx, c, targetNodeRef)
		if err != nil {
			return err
		}
	}

	reqMsg, err := apicatalog.PrepareRequest(m, rawBody, resolvedNodeID)
	if err != nil {
		return err
	}

	effectiveTarget := m.RoutingTarget(reqMsg)
	isRouted := effectiveTarget != "" && (daemonNode == nil || daemonNode.GetId() == "" || effectiveTarget != daemonNode.GetId())
	if isRouted {
		reqRev := m.RequiredRevision(true)
		if nodes, nerr := c.Nodes(callCtx); nerr == nil {
			for _, n := range nodes {
				if n.GetId() == effectiveTarget || strings.EqualFold(n.GetName(), effectiveTarget) {
					if n.GetRevision() > 0 && n.GetRevision() < reqRev {
						return &apicatalog.IncompatibleRevisionError{
							Method:         m.Name,
							MinRevision:    reqRev,
							DaemonRevision: n.GetRevision(),
							NodeName:       n.GetName(),
							NodeID:         n.GetId(),
							Routed:         true,
						}
					}
					break
				}
			}
		}
	}

	s, err := c.OpenStream(callCtx)
	if err != nil {
		return err
	}
	defer s.Close()

	streaming := (*streamFlag || m.Mode == apicatalog.ModeStream) && !m.RawStream
	return apicatalog.Invoke(callCtx, s, daemonNode, m, reqMsg, apicatalog.CallOptions{
		Stream: streaming,
		Limit:  *limitFlag,
	}, func(_ protocol.Type, msg proto.Message) error {
		formatted, ferr := apicatalog.FormatMessageJSON(msg, !streaming)
		if ferr != nil {
			return ferr
		}
		_, werr := fmt.Fprintf(stdout, "%s\n", formatted)
		return werr
	})
}

func readAPIBodyArg(arg string, stdin io.Reader) ([]byte, error) {
	switch {
	case arg == "-" || arg == "@-":
		if stdin == nil {
			return nil, errors.New("stdin is not available")
		}
		return io.ReadAll(stdin)
	case strings.HasPrefix(arg, "@"):
		path := strings.TrimPrefix(arg, "@")
		if path == "" {
			return nil, errors.New("empty file path after '@'")
		}
		return os.ReadFile(path)
	default:
		return []byte(arg), nil
	}
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	if id == "" {
		return "local"
	}
	return id
}
