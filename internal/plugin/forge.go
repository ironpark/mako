package plugin

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/dev/forge"
	"github.com/ironpark/mako/internal/plugin/hostapi"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The bounds of ForgeService.List, View and Run.
const (
	forgeListsPerMin = 30
	forgeRunsPerMin  = 30
	maxForgeItems    = 100
	maxForgeFiles    = 300
	maxForgeAssets   = 200
	maxForgeTitle    = 1 << 10
	maxForgeBody     = 64 << 10
	maxForgeBranch   = 255
	// maxForgePath bounds a file's path a forge run names.
	maxForgePath = 4 << 10
	// maxCommandArg bounds the argument a command runs with.
	maxCommandArg = 8 << 10
	// maxForgeName bounds a label's or an assignee's name.
	maxForgeName = 256
)

// allowedForgeOps are the operations ForgeService.Run carries out. The logs
// of a failed run are read with ForgeService.FailedLogs.
var allowedForgeOps = map[string]bool{
	protocol.ForgeOpCreatePR:      true,
	protocol.ForgeOpCheckout:      true,
	protocol.ForgeOpFetchPR:       true,
	protocol.ForgeOpComment:       true,
	protocol.ForgeOpReview:        true,
	protocol.ForgeOpRerun:         true,
	protocol.ForgeOpCancel:        true,
	protocol.ForgeOpViewed:        true,
	protocol.ForgeOpUnviewed:      true,
	protocol.ForgeOpBase:          true,
	protocol.ForgeOpMerge:         true,
	protocol.ForgeOpMergeStack:    true,
	protocol.ForgeOpCreateRelease: true,
	protocol.ForgeOpDeleteRelease: true,
	protocol.ForgeOpCreateIssue:   true,
	protocol.ForgeOpPRDraft:       true,
	protocol.ForgeOpPREdit:        true,
}

// The bounds of ForgeService.Diff.
const (
	forgeDiffDefault = 256 << 10
	forgeDiffMost    = 1 << 20
)

