package apicatalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// IncompatibleRevisionError indicates the connected or target daemon runs an
// older protocol revision than the requested method (or routed call) requires.
type IncompatibleRevisionError struct {
	Method         string
	MinRevision    int64
	DaemonRevision int64
	NodeName       string
	NodeID         string
	Routed         bool
}

func (e *IncompatibleRevisionError) Error() string {
	target := strings.TrimSpace(e.NodeName)
	if target == "" {
		target = strings.TrimSpace(e.NodeID)
	}
	if target == "" {
		target = "makod"
	}
	if e.Routed {
		return fmt.Sprintf("routed method %q (--node / node_id) requires daemon protocol revision >= %d (daemon %q runs revision %d)",
			e.Method, e.MinRevision, target, e.DaemonRevision)
	}
	return fmt.Sprintf("method %q requires daemon protocol revision >= %d (connected daemon %q runs revision %d)",
		e.Method, e.MinRevision, target, e.DaemonRevision)
}

// RemoteError represents a structured protocol.TypeError frame returned by makod.
type RemoteError struct {
	Method  string   `json:"method"`
	Code    string   `json:"code,omitempty"`
	Message string   `json:"message"`
	Args    []string `json:"args,omitempty"`
}

func (e *RemoteError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("daemon error [%s] on %s: %s", e.Code, e.Method, e.Message)
	}
	return fmt.Sprintf("daemon error on %s: %s", e.Method, e.Message)
}

// PrepareRequest unmarshals rawJSON (empty means `{}`) via protojson into a
// concrete request message for m, and applies nodeOverride via protoreflect when
// non-empty and the request message has an unset string routing field (to_node or node_id).
func PrepareRequest(m *Method, rawJSON []byte, nodeOverride string) (proto.Message, error) {
	if m == nil {
		return nil, errors.New("apicatalog: nil method")
	}
	req := NewRequest(m)
	trimmed := bytes.TrimSpace(rawJSON)
	if len(trimmed) > 0 {
		if err := (protojson.UnmarshalOptions{DiscardUnknown: false}).Unmarshal(trimmed, req); err != nil {
			return nil, fmt.Errorf("invalid JSON payload for %s (%s): %w", m.Name, m.MessageName, err)
		}
	}
	if node := strings.TrimSpace(nodeOverride); node != "" {
		if err := applyNodeOverride(m, req, node); err != nil {
			return nil, err
		}
	}
	return req, nil
}

func applyNodeOverride(m *Method, req proto.Message, node string) error {
	if !utf8.ValidString(node) {
		return errors.New("node override must be valid UTF-8")
	}
	if !m.Routed || m.routingField == nil {
		if m.LocalOnly {
			return fmt.Errorf("method %q (%s) is local-only and cannot be routed with --node", m.Name, m.MessageName)
		}
		return fmt.Errorf("method %q (%s) does not have a node_id routing field", m.Name, m.MessageName)
	}
	rm := req.ProtoReflect()
	if strings.TrimSpace(rm.Get(m.routingField).String()) == "" {
		rm.Set(m.routingField, protoreflect.ValueOfString(node))
	}
	return nil
}

// FormatMessageJSON formats msg as canonical snake_case JSON via protojson.
// When indent is true, 2-space indentation is emitted; otherwise a single
// compact JSON line suitable for NDJSON streaming is returned.
func FormatMessageJSON(msg proto.Message, indent bool) ([]byte, error) {
	if msg == nil {
		return []byte("{}"), nil
	}
	opts := protojson.MarshalOptions{
		UseProtoNames:     true,
		EmitDefaultValues: true,
	}
	raw, err := opts.Marshal(msg)
	if err != nil {
		return nil, err
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		return raw, nil
	}
	if !indent {
		return compact.Bytes(), nil
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, compact.Bytes(), "", "  "); err != nil {
		return compact.Bytes(), nil
	}
	return pretty.Bytes(), nil
}

// CallOptions controls unary vs streaming RPC invocation over a greeted Stream.
type CallOptions struct {
	RequestID string
	// Stream enables multi-frame reading (default for ModeStream methods).
	Stream bool
	// Limit stops a streaming call after receiving Limit frames (0 = unlimited).
	Limit int
}

