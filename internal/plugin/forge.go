package plugin

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/dev/forge"
	"github.com/ironpark/mako/internal/plugin/hostapi"
	v2 "github.com/ironpark/mako/internal/plugin/hostapiv2"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The bounds of ForgeService.List, View and Run.
const (
	forgeListsPerMin = 30
	forgeRunsPerMin  = 30
	maxForgeItems    = 100
	maxForgeFiles    = 300
	maxForgeTitle    = 1 << 10
	maxForgeBody     = 64 << 10
	maxForgeBranch   = 255
	// maxForgePath bounds a file's path a forge run names.
	maxForgePath = 4 << 10
	// maxCommandArg bounds the argument a command runs with.
	maxCommandArg = 8 << 10
)

// allowedForgeOps are the operations ForgeService.Run carries out. The logs
// of a failed run are read with ForgeService.FailedLogs.
var allowedForgeOps = map[string]bool{
	protocol.ForgeOpCreatePR:   true,
	protocol.ForgeOpCheckout:   true,
	protocol.ForgeOpFetchPR:    true,
	protocol.ForgeOpComment:    true,
	protocol.ForgeOpReview:     true,
	protocol.ForgeOpRerun:      true,
	protocol.ForgeOpCancel:     true,
	protocol.ForgeOpViewed:     true,
	protocol.ForgeOpUnviewed:   true,
	protocol.ForgeOpBase:       true,
	protocol.ForgeOpMerge:      true,
	protocol.ForgeOpMergeStack: true,
}

// The bounds of ForgeService.Diff.
const (
	forgeDiffDefault = 256 << 10
	forgeDiffMost    = 1 << 20
)

// forgeKinds are what the forge lists and shows.
var forgeKinds = map[string]bool{protocol.ForgePR: true, protocol.ForgeIssue: true, protocol.ForgeRuns: true}

// forgeDoneEvent is what on.forgeDone receives once a ForgeService.Run job
// is done.
type forgeDoneEvent struct {
	Job      string  `json:"job"`
	ScopeKey string  `json:"scopeKey"`
	Op       string  `json:"op"`
	Number   float64 `json:"number"`
	OK       bool    `json:"ok"`
	Output   string  `json:"output"`
	Error    string  `json:"error"`
}

// forgeActions is the daemon's ForgeActions, nil when its forge host has
// none.
func (h *host) forgeActions() (ForgeActions, error) {
	fh := h.p.m.cfg.Forge
	if fh == nil {
		return nil, ErrForgeUnavailable
	}
	fa, ok := fh.(ForgeActions)
	if !ok {
		return nil, ErrForgeUnavailable
	}
	return fa, nil
}

// forgeNumber is a whole item number or run ID a JavaScript number carries
// exactly.
func forgeNumber(n float64, zeroOK bool) (int64, error) {
	if n != math.Trunc(n) || n < 0 || n > maxRunID || (n == 0 && !zeroOK) {
		return 0, errors.New("number must be a whole number above 0")
	}
	return int64(n), nil
}

func toHostForgeItem(it *protocol.ForgeItem) *hostapi.ForgeItemEntry {
	if it == nil {
		return nil
	}
	return &hostapi.ForgeItemEntry{
		Kind:        it.GetKind(),
		Number:      float64(it.GetNumber()),
		Title:       it.GetTitle(),
		Author:      it.GetAuthor(),
		State:       it.GetState(),
		Url:         it.GetUrl(),
		Updated:     formatProtoTime(it.GetUpdated()),
		Draft:       it.GetDraft(),
		Head:        it.GetHead(),
		Base:        it.GetBase(),
		HeadOid:     it.GetHeadOid(),
		Checks:      it.GetChecks(),
		Labels:      slices.Clone(it.GetLabels()),
		Workflow:    it.GetWorkflow(),
		Event:       it.GetEvent(),
		Fork:        it.GetFork(),
		Association: it.GetAssociation(),
		Started:     formatProtoTime(it.GetStarted()),
	}
}

