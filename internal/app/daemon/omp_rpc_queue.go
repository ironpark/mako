package daemon

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	omprpc "github.com/can1357/oh-my-pi/sdk/go/omp-rpc"

	"github.com/ironpark/mako/internal/wire/ompview"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const ompQueueResyncTimeout = 5 * time.Second

type ompRPCQueueState struct {
	mu       sync.Mutex
	edits    sync.Mutex
	view     ompview.QueueView
	consumed uint64
	events   uint64
	dirty    bool
}

func (b *ompRPCBridge) ompQueueInitialize(state omprpc.SessionState) {
	q := &b.queue
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.view.Revision == 0 {
		q.setMessages(state.QueuedMessages.Steering, state.QueuedMessages.FollowUp, state.QueuedMessages.LiveSteered)
	}
	q.view.SteeringMode = ompview.QueueMode(state.SteeringMode)
	q.view.FollowUpMode = ompview.QueueMode(state.FollowUpMode)
	q.view.InterruptMode = ompview.QueueMode(state.InterruptMode)
	b.publishOMPQueueLocked()
}

func (b *ompRPCBridge) ompQueueEvent(frame omprpc.RpcServerFrame) {
	event, ok := frame.Value.(omprpc.QueueUpdateEvent)
	if !ok {
		return
	}
	q := &b.queue
	q.mu.Lock()
	defer q.mu.Unlock()
	q.events++
	q.setMessages(event.Steering, event.FollowUp, event.LiveSteered)
	q.consumed = 0
	q.dirty = false
	b.publishOMPQueueLocked()
}

func (q *ompRPCQueueState) setMessages(steering, followUp []string, live int64) {
	q.view.Steering = steering
	q.view.FollowUp = followUp
	q.view.LiveSteered = int(min(max(0, live), int64(len(steering))))
}

func (b *ompRPCBridge) publishOMPQueueLocked() {
	v := &b.queue.view
	v.Revision = max(v.Revision+1, uint64(time.Now().UnixNano()))
	if b.session != nil {
		b.session.SetOMPQueue(uint32(len(v.Steering)+len(v.FollowUp)), v.Revision)
	}
}

func (b *ompRPCBridge) getOMPQueue(ctx context.Context) (ompview.QueueView, error) {
	q := &b.queue
	q.mu.Lock()
	if !q.dirty {
		v := q.view
		q.mu.Unlock()
		return v, nil
	}
	q.mu.Unlock()

	q.edits.Lock()
	defer q.edits.Unlock()
	q.mu.Lock()
	if !q.dirty {
		v := q.view
		q.mu.Unlock()
		return v, nil
	}
	q.mu.Unlock()

	if err := b.resyncOMPQueueCtx(ctx); err != nil {
		q.mu.Lock()
		dirty := q.dirty
		v := q.view
		q.mu.Unlock()
		if dirty {
			return ompview.QueueView{}, err
		}
		return v, nil
	}

	q.mu.Lock()
	v := q.view
	q.mu.Unlock()
	return v, nil
}

func (b *ompRPCBridge) resyncOMPQueue() error {
	parent := b.ctx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, ompQueueResyncTimeout)
	defer cancel()
	return b.resyncOMPQueueCtx(ctx)
}

func (b *ompRPCBridge) resyncOMPQueueCtx(ctx context.Context) error {
	q := &b.queue
	q.mu.Lock()
	seq := q.events
	q.mu.Unlock()

	state, err := b.commands.GetState(ctx)

	q.mu.Lock()
	defer q.mu.Unlock()
	if q.events != seq {
		// A newer authoritative queue_update arrived while get_state was in
		// flight; keep the newer event instead of reverting to an older snapshot.
		return nil
	}
	if err != nil {
		q.dirty = true
		return err
	}
	q.setMessages(state.QueuedMessages.Steering, state.QueuedMessages.FollowUp, state.QueuedMessages.LiveSteered)
	if state.SteeringMode != "" {
		q.view.SteeringMode = ompview.QueueMode(state.SteeringMode)
	}
	if state.FollowUpMode != "" {
		q.view.FollowUpMode = ompview.QueueMode(state.FollowUpMode)
	}
	if state.InterruptMode != "" {
		q.view.InterruptMode = ompview.QueueMode(state.InterruptMode)
	}
	q.consumed = 0
	q.dirty = false
	b.publishOMPQueueLocked()
	return nil
}

