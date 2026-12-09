package codexbridge

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/codex/appserver"
	"github.com/ironpark/mako/internal/agent/usage"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestCodexUsageReporterOrderingPendingCapAndTeardown(t *testing.T) {
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("CODEX_ACCESS_TOKEN", "")
	codexHome := t.TempDir()
	env := map[string]string{"CODEX_HOME": codexHome}

	c := usage.NewCollector()
	c.ProbeCodexAuth = func(context.Context, []string, []string, map[string]string) appserver.EffectiveAuth {
		return appserver.EffectiveAuth{Kind: appserver.CodexAuthChatGPT, ChatGPTAccountID: "acct-1"}
	}
	baseAcct := c.AccountOf("codex", env)
	r := NewUsageReporter(c, baseAcct)

	var lastEncoded atomic.Value
	r.SetAccountSink(func(enc string) { lastEncoded.Store(enc) })

	// Report 10 distinct windows + duplicate update on window 300 before resolution.
	// Pending map must stay bounded at max 8 windows and retain latest per Minutes.
	for i := int64(1); i <= 10; i++ {
		r.Report(&protocol.Usage{Limits: []*protocol.RateLimit{{Minutes: i * 60, Used: float64(i * 5), Resets: 1796396400}}})
	}
	// Update window 300 (5h) with a fresher value.
	r.Report(&protocol.Usage{Limits: []*protocol.RateLimit{{Minutes: 300, Used: 77, Resets: 1796396400}}})

	r.mu.Lock()
	pendLen := len(r.pending)
	r.mu.Unlock()
	if pendLen > MaxPendingRateLimitWindows {
		t.Fatalf("pending len = %d, exceeds max %d", pendLen, MaxPendingRateLimitWindows)
	}

	// Start async seq=1, then supersede with ResolveImmediate (seq=2) as ChatGPT.
	seq1, ok := r.BeginResolve(1, false)
	if !ok || seq1 != 1 {
		t.Fatalf("BeginResolve = (%d, %v), want (1, true)", seq1, ok)
	}
	if !r.ResolveImmediate(1, appserver.EffectiveAuth{Kind: appserver.CodexAuthChatGPT, ChatGPTAccountID: "acct-1"}) {
		t.Fatal("ResolveImmediate failed")
	}
	// Stale seq=1 trying to overwrite with NotLoggedIn MUST be ignored!
	if r.Resolve(1, seq1, appserver.EffectiveAuth{Kind: appserver.CodexAuthNotLoggedIn}) {
		t.Fatal("stale seq1 overwrote newer seq2")
	}

	// Verify flushed limits include updated 300m=77% and at most 8 windows.
	spec := usage.AgentSpec{Name: "codex", Program: "/bin/codex", Env: env}
	acc := c.Collect(t.Context(), []usage.AgentSpec{spec}, true).GetAccounts()[0]
	if acc.GetStatus() != "available" || len(acc.GetLimits()) > MaxPendingRateLimitWindows {
		t.Fatalf("flushed acc = %+v", acc)
	}
	found300 := false
	for _, lim := range acc.GetLimits() {
		if lim.GetMinutes() == 300 && lim.GetUsed() == 77 {
			found300 = true
		}
	}
	if !found300 {
		t.Fatalf("missing latest 300m=77%% in flushed limits: %+v", acc.GetLimits())
	}

	// Verify account sink updated with ProviderAccountID.
	enc, _ := lastEncoded.Load().(string)
	parsed, ok := usage.ParseAccount(enc)
	if !ok || parsed.ProviderAccountID != "acct-1" || parsed.NoAccount || parsed.Pending {
		t.Fatalf("encoded account = %q (%+v), want attributable acct-1", enc, parsed)
	}

	// Close cancels an in-flight async probe and clears pending state.
	probeCanceled := make(chan struct{})
	r.StartAsyncResolve(t.Context(), 1, true, func(ctx context.Context) appserver.EffectiveAuth {
		<-ctx.Done()
		close(probeCanceled)
		return appserver.EffectiveAuth{Kind: appserver.CodexAuthChatGPT}
	})
	r.Report(&protocol.Usage{Limits: []*protocol.RateLimit{{Minutes: 300, Used: 99}}})
	r.Close()

	select {
	case <-probeCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not cancel in-flight async probe")
	}
	r.mu.Lock()
	if len(r.pending) != 0 {
		t.Fatalf("pending not cleared on Close: %d", len(r.pending))
	}
	r.mu.Unlock()
}

