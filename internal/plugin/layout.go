package plugin

import (
	"context"
	"fmt"
	"time"

	"github.com/ironpark/mako/internal/plugin/hostapi"
)

// A plugin with layout:write changes the window's layout through the
// flow an agent's patch_layout takes, which the daemon carries out
// (LayoutHost): the change staged on this node and shown, the user asked
// unless they allowed this plugin such changes, the plugin named as its
// origin; a document's root alone, never its variants. The user may take
// minutes to answer, longer than a call may run, so the call checks the
// patch, hands it on and returns, and the outcome comes to the plugin as
// an event of its own, as a start of an agent's does.

const (
	layoutPatchesPerMin = 10
	// layoutChangeFor bounds a change, the user's answer included.
	layoutChangeFor = 15 * time.Minute
)

// LayoutChange is a patch of a window layout document, checked against
// the document as it stood: the document after, the revision it was made
// of, and what it changes, in a line.
type LayoutChange struct {
	Document, Base, Summary string
	Doc                     []byte
}

// LayoutHost is the daemon's side of layout:write.
type LayoutHost interface {
	// Prepare checks a patch, the JSON of patch_layout's ops, against the
	// document as it stands, ifRev its revision ("" for any).
	Prepare(document, ops, ifRev string) (LayoutChange, error)
	// Allowed says the user lets the plugin change the document without
	// asking.
	Allowed(plugin, document string) bool
	// Change makes the change as the user has it, waiting for them as need
	// be, and returns the document's revision after.
	Change(ctx context.Context, plugin string, c LayoutChange) (string, error)
	// Forget drops what the user let the plugin change without asking, as
	// it is removed.
	Forget(plugin string)
}

func (h *host) LayoutPatchLayout(ctx context.Context, req *hostapi.PatchLayoutRequest) (*hostapi.PatchLayoutResponse, error) {
	p := h.p
	lh := p.m.cfg.Layout
	if lh == nil {
		return nil, hostErrorf(ErrUnavailable, "this node's layout is not a plugin's to change")
	}
	tag := req.GetTag()
	if err := validateJobTag(tag); err != nil {
		return nil, err
	}
	if ok, retry := p.rates.layout.takeWithRetry(); !ok {
		return nil, rateLimited(retry, fmt.Sprintf("the plugin changed the layout more than %d times a minute", layoutPatchesPerMin))
	}
	if len(req.GetOps()) > 64<<10 {
		return nil, hostErrorf(ErrInvalidArgument, "a patch is at most 64 KiB of JSON")
	}
	c, err := lh.Prepare(req.GetDocument(), req.GetOps(), req.GetIfRev())
	if err != nil {
		return nil, err
	}
	if !p.layoutBusy.CompareAndSwap(false, true) {
		return nil, hostErrorf(ErrQuotaExceeded, "another change of the plugin's waits for the user")
	}
	id := "l" + nonce()
	jobCtx, cancel := context.WithTimeout(p.m.ctx, layoutChangeFor)
	if err := jobRegistryFor(p).admit(ctx, id, JobKindLayout, JobPendingApproval, tag, cancel); err != nil {
		cancel()
		p.layoutBusy.Store(false)
		return nil, err
	}
	go func() {
		defer p.layoutBusy.Store(false)
		defer cancel()
		rev, err := lh.Change(jobCtx, p.id, c)
		p.finishJob(id, &hostapi.LayoutResult{Document: c.Document, Revision: rev}, ClassifyHostError(err))
	}()
	return &hostapi.PatchLayoutResponse{JobId: id}, nil
}
