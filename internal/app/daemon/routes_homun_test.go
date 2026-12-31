package daemon

import (
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/mako/internal/mesh/meshroute"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type reportOpKind int

const (
	reportOpPut reportOpKind = iota
	reportOpDrop
	reportOpSetLive
	reportOpAdvanceTime
	reportOpPrune
	reportOpCheckFresh
)

type reportOp struct {
	Kind       reportOpKind
	Peer       string
	SessTag    int // 0=empty, 1=[s1], 2=[s1,s2]
	HopsTag    int // 0=empty, 1={n1:1}, 2={n1:1,n2:2}
	Live       bool
	AdvanceDur time.Duration
}

func makeTestSessions(tag int) []*protocol.SessionInfo {
	switch tag {
	case 1:
		return []*protocol.SessionInfo{{Id: "s1", Name: "one"}}
	case 2:
		return []*protocol.SessionInfo{{Id: "s1", Name: "one"}, {Id: "s2", Name: "two"}}
	default:
		return nil
	}
}

func makeTestHops(tag int) map[string]uint32 {
	switch tag {
	case 1:
		return map[string]uint32{"n1": 1}
	case 2:
		return map[string]uint32{"n1": 1, "n2": 2}
	default:
		return nil
	}
}

func TestPeerReportsFreshnessHomunSyncTest(t *testing.T) {
	peers := []string{"peer-a", "peer-b", "peer-c"}
	// Exact boundary durations around stateFresh (20s) and maxLiveReportAge (60s).
	durations := []time.Duration{
		5 * time.Second,
		15 * time.Second,
		20 * time.Second,
		21 * time.Second,
		40 * time.Second,
		61 * time.Second,
	}

	opGen := homun.Custom(func(s *homun.Source) reportOp {
		kind := s.Draw(gen.OneOf(
			reportOpPut,
			reportOpPut,
			reportOpAdvanceTime,
			reportOpAdvanceTime,
			reportOpSetLive,
			reportOpPrune,
			reportOpCheckFresh,
			reportOpDrop,
		))
		return reportOp{
			Kind:       kind,
			Peer:       s.Draw(gen.OneOf(peers...)),
			SessTag:    s.Draw(gen.IntRange(0, 2)),
			HopsTag:    s.Draw(gen.IntRange(0, 2)),
			Live:       s.Draw(gen.Bool()),
			AdvanceDur: s.Draw(gen.OneOf(durations...)),
		}
	})

	homun.Check(t, func(t *homun.T) {
		ops := t.Draw("ops", gen.SliceOf(opGen, 1, 35))

		sawLiveExempt := false
		sawLiveExpiredPast60s := false
		sawOfflineExpiredPast20s := false
		sawStaleIdenticalReput := false

		homun.SyncTest(t, func(t *homun.T) {
			var sut peerReports

			type modelEntry struct {
				sessTag int
				hopsTag int
				at      time.Time
			}
			modelFrom := map[string]modelEntry{}
			liveMap := map[string]bool{
				"peer-a": true,
				"peer-b": false,
				"peer-c": true,
			}
			var modelGen uint64

			isLive := func(p string) bool { return liveMap[p] }
			isCurrent := func(e modelEntry, now time.Time, live bool) bool {
				age := now.Sub(e.at)
				return age <= stateFresh || (live && age <= maxLiveReportAge)
			}

			for i, op := range ops {
				now := time.Now()
				switch op.Kind {
				case reportOpPut:
					sess := makeTestSessions(op.SessTag)
					hops := makeTestHops(op.HopsTag)
					gotSessChg, gotHopsChg := sut.put(op.Peer, meshroute.PeerReport{Sessions: sess, Hops: hops})

					prev, ok := modelFrom[op.Peer]
					wasFresh := ok && now.Sub(prev.at) <= stateFresh
					if ok && !wasFresh && prev.sessTag == op.SessTag && prev.hopsTag == op.HopsTag {
						sawStaleIdenticalReput = true
					}
					wantSessChg := !wasFresh || prev.sessTag != op.SessTag
					wantHopsChg := !wasFresh || prev.hopsTag != op.HopsTag
					modelFrom[op.Peer] = modelEntry{sessTag: op.SessTag, hopsTag: op.HopsTag, at: now}
					if wantSessChg || wantHopsChg {
						modelGen++
					}
					if gotSessChg != wantSessChg || gotHopsChg != wantHopsChg {
						t.Fatalf("step %d put(%s): changed=(%v,%v), want (%v,%v)",
							i, op.Peer, gotSessChg, gotHopsChg, wantSessChg, wantHopsChg)
					}
					if gotGen := sut.gen(); gotGen != modelGen {
						t.Fatalf("step %d put(%s): gen=%d, want %d", i, op.Peer, gotGen, modelGen)
					}

				case reportOpDrop:
					gotDropped := sut.drop(op.Peer)
					_, wantDropped := modelFrom[op.Peer]
					delete(modelFrom, op.Peer)
					if gotDropped != wantDropped {
						t.Fatalf("step %d drop(%s): got %v, want %v", i, op.Peer, gotDropped, wantDropped)
					}

				case reportOpSetLive:
					liveMap[op.Peer] = op.Live

				case reportOpAdvanceTime:
					time.Sleep(op.AdvanceDur)

				case reportOpPrune:
					gotSessExp, gotRoutesExp := sut.pruneExpired(isLive)
					var wantSessExp, wantRoutesExp bool
					for peer, e := range modelFrom {
						age := now.Sub(e.at)
						live := liveMap[peer]
						if live && age > stateFresh && age <= maxLiveReportAge {
							sawLiveExempt = true
						}
						if !isCurrent(e, now, live) {
							if live && age > maxLiveReportAge {
								sawLiveExpiredPast60s = true
							}
							if !live && age > stateFresh {
								sawOfflineExpiredPast20s = true
							}
							if e.sessTag > 0 {
								wantSessExp = true
							}
							if e.hopsTag > 0 {
								wantRoutesExp = true
							}
							delete(modelFrom, peer)
						}
					}
					if gotSessExp != wantSessExp || gotRoutesExp != wantRoutesExp {
						t.Fatalf("step %d pruneExpired: got=(%v,%v), want (%v,%v)",
							i, gotSessExp, gotRoutesExp, wantSessExp, wantRoutesExp)
					}

				case reportOpCheckFresh:
					got := sut.fresh(isLive)
					wantPeers := []string{}
					for peer, e := range modelFrom {
						age := now.Sub(e.at)
						live := liveMap[peer]
						if live && age > stateFresh && age <= maxLiveReportAge {
							sawLiveExempt = true
						}
						if isCurrent(e, now, live) {
							wantPeers = append(wantPeers, peer)
						} else if live && age > maxLiveReportAge {
							sawLiveExpiredPast60s = true
						} else if !live && age > stateFresh {
							sawOfflineExpiredPast20s = true
						}
					}
					gotPeers := make([]string, 0, len(got))
					for p := range got {
						gotPeers = append(gotPeers, p)
					}
					slices.Sort(wantPeers)
					slices.Sort(gotPeers)
					if !slices.Equal(gotPeers, wantPeers) {
						t.Fatalf("step %d fresh peers=%v, want %v", i, gotPeers, wantPeers)
					}
					for _, p := range wantPeers {
						e := modelFrom[p]
						wantHops := makeTestHops(e.hopsTag)
						if !maps.Equal(got[p].Hops, wantHops) {
							t.Fatalf("step %d fresh[%s].hops=%v, want %v", i, p, got[p].Hops, wantHops)
						}
						if !sameSessions(got[p].Sessions, makeTestSessions(e.sessTag)) {
							t.Fatalf("step %d fresh[%s].sessions mismatch", i, p)
						}
					}
				}
			}
		})

		t.Cover("live_exempt_between_20s_and_60s", 20, sawLiveExempt)
		t.Cover("live_expired_past_60s", 15, sawLiveExpiredPast60s)
		t.Cover("offline_expired_past_20s", 15, sawOfflineExpiredPast20s)
		t.Classify("stale_identical_reput_bumped_gen", sawStaleIdenticalReput)
	}, homun.WithChecks(250), homun.WithPropID("daemon_peer_reports_freshness_synctest"))
}