func toHostForgeCheck(c *protocol.ForgeCheck) *hostapi.ForgeCheckEntry {
	return &hostapi.ForgeCheckEntry{
		Name:       c.GetName(),
		Workflow:   c.GetWorkflow(),
		Status:     c.GetStatus(),
		Conclusion: c.GetConclusion(),
		Url:        c.GetUrl(),
		Started:    formatProtoTime(c.GetStarted()),
		Completed:  formatProtoTime(c.GetCompleted()),
		Steps:      toHostForgeSteps(c.GetSteps()),
	}
}

// toHostForgeSteps are a job's steps, the first maxForgeSteps of them.
func toHostForgeSteps(steps []*protocol.ForgeStep) []*hostapi.ForgeStepEntry {
	var out []*hostapi.ForgeStepEntry
	for _, st := range steps[:min(len(steps), maxForgeSteps)] {
		out = append(out, &hostapi.ForgeStepEntry{
			Name:       st.GetName(),
			Status:     st.GetStatus(),
			Conclusion: st.GetConclusion(),
			Started:    formatProtoTime(st.GetStarted()),
			Completed:  formatProtoTime(st.GetCompleted()),
		})
	}
	return out
}

// latestComments are the latest of comments within the bounds a
// pull request's are read with, oldest first.
func latestComments(comments []*protocol.ForgeComment) []*hostapi.ForgeCommentEntry {
	budget := maxForgeCommentBytes
	var latest []*hostapi.ForgeCommentEntry
	for _, c := range slices.Backward(comments) {
		body, _ := cut(c.GetBody(), maxForgeComment)
		if len(latest) == maxForgeComments || len(body) > budget {
			break
		}
		budget -= len(body)
		latest = append(latest, &hostapi.ForgeCommentEntry{
			Author:      c.GetAuthor(),
			Body:        body,
			Time:        formatProtoTime(c.GetTime()),
			Review:      c.GetReview(),
			Path:        c.GetPath(),
			Line:        clampInt32(c.GetLine()),
			Association: c.GetAssociation(),
			Bot:         c.GetBot(),
		})
	}
	slices.Reverse(latest)
	return latest
}

func (h *host) ForgeList(ctx context.Context, req *hostapi.ForgeServiceListRequest) (*hostapi.ForgeServiceListResponse, error) {
	fa, err := h.forgeActions()
	if err != nil {
		return nil, err
	}
	if !forgeKinds[req.GetKind()] {
		return nil, fmt.Errorf("kind %q must be \"pr\", \"issue\", or \"run\"", req.GetKind())
	}
	state := req.GetState()
	switch state {
	case "":
		state = "open"
	case "open", "closed", "all":
	default:
		return nil, fmt.Errorf("state %q must be \"open\", \"closed\", or \"all\"", state)
	}
	if len(req.GetBranch()) > maxForgeBranch || strings.ContainsRune(req.GetBranch(), 0) {
		return nil, errors.New("branch is not a branch name")
	}
	if !h.p.forgeListRate.take() {
		return nil, fmt.Errorf("the plugin listed or read forge items more than %d times a minute", forgeListsPerMin)
	}
	t, _, err := h.resolveGitTarget(req.GetTarget(), h.p.m.cfg.Git)
	if err != nil {
		return nil, err
	}
	n := int64(req.GetMax())
	if n <= 0 {
		n = 50
	}
	n = min(n, maxForgeItems)
	items, err := callForgeBounded(ctx, h.p.forgeSem, h.p.isInBackground(), func(ctx context.Context) (*protocol.ForgeItems, error) {
		return fa.List(ctx, t, &protocol.ForgeList{
			Root:    t.Path,
			Kind:    req.GetKind(),
			State:   state,
			Branch:  req.GetBranch(),
			Max:     n,
			Current: req.GetCurrent(),
		})
	})
	if err != nil {
		return nil, err
	}
	resp := &hostapi.ForgeServiceListResponse{Forge: items.GetForge(), Ops: forgeOps(items.GetOps())}
	for i, it := range items.GetItems() {
		if int64(i) == n {
			break
		}
		resp.Items = append(resp.Items, toHostForgeItem(it))
	}
	return resp, nil
}