func TestCodexOSSAndProfileHandlingInBootAuth(t *testing.T) {
	codexHome := t.TempDir()
	env := map[string]string{"CODEX_HOME": codexHome}
	if err := os.WriteFile(filepath.Join(codexHome, "gcp.config.toml"), []byte("model_provider = \"gcp\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var rpcCalls atomic.Int32
	mock := startMockCodexWSServer(t, func(id json.RawMessage, method string, _ json.RawMessage, reply func(any)) {
		rpcCalls.Add(1)
		reply(map[string]any{"id": id, "result": map[string]any{}})
	})
	client, err := appserver.DialAppServerWS(t.Context(), mock.wsURL(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	// --oss => immediate CodexAuthExternalProv, zero auth RPCs.
	gotOSS := ResolveBootAuth(t.Context(), client, env, appserver.SplitRemoteLaunch([]string{"codex", "--oss"}), "")
	if gotOSS.Kind != appserver.CodexAuthExternalProv || rpcCalls.Load() != 0 {
		t.Fatalf("--oss bootAuth = %+v, rpcCalls = %d", gotOSS, rpcCalls.Load())
	}

	// --local-provider ollama => immediate CodexAuthExternalProv, zero auth RPCs.
	gotLP := ResolveBootAuth(t.Context(), client, env, appserver.SplitRemoteLaunch([]string{"codex", "--local-provider", "ollama"}), "")
	if gotLP.Kind != appserver.CodexAuthExternalProv || gotLP.Provider != "ollama" || rpcCalls.Load() != 0 {
		t.Fatalf("--local-provider bootAuth = %+v, rpcCalls = %d", gotLP, rpcCalls.Load())
	}

	// -p gcp => immediate CodexAuthExternalProv from gcp.config.toml.
	gotGCP := ResolveBootAuth(t.Context(), client, env, appserver.SplitRemoteLaunch([]string{"codex", "-p", "gcp"}), "")
	if gotGCP.Kind != appserver.CodexAuthExternalProv || gotGCP.Provider != "gcp" || rpcCalls.Load() != 0 {
		t.Fatalf("-p gcp bootAuth = %+v, rpcCalls = %d", gotGCP, rpcCalls.Load())
	}

	// -p missing => fail-closed CodexAuthUnknown.
	gotMissing := ResolveBootAuth(t.Context(), client, env, appserver.SplitRemoteLaunch([]string{"codex", "-p", "missing"}), "")
	if gotMissing.Kind != appserver.CodexAuthUnknown || rpcCalls.Load() != 0 {
		t.Fatalf("-p missing bootAuth = %+v, rpcCalls = %d", gotMissing, rpcCalls.Load())
	}
}

func FuzzCodexUsageReporterOrdering(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11})
	f.Add([]byte{0, 5, 1, 1, 3, 2, 4, 1, 0, 5, 6})
	f.Add([]byte{2, 0, 1, 0, 3, 1, 5, 2, 0, 1, 6, 0, 1})

	f.Fuzz(func(t *testing.T, ops []byte) {
		c := usage.NewCollector()
		env := map[string]string{"CODEX_HOME": "/tmp/fuzz-codex-home", "OPENAI_BASE_URL": "", "CODEX_ACCESS_TOKEN": ""}
		baseAcct := c.AccountOf("codex", env)
		r := NewUsageReporter(c, baseAcct)
		defer r.Close()

		var (
			refClosed   bool
			refEpoch    uint64 = 1
			refSeq      uint64
			refResolved bool
			refChatGPT  bool
			refAcctID   string
			refPending  = map[int64]float64{}
			refOrder    []int64
			openSeqs    []struct {
				epoch uint64
				seq   uint64
			}
		)

		authForByte := func(b byte) appserver.EffectiveAuth {
			switch b % 6 {
			case 0:
				return appserver.EffectiveAuth{Kind: appserver.CodexAuthChatGPT, ChatGPTAccountID: "acct-A"}
			case 1:
				return appserver.EffectiveAuth{Kind: appserver.CodexAuthChatGPT, ChatGPTAccountID: "acct-B"}
			case 2:
				return appserver.EffectiveAuth{Kind: appserver.CodexAuthNotLoggedIn}
			case 3:
				return appserver.EffectiveAuth{Kind: appserver.CodexAuthAPIKey}
			case 4:
				return appserver.EffectiveAuth{Kind: appserver.CodexAuthExternalProv, Provider: "gcp"}
			default:
				return appserver.EffectiveAuth{Kind: appserver.CodexAuthUnknown}
			}
		}

		for i := 0; i+1 < len(ops); i += 2 {
			op := ops[i] % 7
			arg := ops[i+1]

			switch op {
			case 0:
				mins := int64(arg%12) * 60
				used := float64(arg % 101)
				r.Report(&protocol.Usage{Limits: []*protocol.RateLimit{{Minutes: mins, Used: used, Resets: 1796396400}}})
				if !refClosed && !refResolved && mins > 0 {
					if _, exists := refPending[mins]; !exists {
						if len(refPending) >= MaxPendingRateLimitWindows && len(refOrder) > 0 {
							evict := refOrder[0]
							refOrder = refOrder[1:]
							delete(refPending, evict)
						}
						refOrder = append(refOrder, mins)
					}
					refPending[mins] = used
				}

			case 1:
				ep := refEpoch
				if arg&1 != 0 && refEpoch > 1 {
					ep = refEpoch - 1
				}
				clearP := (arg & 2) != 0
				seq, ok := r.BeginResolve(ep, clearP)
				wantOK := !refClosed && ep >= refEpoch
				if ok != wantOK {
					t.Fatalf("BeginResolve(%d, %v) ok=%v, want %v", ep, clearP, ok, wantOK)
				}
				if ok {
					if ep > refEpoch || clearP || refResolved {
						clear(refPending)
						refOrder = nil
					}
					refEpoch = ep
					refSeq++
					if seq != refSeq {
						t.Fatalf("BeginResolve seq=%d, want %d", seq, refSeq)
					}
					refResolved = false
					refChatGPT = false
					refAcctID = ""
					openSeqs = append(openSeqs, struct{ epoch, seq uint64 }{ep, seq})
				}

			case 2:
				if len(openSeqs) == 0 {
					continue
				}
				idx := int(arg) % len(openSeqs)
				pick := openSeqs[idx]
				auth := authForByte(arg >> 2)
				applied := r.Resolve(pick.epoch, pick.seq, auth)
				wantApplied := !refClosed && (pick.epoch > refEpoch || (pick.epoch == refEpoch && pick.seq >= refSeq))
				if applied != wantApplied {
					t.Fatalf("Resolve(%d,%d) applied=%v, want %v (ref=%d,%d)", pick.epoch, pick.seq, applied, wantApplied, refEpoch, refSeq)
				}
				if applied {
					if pick.epoch > refEpoch {
						refEpoch = pick.epoch
						clear(refPending)
						refOrder = nil
					}
					refSeq = pick.seq
					refResolved = true
					refChatGPT = auth.IsChatGPT()
					refAcctID = auth.ChatGPTAccountID
					clear(refPending)
					refOrder = nil
				}

			case 3:
				ep := refEpoch
				if arg&1 != 0 && refEpoch > 1 {
					ep = refEpoch - 1
				}
				auth := authForByte(arg >> 1)
				applied := r.ResolveImmediate(ep, auth)
				wantApplied := !refClosed && ep >= refEpoch
				if applied != wantApplied {
					t.Fatalf("ResolveImmediate(%d) applied=%v, want %v", ep, applied, wantApplied)
				}
				if applied {
					refEpoch = ep
					refSeq++
					refResolved = true
					refChatGPT = auth.IsChatGPT()
					refAcctID = auth.ChatGPTAccountID
					clear(refPending)
					refOrder = nil
				}

			case 4:
				var ep, sq uint64
				switch arg & 3 {
				case 0:
					ep = refEpoch
					sq = refSeq
				case 1:
					ep = refEpoch + 1
					sq = 0
				case 2:
					ep = refEpoch
					if refSeq > 0 {
						sq = refSeq - 1
					}
				default:
					if refEpoch > 1 {
						ep = refEpoch - 1
					} else {
						ep = refEpoch
					}
					sq = refSeq
				}
				auth := authForByte(arg >> 2)
				applied := r.ResolveBoot(ep, sq, auth)
				wantApplied := !refClosed && (ep > refEpoch || (ep == refEpoch && sq >= refSeq))
				if applied != wantApplied {
					t.Fatalf("ResolveBoot(%d,%d) applied=%v, want %v (ref=%d,%d)", ep, sq, applied, wantApplied, refEpoch, refSeq)
				}
				if applied {
					refEpoch = ep
					refSeq = max(refSeq, sq) + 1
					refResolved = true
					refChatGPT = auth.IsChatGPT()
					refAcctID = auth.ChatGPTAccountID
					clear(refPending)
					refOrder = nil
				}

			case 5:
				ep := refEpoch
				auth := authForByte(arg)
				applied := r.EnsureBootResolved(ep, auth)
				wantApplied := !refClosed && !refResolved
				if applied != wantApplied {
					t.Fatalf("EnsureBootResolved(%d) applied=%v, want %v", ep, applied, wantApplied)
				}
				if applied {
					refSeq++
					refResolved = true
					refChatGPT = auth.IsChatGPT()
					refAcctID = auth.ChatGPTAccountID
					clear(refPending)
					refOrder = nil
				}

			case 6:
				if arg%4 == 0 {
					r.Close()
					refClosed = true
					refResolved = false
					refChatGPT = false
					refAcctID = ""
					clear(refPending)
					refOrder = nil
				}
			}

			r.mu.Lock()
			if len(r.pending) > MaxPendingRateLimitWindows {
				r.mu.Unlock()
				t.Fatalf("pending len %d > max %d", len(r.pending), MaxPendingRateLimitWindows)
			}
			if refClosed && len(r.pending) != 0 {
				r.mu.Unlock()
				t.Fatalf("pending non-empty after Close: %d", len(r.pending))
			}
			if len(r.pending) != len(refPending) {
				gotLen := len(r.pending)
				r.mu.Unlock()
				t.Fatalf("pending len=%d, ref=%d (closed=%v resolved=%v)", gotLen, len(refPending), refClosed, refResolved)
			}
			r.mu.Unlock()

			gotAcct, hasAcct := r.CurrentAccount()
			if refClosed {
				if hasAcct {
					t.Fatalf("closed reporter still returned account %+v", gotAcct)
				}
			} else {
				wantHas := refResolved && refChatGPT
				if hasAcct != wantHas {
					t.Fatalf("CurrentAccount has=%v, want %v (refResolved=%v refChatGPT=%v)", hasAcct, wantHas, refResolved, refChatGPT)
				}
				if hasAcct && gotAcct.ProviderAccountID != refAcctID {
					t.Fatalf("CurrentAccount ProviderAccountID=%q, want %q", gotAcct.ProviderAccountID, refAcctID)
				}
			}
		}
	})
}