// forgeKinds are what the forge lists and shows.
var forgeKinds = map[string]bool{
	protocol.ForgePR:      true,
	protocol.ForgeIssue:   true,
	protocol.ForgeRuns:    true,
	protocol.ForgeRelease: true,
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

func toHostForgeItem(it *protocol.ForgeItem) *hostapi.ForgeItemEntry {
	if it == nil {
		return nil
	}
	out := &hostapi.ForgeItemEntry{
		Kind: hostapi.ForgeItemKind(hostapi.ForgeItemKind_value["FORGE_ITEM_KIND_"+strings.ToUpper(it.GetKind())]),

		Title:         it.GetTitle(),
		Author:        it.GetAuthor(),
		State:         it.GetState(),
		Url:           it.GetUrl(),
		Updated:       formatProtoTime(it.GetUpdated()),
		Draft:         it.GetDraft(),
		Head:          it.GetHead(),
		Base:          it.GetBase(),
		HeadOid:       it.GetHeadOid(),
		Checks:        it.GetChecks(),
		Labels:        slices.Clone(it.GetLabels()),
		Workflow:      it.GetWorkflow(),
		Event:         it.GetEvent(),
		Fork:          it.GetFork(),
		Association:   it.GetAssociation(),
		Started:       formatProtoTime(it.GetStarted()),
		Tag:           it.GetTag(),
		Prerelease:    it.GetPrerelease(),
		Latest:        it.GetLatest(),
		Assets:        uint32(max(it.GetAssets(), 0)),
		Review:        optionalEnum[hostapi.ReviewDecision](hostapi.ReviewDecision_value, "REVIEW_DECISION_", it.GetReview()),
		CommentsCount: it.GetCommentsCount(),
		Assignees:     slices.Clone(it.GetAssignees()),
		LabelColors:   maps.Clone(it.GetLabelColors()),
	}
	switch it.GetKind() {
	case protocol.ForgeRuns:
		out.RunId = formatForgeID(it.GetNumber())
	case protocol.ForgeRelease:
		out.ReleaseId = formatForgeID(it.GetNumber())
	default:
		if it.GetNumber() > 0 && it.GetNumber() <= math.MaxUint32 {
			out.Number = uint32(it.GetNumber())
		}
	}
	return out
}

func toHostForgeAsset(a *protocol.ForgeAsset) *hostapi.ForgeAssetEntry {
	return &hostapi.ForgeAssetEntry{
		Name:        a.GetName(),
		Size:        float64(max(a.GetSize(), 0)),
		Downloads:   float64(max(a.GetDownloads(), 0)),
		Url:         a.GetUrl(),
		ContentType: a.GetContentType(),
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
	if !forgeKinds[enumText(req.GetKind(), "FORGE_ITEM_KIND_")] {
		return nil, hostErrorf(ErrInvalidArgument, "kind %q must be \"pr\", \"issue\", \"run\", or \"release\"", enumText(req.GetKind(), "FORGE_ITEM_KIND_"))
	}
	state := enumText(req.GetState(), "FORGE_LIST_STATE_")
	switch state {
	case "":
		state = "open"
	case "open", "closed", "all":
	default:
		return nil, hostErrorf(ErrInvalidArgument, "state %q must be \"open\", \"closed\", or \"all\"", state)
	}
	if len(req.GetBranch()) > maxForgeBranch || strings.ContainsRune(req.GetBranch(), 0) {
		return nil, hostErrorf(ErrInvalidArgument, "branch is not a branch name")
	}
	if ok, retry := h.p.rates.forgeList.takeWithRetry(); !ok {
		return nil, rateLimited(retry, fmt.Sprintf("the plugin listed or read forge items more than %d times a minute", forgeListsPerMin))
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
	items, err := callPluginForge(ctx, h.p, func(ctx context.Context) (*protocol.ForgeItems, error) {
		return fa.List(ctx, t, &protocol.ForgeList{
			Root:    t.Path,
			Kind:    enumText(req.GetKind(), "FORGE_ITEM_KIND_"),
			State:   state,
			Branch:  req.GetBranch(),
			Max:     n,
			Current: req.GetCurrent(),
		})
	})
	if err != nil {
		return nil, err
	}
	resp := &hostapi.ForgeServiceListResponse{Forge: optionalEnum[hostapi.ForgeProvider](hostapi.ForgeProvider_value, "FORGE_PROVIDER_", items.GetForge()), Ops: forgeOps(items.GetOps())}
	for i, it := range items.GetItems() {
		if int64(i) == n {
			break
		}
		resp.Items = append(resp.Items, toHostForgeItem(it))
	}
	return resp, nil
}

// forgeOps are the operations of ops ForgeService.Run carries out.
func forgeOps(ops []string) []hostapi.ForgeOperation {
	var out []hostapi.ForgeOperation
	for _, op := range ops {
		if allowedForgeOps[op] {
			out = append(out, hostapi.ForgeOperation(hostapi.ForgeOperation_value["FORGE_OPERATION_"+strings.ToUpper(op)]))
		}
	}
	return out
}

func (h *host) ForgeView(ctx context.Context, req *hostapi.ForgeServiceViewRequest) (*hostapi.ForgeServiceViewResponse, error) {
	fa, err := h.forgeActions()
	if err != nil {
		return nil, err
	}
	if !forgeKinds[enumText(req.GetKind(), "FORGE_ITEM_KIND_")] {
		return nil, hostErrorf(ErrInvalidArgument, "kind %q must be \"pr\", \"issue\", \"run\", or \"release\"", enumText(req.GetKind(), "FORGE_ITEM_KIND_"))
	}
	number := int64(req.Number)
	switch req.Kind {
	case hostapi.ForgeItemKind_FORGE_ITEM_KIND_RUN:
		if req.ReleaseId != "" {
			return nil, hostErrorf(ErrInvalidArgument, "invalid forge item selector")
		}
		number, err = parseForgeID("run", req.RunId)
		if err != nil {
			return nil, err
		}
	case hostapi.ForgeItemKind_FORGE_ITEM_KIND_RELEASE:
		if req.RunId != "" || req.Number != 0 {
			return nil, hostErrorf(ErrInvalidArgument, "invalid forge item selector")
		}
		number, err = parseForgeID("release", req.ReleaseId)
		if err != nil {
			return nil, err
		}
	default:
		if req.RunId != "" || req.ReleaseId != "" || number == 0 && req.Kind != hostapi.ForgeItemKind_FORGE_ITEM_KIND_PR {
			return nil, hostErrorf(ErrInvalidArgument, "invalid forge item selector")
		}
	}
	if ok, retry := h.p.rates.forgeList.takeWithRetry(); !ok {
		return nil, rateLimited(retry, fmt.Sprintf("the plugin listed or read forge items more than %d times a minute", forgeListsPerMin))
	}
	t, _, err := h.resolveGitTarget(req.GetTarget(), h.p.m.cfg.Git)
	if err != nil {
		return nil, err
	}
	det, err := callPluginForge(ctx, h.p, func(ctx context.Context) (*protocol.ForgeDetail, error) {
		return fa.View(ctx, t, &protocol.ForgeView{Root: t.Path, Kind: enumText(req.GetKind(), "FORGE_ITEM_KIND_"), Number: number, NoFiles: req.GetNoFiles()})
	})
	if err != nil {
		return nil, err
	}
	body, _ := cut(det.GetBody(), maxGitOutput)
	resp := &hostapi.ForgeServiceViewResponse{
		Forge:    optionalEnum[hostapi.ForgeProvider](hostapi.ForgeProvider_value, "FORGE_PROVIDER_", det.GetForge()),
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
	for i, a := range det.GetAssets() {
		if i == maxForgeAssets {
			break
		}
		resp.Assets = append(resp.Assets, toHostForgeAsset(a))
	}
	return resp, nil
}

func (h *host) ForgeDiff(ctx context.Context, req *hostapi.ForgeServiceDiffRequest) (*hostapi.ForgeServiceDiffResponse, error) {
	fa, err := h.forgeActions()
	if err != nil {
		return nil, err
	}
	number := int64(req.Number)
	if number == 0 {
		return nil, hostErrorf(ErrInvalidArgument, "missing pull request number")
	}
	most := int(req.GetMax())
	switch {
	case most < 0:
		return nil, hostErrorf(ErrInvalidArgument, "max must not be below 0")
	case most == 0:
		most = forgeDiffDefault
	}
	most = min(most, forgeDiffMost)
	if ok, retry := h.p.rates.forgeList.takeWithRetry(); !ok {
		return nil, rateLimited(retry, fmt.Sprintf("the plugin listed or read forge items more than %d times a minute", forgeListsPerMin))
	}
	t, _, err := h.resolveGitTarget(req.GetTarget(), h.p.m.cfg.Git)
	if err != nil {
		return nil, err
	}
	return callPluginForge(ctx, h.p, func(ctx context.Context) (*hostapi.ForgeServiceDiffResponse, error) {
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
		return hostErrorf(ErrInvalidArgument, "%s must be UTF-8 text of at most %d bytes", what, most)
	}
	return nil
}

func (h *host) ForgeRun(ctx context.Context, req *hostapi.ForgeServiceRunRequest) (*hostapi.ForgeServiceRunResponse, error) {
	fa, err := h.forgeActions()
	if err != nil {
		return nil, err
	}
	if err := checkGesture(ctx, GestureAny); err != nil {
		return nil, fmt.Errorf("forge.run %w", err)
	}

	tag := req.GetTag()
	if err := validateJobTag(tag); err != nil {
		return nil, err
	}
	run, err := forgeRunRequest(req)
	if err != nil {
		return nil, err
	}
	timeout := gitRunTimeout
	if run.Op == protocol.ForgeOpMergeStack {
		timeout = stackRunTimeout
	}
	if ok, retry := h.p.rates.forgeRun.takeWithRetry(); !ok {
		return nil, rateLimited(retry, fmt.Sprintf("the plugin ran forge operations more than %d times a minute", forgeRunsPerMin))
	}
	t, _, err := h.resolveGitTarget(req.GetTarget(), h.p.m.cfg.Git)
	if err != nil {
		return nil, err
	}
	run.Root = t.Path
	jobID := "f" + nonce()
	jobCtx, cancel := context.WithTimeout(h.p.m.ctx, timeout)
	if err := jobRegistryFor(h.p).admit(ctx, jobID, JobKindForge, JobRunning, tag, cancel); err != nil {
		cancel()
		return nil, err
	}
	go h.p.runForgeJob(fa, jobID, t, run, jobCtx, cancel)
	return &hostapi.ForgeServiceRunResponse{JobId: jobID}, nil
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

func (p *plugin) runForgeJob(fa ForgeActions, jobID string, t GitTarget, run *protocol.ForgeRun, ctx context.Context, cancel context.CancelFunc) {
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
	result := &hostapi.ForgeResult{Output: trimmed}
	switch run.GetOp() {
	case protocol.ForgeOpRerun, protocol.ForgeOpCancel:
		result.RunId = formatForgeID(run.GetNumber())
	case protocol.ForgeOpDeleteRelease:
		// Release IDs may exceed uint32; callers track the deleted release ID in job metadata.
	default:
		if number := run.Number; number > 0 && number <= math.MaxUint32 {
			result.Number = uint32(number)
		}
	}
	p.finishJob(jobID, result, ClassifyHostError(forgeHostError(err)))
}

// Forge adapters may return plain gh CLI diagnostics across the daemon wire.
func forgeHostError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*HostError](err); ok {
		return err
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "http 429") || strings.Contains(msg, "too many requests") ||
		strings.Contains(msg, "rate limit exceeded") || strings.Contains(msg, "secondary rate limit") {
		return hostErrorf(ErrRateLimited, "%w", err)
	}
	return err
}

func formatForgeID(id int64) string {
	if id <= 0 {
		return ""
	}
	return strconv.FormatInt(id, 10)
}
func parseForgeID(what, s string) (int64, error) {
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id <= 0 || formatForgeID(id) != s {
		return 0, hostErrorf(ErrInvalidArgument, "invalid forge %s ID %q", what, s)
	}
	return id, nil
}
func formatRunID(id int64) string        { return formatForgeID(id) }
func parseRunID(s string) (int64, error) { return parseForgeID("run", s) }

func forgeRunRequest(q *hostapi.ForgeServiceRunRequest) (*protocol.ForgeRun, error) {
	r := new(protocol.ForgeRun)
	switch op := q.Op.(type) {
	case *hostapi.ForgeServiceRunRequest_PrCreate:
		v := op.PrCreate
		r.Op, r.Title, r.Body, r.Base, r.Draft = protocol.ForgeOpCreatePR, strings.TrimSpace(v.Title), v.Body, strings.TrimSpace(v.Base), v.Draft
	case *hostapi.ForgeServiceRunRequest_PrCheckout:
		r.Op, r.Number = protocol.ForgeOpCheckout, int64(op.PrCheckout.Number)
	case *hostapi.ForgeServiceRunRequest_PrFetch:
		r.Op, r.Number = protocol.ForgeOpFetchPR, int64(op.PrFetch.Number)
	case *hostapi.ForgeServiceRunRequest_Comment:
		v := op.Comment
		r.Op, r.Number, r.Kind, r.Body = protocol.ForgeOpComment, int64(v.Number), enumText(v.Kind, "FORGE_ITEM_KIND_"), v.Body
		if (r.Kind != protocol.ForgePR && r.Kind != protocol.ForgeIssue) || strings.TrimSpace(r.Body) == "" {
			return nil, hostErrorf(ErrInvalidArgument, "a comment needs an issue or PR and body")
		}
	case *hostapi.ForgeServiceRunRequest_Review:
		v := op.Review
		r.Op, r.Number, r.Kind, r.Body, r.Review = protocol.ForgeOpReview, int64(v.Number), protocol.ForgePR, v.Body, enumText(v.Review, "REVIEW_ACTION_")
	case *hostapi.ForgeServiceRunRequest_RunRerun:
		n, err := parseRunID(op.RunRerun.RunId)
		if err != nil {
			return nil, err
		}
		r.Op, r.Number, r.Failed = protocol.ForgeOpRerun, n, op.RunRerun.Failed
	case *hostapi.ForgeServiceRunRequest_RunCancel:
		n, err := parseRunID(op.RunCancel.RunId)
		if err != nil {
			return nil, err
		}
		r.Op, r.Number = protocol.ForgeOpCancel, n
	case *hostapi.ForgeServiceRunRequest_FileViewed:
		r.Op, r.Number, r.Paths = protocol.ForgeOpViewed, int64(op.FileViewed.Number), op.FileViewed.Paths
	case *hostapi.ForgeServiceRunRequest_FileUnviewed:
		r.Op, r.Number, r.Paths = protocol.ForgeOpUnviewed, int64(op.FileUnviewed.Number), op.FileUnviewed.Paths
	case *hostapi.ForgeServiceRunRequest_PrBase:
		r.Op, r.Number, r.Base = protocol.ForgeOpBase, int64(op.PrBase.Number), strings.TrimSpace(op.PrBase.Base)
	case *hostapi.ForgeServiceRunRequest_PrMerge:
		v := op.PrMerge
		r.Op, r.Number, r.Method = protocol.ForgeOpMerge, int64(v.Number), enumText(v.Method, "MERGE_METHOD_")
		if v.Head != "" {
			r.Heads = []string{v.Head}
		}
	case *hostapi.ForgeServiceRunRequest_StackMerge:
		v := op.StackMerge
		r.Op, r.Method, r.Base, r.Heads = protocol.ForgeOpMergeStack, enumText(v.Method, "MERGE_METHOD_"), strings.TrimSpace(v.Base), v.Heads
		if len(v.Numbers) == 0 || len(v.Numbers) > maxStackBranches || len(v.Heads) != len(v.Numbers) || len(v.Numbers) > 1 && r.Method != protocol.ForgeMergeCommit {
			return nil, hostErrorf(ErrInvalidArgument, "invalid stack_merge numbers, heads or method")
		}
		for _, n := range v.Numbers {
			if n == 0 {
				return nil, hostErrorf(ErrInvalidArgument, "invalid PR number")
			}
			r.Numbers = append(r.Numbers, int64(n))
		}
	case *hostapi.ForgeServiceRunRequest_ReleaseCreate:
		v := op.ReleaseCreate
		r.Op = protocol.ForgeOpCreateRelease
		r.Tag = strings.TrimSpace(v.Tag)
		r.Base = strings.TrimSpace(v.Target)
		r.Title = strings.TrimSpace(v.Title)
		r.Body = v.Body
		r.Draft = v.Draft
		r.Prerelease = v.Prerelease
		r.GenerateNotes = v.GenerateNotes
		if r.Tag == "" || strings.HasPrefix(r.Tag, "-") || strings.ContainsAny(r.Tag, " \t\r\n\x00") {
			return nil, hostErrorf(ErrInvalidArgument, "invalid release tag %q", r.Tag)
		}
		if r.Base != "" && (strings.HasPrefix(r.Base, "-") || strings.ContainsAny(r.Base, " \t\r\n\x00")) {
			return nil, hostErrorf(ErrInvalidArgument, "invalid release target %q", r.Base)
		}
	case *hostapi.ForgeServiceRunRequest_ReleaseDelete:
		n, err := parseForgeID("release", op.ReleaseDelete.ReleaseId)
		if err != nil {
			return nil, err
		}
		r.Op, r.Number = protocol.ForgeOpDeleteRelease, n
	case *hostapi.ForgeServiceRunRequest_IssueCreate:
		v := op.IssueCreate
		r.Op = protocol.ForgeOpCreateIssue
		r.Title = strings.TrimSpace(v.Title)
		r.Body = v.Body
		r.Labels = slices.Clone(v.Labels)
		r.Assignees = slices.Clone(v.Assignees)
		if r.Title == "" {
			return nil, hostErrorf(ErrInvalidArgument, "an issue needs a title")
		}
		if len(r.Labels) > forge.MaxLabels {
			return nil, hostErrorf(ErrInvalidArgument, "too many labels (max %d)", forge.MaxLabels)
		}
		if len(r.Assignees) > forge.MaxAssignees {
			return nil, hostErrorf(ErrInvalidArgument, "too many assignees (max %d)", forge.MaxAssignees)
		}
	case *hostapi.ForgeServiceRunRequest_PrDraft:
		v := op.PrDraft
		r.Op, r.Number, r.Draft = protocol.ForgeOpPRDraft, int64(v.Number), v.Draft
	case *hostapi.ForgeServiceRunRequest_PrEdit:
		v := op.PrEdit
		r.Op, r.Number = protocol.ForgeOpPREdit, int64(v.Number)
		r.Title = strings.TrimSpace(v.Title)
		if v.Body != nil {
			r.Body, r.UpdateBody = *v.Body, true
		}
		r.Labels = slices.Clone(v.Labels)
		r.UpdateLabels = v.UpdateLabels
		if r.Title == "" && !r.UpdateBody && len(r.Labels) == 0 && !r.UpdateLabels {
			return nil, hostErrorf(ErrInvalidArgument, "pr_edit needs a title, body, or labels")
		}
		if len(r.Labels) > forge.MaxLabels {
			return nil, hostErrorf(ErrInvalidArgument, "too many labels (max %d)", forge.MaxLabels)
		}
	default:
		return nil, hostErrorf(ErrInvalidArgument, "missing forge operation")
	}
	if r.Number == 0 && r.Op != protocol.ForgeOpCreatePR && r.Op != protocol.ForgeOpMergeStack && r.Op != protocol.ForgeOpCreateRelease && r.Op != protocol.ForgeOpCreateIssue {
		return nil, hostErrorf(ErrInvalidArgument, "missing forge item number")
	}
	if r.Op == protocol.ForgeOpViewed || r.Op == protocol.ForgeOpUnviewed {
		if len(r.Paths) == 0 || len(r.Paths) > maxForgeFiles {
			return nil, hostErrorf(ErrInvalidArgument, "invalid number of paths")
		}
	}
	for _, p := range r.Paths {
		if err := checkForgeText("path", p, maxForgePath); err != nil || p == "" {
			return nil, cmp.Or[error](err, hostErrorf(ErrInvalidArgument, "empty path"))
		}
	}
	for _, head := range r.Heads {
		if !commitPattern.MatchString(head) {
			return nil, hostErrorf(ErrInvalidArgument, "invalid commit %q", head)
		}
	}
	if (r.Op == protocol.ForgeOpBase || r.Op == protocol.ForgeOpMergeStack) && (r.Base == "" || strings.HasPrefix(r.Base, "-")) {
		return nil, hostErrorf(ErrInvalidArgument, "invalid base branch")
	}
	for _, l := range r.Labels {
		if err := checkForgeText("label", l, maxForgeName); err != nil {
			return nil, err
		}
	}
	for _, a := range r.Assignees {
		if err := checkForgeText("assignee", a, maxForgeName); err != nil {
			return nil, err
		}
	}
	if err := cmpErr(checkForgeText("title", r.Title, maxForgeTitle), checkForgeText("body", r.Body, maxForgeBody), checkForgeText("base", r.Base, maxForgeBranch), checkForgeText("tag", r.Tag, maxForgeBranch)); err != nil {
		return nil, err
	}
	return r, nil
}
