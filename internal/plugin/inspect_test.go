package plugin

import (
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ironpark/mako/internal/plugin/hostapi"
	pluginmanifest "github.com/ironpark/mako/internal/plugin/manifest"
	"github.com/ironpark/mako/internal/wire/protocol"
	"google.golang.org/protobuf/proto"
)

func inspectForTest(t *testing.T, p *plugin) *protocol.PluginInspection {
	t.Helper()
	got, err := p.m.Inspect(p.id)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestInspectSubscriptionsAndWatchers(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		p := mailboxPlugin(t)
		p.read = true
		p.m.cfg.Git = newFakeGitHost()
		const path = "/repos/demo"
		scope := protocol.FolderScope("", path)
		key, _, _ := p.subscribe("panel", scope, "", View{})
		if err := p.configureSubscriptions(&Manifest{Events: []pluginmanifest.EventDecl{
			{ID: "lifecycle", Topics: []string{TopicSessionStarted}, Optional: true, Wake: true, Filter: pluginmanifest.EventFilter{Nodes: []string{"one", "two"}}},
			{ID: "disabled", Topics: []string{TopicSessionEnded}, Optional: true},
		}}); err != nil {
			t.Fatal(err)
		}
		if _, err := p.setSubscription("lifecycle", true, &hostapi.EventFilter{Nodes: []string{"one"}}); err != nil {
			t.Fatal(err)
		}
		if err := p.reconcileBlockSubscriptions(t.Context(), p.inst[key], []*hostapi.BlockSubscription{
			{Topic: "git.changed", Filter: &hostapi.EventFilter{PathGlobs: []string{"/repos/**"}}},
		}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		got := inspectForTest(t, p)
		if len(got.Subscriptions) != 3 || len(got.Watchers) != 1 {
			t.Fatalf("unexpected snapshot: %v", got)
		}
		block, disabled, enabled := got.Subscriptions[0], got.Subscriptions[1], got.Subscriptions[2]
		if block.Source != "block" || block.Id == "" || !block.Enabled || block.Block != "panel" || block.InstanceKey != key || !slices.Equal(block.Topics, []string{"git.changed"}) || !slices.Equal(block.Filter.PathGlobs, []string{"/repos/**"}) {
			t.Fatalf("block: %v", block)
		}
		if disabled.Id != "disabled" || disabled.Enabled || !disabled.Optional {
			t.Fatalf("disabled: %v", disabled)
		}
		if enabled.Id != "lifecycle" || enabled.Source != "manifest" || !enabled.Enabled || !enabled.Optional || !enabled.Wake || !slices.Equal(enabled.Filter.Nodes, []string{"one"}) {
			t.Fatalf("enabled: %v", enabled)
		}
		w := got.Watchers[0]
		if w.Kind != "git" || w.Path != path || w.InstanceKey != key || w.StartedAtMs != time.Now().UnixMilli() {
			t.Fatalf("watcher: %v", w)
		}

		if err := p.reconcileBlockSubscriptions(t.Context(), p.inst[key], nil); err != nil {
			t.Fatal(err)
		}
		after := inspectForTest(t, p)
		if len(after.Subscriptions) != 2 || len(after.Watchers) != 0 || len(got.Watchers) != 1 {
			t.Fatalf("after removing subscriptions: %v", after)
		}

		p.rotateInstallID()
		fenced := inspectForTest(t, p)
		if len(fenced.Subscriptions) != 2 || fenced.Subscriptions[1].Id != "lifecycle" || fenced.Subscriptions[1].Enabled {
			t.Fatalf("after install fence: %v", fenced.Subscriptions)
		}
	})
}

func TestInspectMailbox(t *testing.T) {
	t.Parallel()
	p := mailboxPlugin(t)
	p.read = true
	// A failed guaranteed event remains queued behind its circuit breaker.
	broken := BusEvent{Topic: "job.failed", SubscriptionID: "jobs", Payload: &hostapi.Job{JobId: "failed"}}
	if !p.enqueueMailboxEvent(broken, true, func(BusEvent) error { return errors.New("handler failed") }) {
		t.Fatal("guaranteed event refused")
	}
	for range p.m.lim.Failures {
		p.drainMailbox()
	}
	ok := func(BusEvent) error { return nil }
	for range orderedFamilyLimit + 1 {
		p.enqueueMailboxEvent(sessionUpdate(TopicSessionMessage, "s", &hostapi.AgentMessage{}), true, ok)
	}
	for range 2 {
		p.enqueueMailboxEvent(statusChange("s", 0, hostapi.SessionStatus_SESSION_STATUS_IDLE), true, ok)
	}
	got := inspectForTest(t, p)
	want := &protocol.PluginMailboxStats{QueuedGuaranteed: 1, QueuedOrdered: orderedFamilyLimit, QueuedMerged: 1, MergedCount: 1, DroppedCount: 1, ResyncCount: 1, BrokenHandlers: 1}
	if !proto.Equal(got.Mailbox, want) {
		t.Fatalf("mailbox: got %v, want %v", got.Mailbox, want)
	}
}

