package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

type ompDesktopKey struct{}

func ompDesktopLocal(ctx context.Context) bool {
	local, _ := ctx.Value(ompDesktopKey{}).(bool)
	return local
}

func ompActionDesktopOnly(feature, operation string) bool {
	switch feature {
	case "media":
		return strings.HasPrefix(operation, "live") || strings.HasPrefix(operation, "dictation")
	case "models":
		return strings.HasPrefix(operation, "login") || strings.HasPrefix(operation, "logout")
	default:
		return false
	}
}

func (d *Daemon) handleOMPAction(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	req, err := protocol.Body[*protocol.OMPAction](env)
	if err != nil {
		return err
	}
	feature, operation, ok := strings.Cut(req.GetCommand(), ".")
	if !ok || operation == "" || len(req.GetCommand()) > 64 {
		return errors.New("invalid OMP RPC action")
	}
	limit := 128 << 10
	if feature == "media" && operation == "prompt" || feature == "queue" && operation == "steer" {
		limit = 7 << 20
	}
	if len(req.GetInput()) > limit {
		return errors.New("OMP RPC action input is too large")
	}
	if isExternalFrontEnd(ctx) {
		return errors.New("OMP RPC desktop actions require Mako")
	}
	local := !fromPeer && peerOf(ctx) == "" && hopsOf(ctx) == 0 && d.local(req.GetNodeId())
	if ompActionDesktopOnly(feature, operation) && !local {
		return errors.New("this OMP RPC action is available only in the session node's Mako window")
	}
	ctx = context.WithValue(ctx, ompDesktopKey{}, local)
	return serveWithDirectCtx(d, ctx, stream, env, protocol.TypeOMPActionResult, func(ctx context.Context, req *protocol.OMPAction) (*protocol.OMPActionResult, error) {
		s, ok := d.scopedSession(req.GetNodeId(), req.GetSessionId())
		if !ok {
			return nil, fmt.Errorf("unknown session %q", req.GetSessionId())
		}
		b, err := d.requireOMPRPCBridge(s.ID())
		if err != nil {
			return nil, err
		}
		var result any
		input := json.RawMessage(req.GetInput())
		switch feature {
		case "queue":
			result, err = b.ompQueueAction(ctx, operation, input)
		case "subagents":
			result, err = b.ompSubagentsAction(ctx, operation, input)
		case "models":
			result, err = b.ompModelsAction(ctx, operation, input)
		case "btw":
			result, err = b.ompBTWAction(ctx, operation, input)
		case "tree":
			result, err = b.ompTreeAction(ctx, operation, input)
		case "work":
			result, err = b.ompWorkAction(ctx, operation, input)
		case "media":
			result, err = b.ompMediaAction(ctx, operation, input)
		default:
			return nil, errors.New("unknown OMP RPC action")
		}
		if err != nil {
			return nil, err
		}
		data, err := json.Marshal(result)
		if err != nil {
			return nil, err
		}
		if len(data) > protocol.MaxFrameSize-(64<<10) {
			return nil, errors.New("OMP RPC action result is too large")
		}
		return &protocol.OMPActionResult{Data: data}, nil
	})
}