// forgeOps are the operations of ops ForgeService.Run carries out.
func forgeOps(ops []string) []string {
	var out []string
	for _, op := range ops {
		if allowedForgeOps[op] {
			out = append(out, op)
		}
	}
	return out
}

func (h *host) ForgeView(ctx context.Context, req *hostapi.ForgeServiceViewRequest) (*hostapi.ForgeServiceViewResponse, error) {
	fa, err := h.forgeActions()
	if err != nil {
		return nil, err
	}
	if !forgeKinds[req.GetKind()] {
		return nil, fmt.Errorf("kind %q must be \"pr\", \"issue\", or \"run\"", req.GetKind())
	}
	number, err := forgeNumber(req.GetNumber(), req.GetKind() == protocol.ForgePR)
	if err != nil {
		return nil, err
	}
	if !h.p.forgeListRate.take() {
		return nil, fmt.Errorf("the plugin listed or read forge items more than %d times a minute", forgeListsPerMin)
	}
	t, _, err := h.resolveGitTarget(req.GetTarget(), h.p.m.cfg.Git)
	if err != nil {
		return nil, err
	}
	det, err := callForgeBounded(ctx, h.p.forgeSem, h.p.isInBackground(), func(ctx context.Context) (*protocol.ForgeDetail, error) {
		return fa.View(ctx, t, &protocol.ForgeView{Root: t.Path, Kind: req.GetKind(), Number: number, NoFiles: req.GetNoFiles()})
	})
	if err != nil {
		return nil, err
	}
	body, _ := cut(det.GetBody(), maxGitOutput)
	resp := &hostapi.ForgeServiceViewResponse{
		Forge:    det.GetForge(),
		Ops:      forgeOps(det.GetOps()),
		None:     det.GetNone(),
		Item:     toHostForgeItem(det.GetItem()),
		Body:     body,
		Comments: latestComments(det.GetComments()),
		Viewer:   det.GetViewer(),
		Remote:   det.GetRemote(),
	}
	for i, f := range det.GetFiles() {
		if i == maxForgeFiles {
			break
		}
		resp.Files = append(resp.Files, toHostFile(f))
	}
	for _, c := range det.GetChecks() {
		resp.Checks = append(resp.Checks, toHostForgeCheck(c))
	}
	return resp, nil
}

func (h *host) ForgeDiff(ctx context.Context, req *hostapi.ForgeServiceDiffRequest) (*hostapi.ForgeServiceDiffResponse, error) {
	fa, err := h.forgeActions()
	if err != nil {
		return nil, err
	}
	number, err := forgeNumber(req.GetNumber(), false)
	if err != nil {
		return nil, err
	}
	most := int(req.GetMax())
	switch {
	case most < 0:
		return nil, errors.New("max must not be below 0")
	case most == 0:
		most = forgeDiffDefault
	}
	most = min(most, forgeDiffMost)
	if !h.p.forgeListRate.take() {
		return nil, fmt.Errorf("the plugin listed or read forge items more than %d times a minute", forgeListsPerMin)
	}
	t, _, err := h.resolveGitTarget(req.GetTarget(), h.p.m.cfg.Git)
	if err != nil {
		return nil, err
	}
	return callForgeBounded(ctx, h.p.forgeSem, h.p.isInBackground(), func(ctx context.Context) (*hostapi.ForgeServiceDiffResponse, error) {
		var diff string
		var truncated bool
		var err error
		if differ, ok := fa.(ForgeDiffer); ok {
			diff, truncated, err = differ.Diff(ctx, t, number, most)
		} else {
			diff, err = fa.Run(ctx, t, &protocol.ForgeRun{Root: t.Path, Op: protocol.ForgeOpDiff, Number: number})
		}
		if err != nil {
			return nil, err
		}
		diff, cut := forge.CutDiff(diff, most)
		return &hostapi.ForgeServiceDiffResponse{Diff: diff, Truncated: truncated || cut}, nil
	})
}

// checkForgeText refuses text a forge run cannot carry.
func checkForgeText(what, s string, most int) error {
	if len(s) > most || !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
		return fmt.Errorf("%s must be UTF-8 text of at most %d bytes", what, most)
	}
	return nil
}