func TestInspectJobStores(t *testing.T) {
	t.Parallel()
	p, r := newJobTestPlugin(t, Config{})
	p.read = true
	admitGit(t, r, "history", JobRunning)
	if !r.commitTerminal("history", JobCompleted, &hostapi.GitResult{}, nil) {
		t.Fatal("history job refused")
	}
	runJobActorUntil(t, p, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.history) == 1
	})
	admitGit(t, r, "undelivered", JobRunning)
	if !r.commitTerminal("undelivered", JobFailed, nil, &HostError{Code: ErrPermissionDenied, Message: "denied\x1b"}) {
		t.Fatal("terminal refused")
	}
	ctx, revoke := p.bindInvocation(t.Context(), invocationContext{MountKey: instanceKeyOf("panel", "project:p", "tab")})
	defer revoke()
	if err := r.admit(ctx, "active", JobKindGit, JobPendingApproval, "refresh\u202e", func() {}); err != nil {
		t.Fatal(err)
	}
	got := inspectForTest(t, p)
	if len(got.Jobs) != 3 {
		t.Fatalf("jobs: %v", got.Jobs)
	}
	for _, job := range got.Jobs {
		if job.Store != job.JobId || job.Kind != "git" || job.CreatedAtMs <= 0 {
			t.Fatalf("unexpected job: %v", job)
		}
		switch job.Store {
		case "active":
			if job.Tag != `refresh\u202e` || job.OriginBlock != "panel" || job.OriginScope != "project:p" || job.Status != "pending-approval" || job.FinishedAtMs != 0 {
				t.Fatal(job)
			}
		case "undelivered":
			if job.Status != "failed" || job.ErrorCode != "permission-denied" || job.ErrorMessage != `denied\x1b` || job.FinishedAtMs < job.CreatedAtMs {
				t.Fatal(job)
			}
		case "history":
			if job.Status != "completed" || job.FinishedAtMs < job.CreatedAtMs || job.ErrorCode != "" {
				t.Fatal(job)
			}
		default:
			t.Fatal(job)
		}
	}
}

func TestInspectLegacyAPI(t *testing.T) {
	t.Parallel()
	r := newRig(t, testLimits, nil)
	r.write("old", map[string]string{ManifestName: "api = 1"})
	listed := r.fails("old", "legacy plugin API")
	got, err := r.m.Inspect("old")
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(got.Plugin, listed) || got.Mailbox == nil || got.Plugin.InstallId == 0 {
		t.Fatalf("snapshot: %v", got)
	}
	legacy := listed.GetLegacyApi()
	if legacy.GetGot() != 1 || legacy.GetWant() != 2 || legacy.GetMigrationHint() != "See docs/plugins.md#migrating-from-api-v1-to-api-v2" {
		t.Fatalf("diagnostic: %v", legacy)
	}
}

// A bad replacement retains the working version while exposing the new
// manifest's diagnostic. Restoring the working manifest clears the hint.
func TestInspectLegacyReload(t *testing.T) {
	t.Parallel()
	r := newRig(t, testLimits, nil)
	const id = "reloadable"
	current := manifest(id, nil, "")
	r.write(id, map[string]string{ManifestName: current, "main.js": block("", `ui.text("ok")`)})
	r.state(id, protocol.PluginReady)
	r.write(id, map[string]string{ManifestName: "api = 1"})
	r.info(id, func(p *protocol.PluginInfo) bool { return p.Stale })
	snapshot, err := r.m.Inspect(id)
	if err != nil {
		t.Fatal(err)
	}
	p := snapshot.GetPlugin()
	if p.GetLegacyApi().GetGot() != 1 || p.GetVersion() != "0.1.0" || p.GetState() != protocol.PluginReady {
		t.Fatalf("legacy replacement: %v", p)
	}
	r.write(id, map[string]string{ManifestName: current})
	restored := r.info(id, func(p *protocol.PluginInfo) bool { return !p.Stale })
	if restored.LegacyApi != nil || restored.Error != "" {
		t.Fatalf("restored: %v", restored)
	}
}