// Invoke sends req wrapped in protocol.Envelope for m over a greeted stream,
// validates daemon protocol revision compatibility (including routed min-revision
// when targeting another node), and delivers each decoded response proto.Message
// to onFrame.
func Invoke(
	ctx context.Context,
	stream *transport.Stream,
	daemonNode *protocol.Node,
	m *Method,
	req proto.Message,
	opts CallOptions,
	onFrame func(typ protocol.Type, msg proto.Message) error,
) error {
	if m == nil {
		return errors.New("apicatalog: nil method")
	}
	if stream == nil {
		return errors.New("apicatalog: nil stream")
	}
	if opts.Stream && m.Mode == ModeUnary {
		return fmt.Errorf("method %q (%s) is unary and does not support --stream", m.Name, m.MessageName)
	}
	if opts.Limit > 0 && m.Mode == ModeUnary {
		return fmt.Errorf("method %q (%s) is unary and does not support --limit", m.Name, m.MessageName)
	}

	targetNode := m.RoutingTarget(req)
	isRouted := targetNode != "" && (daemonNode == nil || daemonNode.GetId() == "" || targetNode != daemonNode.GetId())
	requiredRev := m.RequiredRevision(isRouted)
	if daemonNode != nil && daemonNode.GetRevision() > 0 && daemonNode.GetRevision() < requiredRev {
		return &IncompatibleRevisionError{
			Method:         m.Name,
			MinRevision:    requiredRev,
			DaemonRevision: daemonNode.GetRevision(),
			NodeName:       daemonNode.GetName(),
			NodeID:         daemonNode.GetId(),
			Routed:         isRouted,
		}
	}

	reqID := opts.RequestID
	if reqID == "" {
		reqID = "api-1"
	}
	streaming := (opts.Stream || m.Mode == ModeStream) && !m.RawStream

	var within time.Duration
	if !streaming {
		if deadline, ok := ctx.Deadline(); ok {
			within = max(time.Until(deadline), time.Millisecond)
		}
	}

	stop := context.AfterFunc(ctx, func() { _ = stream.Hangup() })
	defer stop()

	if err := stream.SendWithin(m.Type, reqID, within, req); err != nil {
		if !stop() && ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}

	if m.NoReply {
		// Follow fire-and-forget Input with a barrier ListNodes on the same
		// stream so any immediate TypeError for reqID is surfaced deterministically
		// without hanging on success.
		const barrierID = "api-barrier"
		if err := stream.Send(protocol.TypeListNodes, barrierID, &protocol.ListNodes{}); err != nil {
			if !stop() && ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		replyEnv, err := stream.Recv()
		if err != nil {
			if !stop() && ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		if e := replyEnv.GetError(); e != nil {
			return toRemoteError(m, daemonNode, isRouted, e)
		}
		if onFrame != nil {
			return onFrame(m.Type, nil)
		}
		return nil
	}

	if !streaming {
		replyEnv, err := stream.Recv()
		if err != nil {
			if !stop() && ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		if e := replyEnv.GetError(); e != nil {
			return toRemoteError(m, daemonNode, isRouted, e)
		}
		msg, typ, err := extractEnvelopeBody(replyEnv)
		if err != nil {
			return err
		}
		if onFrame != nil {
			return onFrame(typ, msg)
		}
		return nil
	}

	count := 0
	for {
		replyEnv, err := stream.Recv()
		if err != nil {
			if !stop() && ctx.Err() != nil {
				if errors.Is(ctx.Err(), context.Canceled) {
					return nil
				}
				return ctx.Err()
			}
			if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		if e := replyEnv.GetError(); e != nil {
			return toRemoteError(m, daemonNode, isRouted, e)
		}
		msg, typ, err := extractEnvelopeBody(replyEnv)
		if err != nil {
			return err
		}
		if onFrame != nil {
			if err := onFrame(typ, msg); err != nil {
				return err
			}
		}
		count++
		if opts.Limit > 0 && count >= opts.Limit {
			return nil
		}
		if m.streamDone != nil && m.streamDone(msg) {
			return nil
		}
	}
}

func toRemoteError(m *Method, daemonNode *protocol.Node, isRouted bool, e *protocol.Error) error {
	reqRev := m.RequiredRevision(isRouted)
	if e.GetCode() == protocol.CodeUnsupported && daemonNode != nil && daemonNode.GetRevision() > 0 && daemonNode.GetRevision() < reqRev {
		return &IncompatibleRevisionError{
			Method:         m.Name,
			MinRevision:    reqRev,
			DaemonRevision: daemonNode.GetRevision(),
			NodeName:       daemonNode.GetName(),
			NodeID:         daemonNode.GetId(),
			Routed:         isRouted,
		}
	}
	return &RemoteError{
		Method:  m.Name,
		Code:    e.GetCode(),
		Message: e.GetMessage(),
		Args:    e.GetArgs(),
	}
}

func extractEnvelopeBody(env *protocol.Envelope) (proto.Message, protocol.Type, error) {
	em := env.ProtoReflect()
	body := em.Descriptor().Oneofs().ByName("body")
	fd := em.WhichOneof(body)
	if fd == nil {
		return nil, "", errors.New("daemon sent an empty envelope body")
	}
	return em.Get(fd).Message().Interface(), protocol.Type(fd.Name()), nil
}