func (b *ompRPCBridge) ompQueueAction(ctx context.Context, op string, input json.RawMessage) (any, error) {
	switch op {
	case "get":
		return b.getOMPQueue(ctx)
	case "steer":
		var req ompview.QueueSteerRequest
		if err := json.Unmarshal(input, &req); err != nil {
			return nil, err
		}
		if strings.TrimSpace(req.Message) == "" && len(req.Images) == 0 {
			return nil, errors.New("steering needs a message or an image")
		}
		if len(req.Message) > hostPromptMax {
			return nil, fmt.Errorf("a prompt is at most %d bytes", hostPromptMax)
		}
		if err := ompRPCPromptAllowed(req.Message); err != nil {
			return nil, err
		}
		images, err := b.ompMediaImages(req.Images)
		if err != nil {
			return nil, err
		}
		if err := b.d.admitOMPRPCPrompt(b); err != nil {
			return nil, err
		}
		return struct{}{}, b.commands.Steer(ctx, omprpc.SteerCommand{Message: req.Message, Images: images})
	case "remove", "promote":
		var req ompview.QueueEditRequest
		if err := json.Unmarshal(input, &req); err != nil {
			return nil, err
		}
		return b.editOMPQueue(ctx, op == "promote", req)
	case "mode":
		var req ompview.QueueModeRequest
		if err := json.Unmarshal(input, &req); err != nil {
			return nil, err
		}
		return b.setOMPQueueMode(ctx, req)
	case "abort":
		b.cancelDialogs()
		restored, err := b.commands.AbortAndRestoreQueue(ctx)
		if err != nil {
			return nil, err
		}
		return b.stageOMPQueueRestore(restored), nil
	default:
		return nil, fmt.Errorf("unknown OMP queue action %q", op)
	}
}

func ompQueueEditableMessage(v ompview.QueueView, req ompview.QueueEditRequest) (string, bool) {
	if req.Revision == 0 || req.Revision != v.Revision || req.Position < 1 {
		return "", false
	}
	var messages []string
	var live int
	switch req.Queue {
	case ompview.QueueSteering:
		messages, live = v.Steering, v.LiveSteered
	case ompview.QueueFollowUp:
		messages = v.FollowUp
	default:
		return "", false
	}
	idx := req.Position - 1
	if idx < live || idx >= len(messages) || slices.Contains(messages[live:idx], messages[idx]) {
		return "", false
	}
	return messages[idx], true
}

func (b *ompRPCBridge) editOMPQueue(ctx context.Context, promote bool, req ompview.QueueEditRequest) (ompview.QueueEditResult, error) {
	q := &b.queue
	q.edits.Lock()
	defer q.edits.Unlock()
	q.mu.Lock()
	message, ok := ompQueueEditableMessage(q.view, req)
	ok = ok && !q.dirty && req.Revision != q.consumed && (!promote || req.Queue == ompview.QueueFollowUp)
	if ok {
		// The response may beat readFrames to the new snapshot. Never submit
		// the same edit against the old revision, even if its text is duplicated.
		q.consumed = req.Revision
	}
	q.mu.Unlock()
	if !ok {
		return ompview.QueueEditResult{}, nil
	}
	var applied bool
	var err error
	if promote {
		var r omprpc.PromoteQueuedMessageResult
		r, err = b.commands.PromoteQueuedMessage(ctx, omprpc.PromoteQueuedMessageCommand{Message: message})
		applied = r.Promoted
	} else {
		var r omprpc.RemoveQueuedMessageResult
		r, err = b.commands.RemoveQueuedMessage(ctx, omprpc.RemoveQueuedMessageCommand{Message: message, Queue: omprpc.QueuedMessageQueue(req.Queue)})
		applied = r.Removed
	}
	var cmdErr *omprpc.CommandError
	switch {
	case err == nil && applied:
	case err == nil, errors.As(err, &cmdErr):
		q.mu.Lock()
		if q.consumed == req.Revision {
			q.consumed = 0
		}
		q.mu.Unlock()
	default:
		_ = b.resyncOMPQueue()
	}
	return ompview.QueueEditResult{Applied: applied}, err
}