func (h *host) ForgeRun(ctx context.Context, req *hostapi.ForgeServiceRunRequest) (*hostapi.ForgeServiceRunResponse, error) {
	fa, err := h.forgeActions()
	if err != nil {
		return nil, err
	}
	if !h.p.isGesture() {
		return nil, errors.New("forge.run runs only in answer to a user gesture")
	}
	op := req.GetOp()
	if !allowedForgeOps[op] {
		return nil, fmt.Errorf("forge operation %q is not allowed", op)
	}
	number, err := forgeNumber(req.GetNumber(), op == protocol.ForgeOpCreatePR || op == protocol.ForgeOpMergeStack)
	if err != nil {
		return nil, err
	}
	run := &protocol.ForgeRun{Op: op, Number: number}
	timeout := gitRunTimeout
	switch op {
	case protocol.ForgeOpCreatePR:
		if err := cmpErr(
			checkForgeText("title", req.GetTitle(), maxForgeTitle),
			checkForgeText("body", req.GetBody(), maxForgeBody),
			checkForgeText("base", req.GetBase(), maxForgeBranch),
		); err != nil {
			return nil, err
		}
		run.Number = 0
		run.Title, run.Body, run.Base, run.Draft = strings.TrimSpace(req.GetTitle()), req.GetBody(), strings.TrimSpace(req.GetBase()), req.GetDraft()
	case protocol.ForgeOpComment:
		if req.GetKind() != protocol.ForgePR && req.GetKind() != protocol.ForgeIssue {
			return nil, fmt.Errorf("a comment goes on kind \"pr\" or \"issue\", not %q", req.GetKind())
		}
		if strings.TrimSpace(req.GetBody()) == "" {
			return nil, errors.New("a comment needs a body")
		}
		if err := checkForgeText("body", req.GetBody(), maxForgeBody); err != nil {
			return nil, err
		}
		run.Kind, run.Body = req.GetKind(), req.GetBody()
	case protocol.ForgeOpReview:
		switch req.GetReview() {
		case "approve", "request_changes", "comment":
		default:
			return nil, fmt.Errorf("review %q must be \"approve\", \"request_changes\", or \"comment\"", req.GetReview())
		}
		if err := checkForgeText("body", req.GetBody(), maxForgeBody); err != nil {
			return nil, err
		}
		run.Kind, run.Review, run.Body = protocol.ForgePR, req.GetReview(), req.GetBody()
	case protocol.ForgeOpRerun:
		run.Failed = req.GetFailed()
	case protocol.ForgeOpViewed, protocol.ForgeOpUnviewed:
		paths := req.GetPaths()
		if len(paths) == 0 || len(paths) > maxForgeFiles {
			return nil, fmt.Errorf("name 1 to %d files to mark", maxForgeFiles)
		}
		for _, p := range paths {
			if err := checkForgeText("path", p, maxForgePath); err != nil || p == "" {
				return nil, cmp.Or(err, errors.New("a path is empty"))
			}
		}
		run.Paths = slices.Clone(paths)
	case protocol.ForgeOpBase:
		base := strings.TrimSpace(req.GetBase())
		if err := checkForgeText("base", base, maxForgeBranch); err != nil || base == "" || strings.HasPrefix(base, "-") {
			return nil, cmp.Or(err, fmt.Errorf("%q is not a branch name", base))
		}
		run.Base = base
	case protocol.ForgeOpMerge, protocol.ForgeOpMergeStack:
		switch req.GetMethod() {
		case protocol.ForgeMergeCommit, protocol.ForgeMergeSquash, protocol.ForgeMergeRebase:
		default:
			return nil, fmt.Errorf("method %q must be \"merge\", \"squash\", or \"rebase\"", req.GetMethod())
		}
		run.Method = req.GetMethod()
		heads := req.GetHeads()
		for _, h := range heads {
			if !commitPattern.MatchString(h) {
				return nil, fmt.Errorf("%q is not a commit", h)
			}
		}
		run.Heads = slices.Clone(heads)
		if op == protocol.ForgeOpMerge && len(heads) > 1 {
			return nil, errors.New("pr_merge names one head commit at most")
		}
		if op == protocol.ForgeOpMergeStack {
			nums := req.GetNumbers()
			if len(nums) == 0 || len(nums) > maxStackBranches {
				return nil, fmt.Errorf("a stack is 1 to %d pull requests", maxStackBranches)
			}
			if len(nums) > 1 && req.GetMethod() != protocol.ForgeMergeCommit {
				return nil, errors.New("a stack of more than one pull request merges by \"merge\" only")
			}
			if len(heads) != len(nums) {
				return nil, errors.New("stack_merge needs heads, the head commit confirmed of each of numbers")
			}
			base := strings.TrimSpace(req.GetBase())
			if err := checkForgeText("base", base, maxForgeBranch); err != nil || base == "" || strings.HasPrefix(base, "-") {
				return nil, cmp.Or(err, fmt.Errorf("stack_merge needs base, the branch its bottom merges into, not %q", base))
			}
			run.Base = base
			for _, f := range nums {
				n, err := forgeNumber(f, false)
				if err != nil {
					return nil, err
				}
				run.Numbers = append(run.Numbers, n)
			}
			run.Number, timeout = 0, stackRunTimeout
		}
	}
	if !h.p.forgeRunRate.take() {
		return nil, fmt.Errorf("the plugin ran forge operations more than %d times a minute", forgeRunsPerMin)
	}
	t, scopeKey, err := h.resolveGitTarget(req.GetTarget(), h.p.m.cfg.Git)
	if err != nil {
		return nil, err
	}
	run.Root = t.Path
	jobID := "f" + nonce()
	jobCtx, cancel := context.WithTimeout(h.p.m.ctx, timeout)
	notifyCanceled := func(why string) {
		h.p.deliverForgeDone(forgeDoneEvent{Job: jobID, ScopeKey: scopeKey, Op: op, Number: float64(number), Error: why})
	}
	if err := jobRegistryFor(h.p).admit(ctx, jobID, JobKindForge, JobRunning, "", cancel, notifyCanceled); err != nil {
		cancel()
		return nil, err
	}
	go h.p.runForgeJob(fa, jobID, scopeKey, t, run, req.GetNumber(), jobCtx, cancel)
	return &hostapi.ForgeServiceRunResponse{Job: jobID}, nil
}

