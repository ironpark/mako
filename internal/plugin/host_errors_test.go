package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/plugin/hostapi"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestGitTargetErrors(t *testing.T) {
	t.Parallel()
	p := mailboxPlugin(t)
	h := &host{p}
	g := newFakeGitHost()
	scope := protocol.FolderScope("", "/private")
	for _, tc := range []struct {
		target *hostapi.GitTarget
		code   ErrorCode
	}{
		{nil, ErrInvalidArgument}, {&hostapi.GitTarget{Scope: "project:p"}, ErrInvalidArgument},
		{&hostapi.GitTarget{Path: "/a/../b"}, ErrInvalidArgument},
		{&hostapi.GitTarget{Path: "relative"}, ErrInvalidArgument},
		{&hostapi.GitTarget{Scope: scope}, ErrPermissionDenied},
		{&hostapi.GitTarget{Path: "/private"}, ErrPermissionDenied},
	} {
		_, _, err := h.resolveGitTarget(tc.target, g)
		requireHostCode(t, err, tc.code)
	}
	root := t.TempDir()
	q := &hostapi.GitTarget{Path: root}
	if _, _, err := h.resolveGitTarget(q, LocalGit{}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	_, _, err := h.resolveGitTarget(q, LocalGit{})
	requireHostCode(t, err, ErrNotFound)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatal("lost filesystem cause")
	}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	_, _, err = h.resolveGitTarget(&hostapi.GitTarget{Path: file}, LocalGit{})
	requireHostCode(t, err, ErrInvalidArgument)
}

func TestHostRateLimitsReportRetry(t *testing.T) {
	t.Parallel()
	p := mailboxPlugin(t)
	cfg := &p.m.cfg
	cfg.Agents = &fakeAgents{}
	cfg.Asks = &fakeAsks{choices: []AgentChoice{{Agent: "a", Askable: true}}}
	cfg.Projects = func() []ProjectRoots { return []ProjectRoots{{ID: "p", Roots: []string{"/repo"}}} }
	cfg.Git, cfg.Forge, cfg.Decisions, cfg.Layout = newFakeGitHost(), &fakeForgeActions{}, &fakeDecisions{}, &fakeLayout{}
	p.bundled = true
	p.v.man.Permissions = []string{hostapi.PermGitRead, hostapi.PermGitWrite, hostapi.PermForgeRead, hostapi.PermForgeWrite, hostapi.PermAgentsAsk, hostapi.PermSessionsWrite, hostapi.PermDecision, hostapi.PermLayoutWrite}
	ctx, revoke := p.bindInvocation(t.Context(), invocationContext{Gesture: true})
	defer revoke()
	for _, tc := range []struct {
		method, request string
		limit           *rateLimit
	}{
		{"git.status", "{}", p.rates.gitRead},
		{"git.run", `{"op":"GIT_OPERATION_FETCH"}`, p.rates.gitRun},
		{"git.authenticate", "{}", p.rates.gitRun},
		{"forge.branchStatus", "{}", p.rates.forgeRead},
		{"forge.list", `{"kind":"FORGE_ITEM_KIND_PR"}`, p.rates.forgeList},
		{"forge.run", `{"runRerun":{"runId":"12"}}`, p.rates.forgeRun},
		{"messages.sendMessage", "{}", p.rates.messages},
		{"messages.startAgent", `{"project":"p","root":"/repo","prompt":"test","agent":"a"}`, p.rates.start},
		{"agents.askAgent", `{"project":"p","agent":"a","prompt":"test"}`, p.rates.ask},
		{"decision.evaluate", "{}", p.rates.decision},
		{"decision.submit", "{}", p.rates.decision},
		{"layout.patchLayout", "{}", p.rates.layout},
	} {
		t.Run(tc.method, func(t *testing.T) {
			for tc.limit.take() {
			}
			result, err := p.bridge(ctx, tc.method, []byte(tc.request), guestToken(ctx))
			if err != nil {
				t.Fatal(err)
			}
			var envelope struct {
				Error struct {
					Code         string
					RetryAfterMs uint32
				}
			}
			if err := json.Unmarshal(result, &envelope); err != nil {
				t.Fatal(err)
			}
			e := envelope.Error
			if e.Code != "ERROR_CODE_RATE_LIMITED" || e.RetryAfterMs == 0 || time.Duration(e.RetryAfterMs)*time.Millisecond > tc.limit.window+time.Millisecond {
				t.Fatalf("expected rate limit with a retry delay: %s", result)
			}
		})
	}
}

func TestDecisionUnavailableCause(t *testing.T) {
	t.Parallel()
	p := mailboxPlugin(t)
	h := &host{p}
	for _, d := range []DecisionHost{nil, &fakeDecisions{}} {
		p.m.cfg.Decisions = d
		_, err := h.DecisionEvaluate(t.Context(), &hostapi.EvaluateRequest{RequestJson: "{}"})
		requireHostCode(t, err, ErrUnavailable)
		if !errors.Is(err, ErrDecisionUnavailable) {
			t.Fatal("lost provider cause")
		}
	}
	p.m.cfg.Decisions = nil
	_, err := h.DecisionSubmit(t.Context(), &hostapi.SubmitRequest{})
	requireHostCode(t, err, ErrUnavailable)
}

func TestForgeUpstreamRateLimits(t *testing.T) {
	t.Parallel()
	p := mailboxPlugin(t)
	p.m.cfg.Git = LocalGit{}
	for _, message := range []string{"gh: HTTP 429", "API rate limit exceeded (HTTP 403)", "You have exceeded a secondary rate limit"} {
		cause := errors.New(message)
		p.m.cfg.Forge = &fakeForgeHost{fn: func(context.Context, GitTarget, string) (*ForgeBranch, error) { return nil, cause }}
		_, err := (&host{p}).ForgeBranchStatus(t.Context(), &hostapi.ForgeServiceBranchStatusRequest{Target: &hostapi.GitTarget{Path: t.TempDir()}})
		requireHostCode(t, err, ErrRateLimited)
		if !errors.Is(err, cause) {
			t.Fatal("lost forge diagnostic")
		}
	}
}

func TestAgentHostRejectsInvalidDeniedAndOverQuotaRequests(t *testing.T) {
	t.Parallel()
	p := mailboxPlugin(t)
	h := &host{p}
	agents := &inspectableFakeAgents{yolo: map[string]bool{"s": true}}
	p.m.cfg.Agents = agents
	_, err := h.MessagesSendMessage(t.Context(), &hostapi.SendMessageRequest{SessionId: "s"})
	requireHostCode(t, err, ErrInvalidArgument)
	_, err = h.MessagesSendMessage(t.Context(), &hostapi.SendMessageRequest{SessionId: "s", Text: "run"})
	requireHostCode(t, err, ErrPermissionDenied)
	p.m.cfg.Projects = func() []ProjectRoots { return []ProjectRoots{{ID: "p", Roots: []string{"/repo"}}} }
	agents.running = map[string]int{p.id: maxPluginAgents}
	_, err = h.MessagesStartAgent(t.Context(), &hostapi.StartAgentRequest{Project: "p", Root: "/repo", Agent: "a", Prompt: "test"})
	requireHostCode(t, err, ErrQuotaExceeded)
}