func (b *ompRPCBridge) setOMPQueueMode(ctx context.Context, req ompview.QueueModeRequest) (ompview.QueueView, error) {
	q := &b.queue
	q.edits.Lock()
	defer q.edits.Unlock()
	var dst *ompview.QueueMode
	var err error
	switch req.Queue {
	case ompview.QueueSteering, ompview.QueueFollowUp:
		if req.Mode != ompview.QueueAll && req.Mode != ompview.QueueOneAtATime {
			return ompview.QueueView{}, errors.New("invalid OMP queue mode")
		}
		mode := omprpc.QueueMode(req.Mode)
		if req.Queue == ompview.QueueSteering {
			dst = &q.view.SteeringMode
			err = b.commands.SetSteeringMode(ctx, omprpc.SetSteeringModeCommand{Mode: mode})
		} else {
			dst = &q.view.FollowUpMode
			err = b.commands.SetFollowUpMode(ctx, omprpc.SetFollowUpModeCommand{Mode: mode})
		}
	case ompview.QueueInterrupt:
		if req.Mode != ompview.QueueImmediate && req.Mode != ompview.QueueWait {
			return ompview.QueueView{}, errors.New("invalid OMP interrupt mode")
		}
		dst = &q.view.InterruptMode
		err = b.commands.SetInterruptMode(ctx, omprpc.SetInterruptModeCommand{Mode: omprpc.InterruptMode(req.Mode)})
	default:
		return ompview.QueueView{}, errors.New("invalid OMP queue setting")
	}
	if err != nil {
		return ompview.QueueView{}, err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	wasConsumed := q.consumed != 0 && q.consumed == q.view.Revision
	*dst = req.Mode
	b.publishOMPQueueLocked()
	if wasConsumed {
		q.consumed = q.view.Revision
	}
	return q.view, nil
}

func (b *ompRPCBridge) stageOMPQueueRestore(restored omprpc.AbortAndRestoreQueueResult) ompview.QueueRestored {
	out := ompview.QueueRestored{
		Messages:      make([]string, 0, len(restored.Steering)+len(restored.FollowUp)),
		ImagesDropped: ompRPCValue(restored.ImagesDropped),
		Truncated:     ompRPCValue(restored.Truncated),
	}
	const maxInlineQueueText = protocol.MaxFrameSize / 8
	var textBytes int
	inline := 0
	for _, lane := range [][]omprpc.RestoredQueuedMessage{restored.Steering, restored.FollowUp} {
		for _, message := range lane {
			if message.Text != "" {
				out.Messages = append(out.Messages, message.Text)
				textBytes += len(message.Text) + 2
				if textBytes <= maxInlineQueueText {
					inline++
				}
			}
			for _, image := range message.Images {
				path, err := b.stageOMPQueueImage(image)
				if err != nil {
					out.ImagesDropped = true
					continue
				}
				out.Attachments = append(out.Attachments, path)
			}
		}
	}
	if inline < len(out.Messages) {
		root, err := b.d.stageRoot()
		if err == nil {
			text := strings.Join(out.Messages, "\n\n")
			var staged *protocol.Staged
			staged, err = stageFile(root, &protocol.StageFile{Name: "restored-queue.txt", Data: []byte(text)})
			if err == nil {
				out.TextFile = staged.GetPath()
				out.Messages = nil
			}
		}
		if err != nil {
			out.Messages = out.Messages[:inline]
			out.Truncated = true
		}
	}
	return out
}

func (b *ompRPCBridge) stageOMPQueueImage(image omprpc.ImageContent) (string, error) {
	var ext string
	switch image.MimeType {
	case "image/png":
		ext = ".png"
	case "image/jpeg":
		ext = ".jpg"
	case "image/gif":
		ext = ".gif"
	case "image/webp":
		ext = ".webp"
	default:
		return "", errors.New("unsupported OMP image type")
	}
	root, err := b.d.stageRoot()
	if err != nil {
		return "", err
	}
	data, err := base64.StdEncoding.DecodeString(image.Data)
	if err != nil || len(data) == 0 {
		return "", errors.New("invalid restored OMP image")
	}
	staged, err := stageFile(root, &protocol.StageFile{Name: "restored" + ext, Data: data})
	return staged.GetPath(), err
}