// cmpErr is the first of errs that is not nil.
func cmpErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func (p *plugin) runForgeJob(fa ForgeActions, jobID, scopeKey string, t GitTarget, run *protocol.ForgeRun, number float64, ctx context.Context, cancel context.CancelFunc) {
	defer cancel()
	select {
	case <-p.done:
		return
	default:
	}
	out, err := fa.Run(ctx, t, run)
	switch run.GetOp() {
	case protocol.ForgeOpCreatePR, protocol.ForgeOpCheckout, protocol.ForgeOpFetchPR:
		p.gitCache.jobEnded()
	}
	trimmed, _ := cut(out, maxGitOutput)
	ev := forgeDoneEvent{Job: jobID, ScopeKey: scopeKey, Op: run.GetOp(), Number: number, OK: err == nil, Output: trimmed}
	if err != nil {
		ev.Error = err.Error()
	}
	result := &v2.ForgeResult{Output: trimmed}
	switch run.GetOp() {
	case protocol.ForgeOpRerun, protocol.ForgeOpCancel:
		result.RunId = strconv.FormatInt(run.GetNumber(), 10)
	default:
		if number <= math.MaxUint32 {
			result.Number = uint32(number)
		}
	}
	p.finishV1Job(jobID, result, ClassifyHostError(err), func() { p.deliverForgeDone(ev) })
}

func (p *plugin) deliverForgeDone(ev forgeDoneEvent) {
	if !p.hasGrant(hostapi.PermForgeWrite) || p.ensure() != nil {
		return
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return
	}
	if _, err := p.invoke("forgeDone", false, string(b)); err != nil {
		p.m.cfg.Log.Debug("plugin's forgeDone handler failed", "plugin", p.id, "op", ev.Op, "err", err)
	}
	p.drainEffects()
	p.afterCall(ev.ScopeKey)
}
