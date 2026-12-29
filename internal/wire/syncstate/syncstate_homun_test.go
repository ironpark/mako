package syncstate

import (
	"bytes"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/homun"
	hgen "github.com/ironpark/homun/gen"
	"google.golang.org/protobuf/proto"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/dev/mcp"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/crdt"
)

func genProtoHLC(baseWall int64, allowQuarantined bool) homun.Gen[*protocol.HLC] {
	nodes := []string{"na", "nb", "nc"}
	return homun.Custom(func(s *homun.Source) *protocol.HLC {
		hi := 3
		if allowQuarantined {
			hi = 4
		}
		switch s.Draw(hgen.IntRange(0, hi)) {
		case 0:
			// Exact tie zone to stress equal-HLC tie-breaking.
			return &protocol.HLC{
				WallTime: baseWall,
				Logical:  s.Draw(hgen.UintRange[uint32](0, 1)),
				NodeId:   s.Draw(hgen.OneOf(nodes...)),
			}
		case 1:
			// Counted stamp.
			return &protocol.HLC{
				WallTime: 0,
				Logical:  s.Draw(hgen.UintRange[uint32](1, 5)),
				NodeId:   s.Draw(hgen.OneOf(nodes...)),
			}
		case 2:
			// Normal timed stamp.
			return &protocol.HLC{
				WallTime: baseWall + s.Draw(hgen.IntRange[int64](-500, 500)),
				Logical:  s.Draw(hgen.UintRange[uint32](0, 4)),
				NodeId:   s.Draw(hgen.OneOf(nodes...)),
			}
		case 3:
			// Old stamp (eligible for tombstone compaction at baseWall+retentionMs+1000).
			return &protocol.HLC{
				WallTime: baseWall - 5000,
				Logical:  s.Draw(hgen.UintRange[uint32](0, 2)),
				NodeId:   s.Draw(hgen.OneOf(nodes...)),
			}
		default:
			// Quarantined ahead stamp.
			return &protocol.HLC{
				WallTime: ahead + s.Draw(hgen.IntRange[int64](0, 5))*1000,
				Logical:  s.Draw(hgen.UintRange[uint32](0, 3)),
				NodeId:   s.Draw(hgen.OneOf(nodes...)),
			}
		}
	})
}

func genPluginState(allowQuarantined bool) homun.Gen[*protocol.PluginConfigSyncState] {
	hg := genProtoHLC(phys, allowQuarantined)
	regURLs := []string{"https://r1.example", "https://r2.example"}
	plugIDs := []string{"plug-a", "plug-b"}
	settingKeys := []string{
		SettingSyncKey("plug-a", "", "theme"),
		SettingSyncKey("plug-b", "ws1", "mode"),
	}
	payloads := [][]byte{nil, []byte(`"v1"`), []byte(`"v2"`), []byte(`{"n":1}`)}

	return homun.Custom(func(s *homun.Source) *protocol.PluginConfigSyncState {
		st := &protocol.PluginConfigSyncState{}
		if s.Draw(hgen.Bool()) {
			st.NoDefaultRegistry = &protocol.BoolReg{Value: s.Draw(hgen.Bool()), Clock: s.Draw(hg)}
		}
		for _, u := range regURLs {
			if s.Draw(hgen.Bool()) {
				if st.Registries == nil {
					st.Registries = map[string]*protocol.ElementMeta{}
				}
				m := &protocol.ElementMeta{}
				if s.Draw(hgen.Bool()) {
					m.AddedAt = s.Draw(hg)
				}
				if s.Draw(hgen.Bool()) {
					m.RemovedAt = s.Draw(hg)
				}
				if s.Draw(hgen.Bool()) {
					m.Rank = s.Draw(hgen.OneOf("A", "V", "k"))
					m.RankClock = s.Draw(hg)
				}
				st.Registries[u] = m
			}
		}
		for _, id := range plugIDs {
			if s.Draw(hgen.Bool()) {
				if st.Installs == nil {
					st.Installs = map[string]*protocol.PluginInstallSyncEntry{}
				}
				st.Installs[id] = &protocol.PluginInstallSyncEntry{
					Installed: s.Draw(hgen.Bool()),
					Registry:  s.Draw(hgen.OneOf("", "default", "https://r1.example")),
					Key:       id,
					Version:   s.Draw(hgen.OneOf("1.0.0", "1.1.0")),
					Clock:     s.Draw(hg),
				}
			}
			if s.Draw(hgen.Bool()) {
				if st.Disabled == nil {
					st.Disabled = map[string]*protocol.BoolReg{}
				}
				st.Disabled[id] = &protocol.BoolReg{Value: s.Draw(hgen.Bool()), Clock: s.Draw(hg)}
			}
		}
		for _, k := range settingKeys {
			if s.Draw(hgen.Bool()) {
				if st.Settings == nil {
					st.Settings = map[string]*protocol.BytesReg{}
				}
				st.Settings[k] = &protocol.BytesReg{
					Value:   bytes.Clone(s.Draw(hgen.OneOf(payloads...))),
					Deleted: s.Draw(hgen.Bool()),
					Clock:   s.Draw(hg),
				}
			}
		}
		return st
	})
}

func genAgentState(allowQuarantined bool) homun.Gen[*protocol.AgentSyncState] {
	hg := genProtoHLC(phys, allowQuarantined)
	agentNames := []string{"claude", "custom-1"}
	mcpIDs := []string{"mcp-1", "mcp-2"}
	skillKeys := []string{"sk1", "sk1/sub/doc.md"}
	mpFiles := []string{"review.md", "deploy-1.md"}
	instFiles := []string{"chat-tex.md", "korean.md", "_common.md"}
	payloads := [][]byte{nil, []byte(`{"a":1}`), []byte(`{"a":2}`), []byte(`# prompt`)}

	genMap := func(s *homun.Source, keys []string) map[string]*protocol.BytesReg {
		var out map[string]*protocol.BytesReg
		for _, k := range keys {
			if s.Draw(hgen.Bool()) {
				if out == nil {
					out = map[string]*protocol.BytesReg{}
				}
				out[k] = &protocol.BytesReg{
					Value:   bytes.Clone(s.Draw(hgen.OneOf(payloads...))),
					Deleted: s.Draw(hgen.Bool()),
					Clock:   s.Draw(hg),
				}
			}
		}
		return out
	}

	return homun.Custom(func(s *homun.Source) *protocol.AgentSyncState {
		return &protocol.AgentSyncState{
			Agents:         genMap(s, agentNames),
			ContextServers: genMap(s, mcpIDs),
			Skills:         genMap(s, skillKeys),
			MetaPrompts:    genMap(s, mpFiles),
			Instructions:   genMap(s, instFiles),
		}
	})
}

func TestPluginAndAgentSyncSemilatticeHomun(t *testing.T) {
	plugGen := genPluginState(false)
	plugQGen := genPluginState(true)
	agentGen := genAgentState(false)
	agentQGen := genAgentState(true)

	homun.Check(t, func(t *homun.T) {
		// 1. PluginConfigSyncState semilattice + digest equality.
		pa := t.Draw("pa", plugGen)
		pb := t.Draw("pb", plugGen)
		pc := t.Draw("pc", plugGen)

		mergePlug := func(xs ...*protocol.PluginConfigSyncState) *protocol.PluginConfigSyncState {
			dst := &protocol.PluginConfigSyncState{}
			for _, x := range xs {
				MergePluginConfig(dst, x, nil, phys)
			}
			return dst
		}
		pab := mergePlug(pa, pb)
		pba := mergePlug(pb, pa)
		if !proto.Equal(pab, pba) {
			t.Fatalf("MergePluginConfig not commutative")
		}
		if !bytes.Equal(DigestPluginConfig(pab), DigestPluginConfig(pba)) {
			t.Fatalf("DigestPluginConfig mismatch on equal states")
		}
		if MergePluginConfig(pab, pb, nil, phys) {
			t.Fatalf("MergePluginConfig not idempotent")
		}
		pLeft := mergePlug(mergePlug(pa, pb), pc)
		pRight := mergePlug(pa, mergePlug(pb, pc))
		if !proto.Equal(pLeft, pRight) || !bytes.Equal(DigestPluginConfig(pLeft), DigestPluginConfig(pRight)) {
			t.Fatalf("MergePluginConfig not associative")
		}

		// CompactPluginConfig preserves live registries and is idempotent.
		liveBefore := LiveRegistries(pLeft)
		compactPhys := phys + retentionMs + 1000
		CompactPluginConfig(pLeft, compactPhys)
		if !slices.Equal(liveBefore, LiveRegistries(pLeft)) {
			t.Fatalf("CompactPluginConfig changed LiveRegistries: %v -> %v", liveBefore, LiveRegistries(pLeft))
		}
		if CompactPluginConfig(pLeft, compactPhys) {
			t.Fatalf("CompactPluginConfig not idempotent")
		}

		// 2. AgentSyncState semilattice + digest equality + equal-HLC BytesReg tie-break.
		aa := t.Draw("aa", agentGen)
		ab := t.Draw("ab", agentGen)
		ac := t.Draw("ac", agentGen)

		mergeAgent := func(xs ...*protocol.AgentSyncState) *protocol.AgentSyncState {
			dst := &protocol.AgentSyncState{}
			for _, x := range xs {
				MergeAgentConfig(dst, x, nil, phys)
			}
			return dst
		}
		aab := mergeAgent(aa, ab)
		aba := mergeAgent(ab, aa)
		if !proto.Equal(aab, aba) || !bytes.Equal(DigestAgentConfig(aab), DigestAgentConfig(aba)) {
			t.Fatalf("MergeAgentConfig not commutative")
		}
		if MergeAgentConfig(aab, ab, nil, phys) {
			t.Fatalf("MergeAgentConfig not idempotent")
		}
		aLeft := mergeAgent(mergeAgent(aa, ab), ac)
		aRight := mergeAgent(aa, mergeAgent(ab, ac))
		if !proto.Equal(aLeft, aRight) || !bytes.Equal(DigestAgentConfig(aLeft), DigestAgentConfig(aRight)) {
			t.Fatalf("MergeAgentConfig not associative")
		}
		// Equal-HLC deletion-vs-value tie-break check: deletion always beats value.
		tieHLC := &protocol.HLC{WallTime: phys, Logical: 7, NodeId: "na"}
		delSt := &protocol.AgentSyncState{Skills: map[string]*protocol.BytesReg{"sk1": {Deleted: true, Clock: tieHLC}}}
		valSt := &protocol.AgentSyncState{Skills: map[string]*protocol.BytesReg{"sk1": {Value: []byte("live"), Deleted: false, Clock: tieHLC}}}
		dv := mergeAgent(delSt, valSt)
		vd := mergeAgent(valSt, delSt)
		if !proto.Equal(dv, vd) || !dv.Skills["sk1"].GetDeleted() {
			t.Fatalf("equal-HLC BytesReg tie-break did not deterministically prefer deletion")
		}
		// CompactAgentConfig preserves non-deleted entries and is idempotent.
		liveAgents := map[string][]byte{}
		for k, r := range aLeft.GetAgents() {
			if !r.GetDeleted() {
				liveAgents[k] = bytes.Clone(r.GetValue())
			}
		}
		CompactAgentConfig(aLeft, compactPhys)
		for k, v := range liveAgents {
			got := aLeft.GetAgents()[k]
			if got == nil || got.GetDeleted() || !bytes.Equal(got.GetValue(), v) {
				t.Fatalf("CompactAgentConfig dropped or altered live agent %q", k)
			}
		}
		if CompactAgentConfig(aLeft, compactPhys) {
			t.Fatalf("CompactAgentConfig not idempotent")
		}

		// 3. HealPluginConfig & HealAgentConfig order preservation + idempotence.
		pq := t.Draw("pq", plugQGen)
		pClk := crdt.NewClock("na", true)
		var origOwnPQ []crdt.HLC
		var ptrOwnPQ []*protocol.HLC
		for h := range pluginConfigStamps(pq) {
			ch := ToHLC(h)
			if ch.NodeID == "na" && crdt.Quarantined(ch, phys) {
				origOwnPQ = append(origOwnPQ, ch)
				ptrOwnPQ = append(ptrOwnPQ, h)
			}
		}
		healedP := HealPluginConfig(pq, pClk, phys)
		if healedP != (len(origOwnPQ) > 0) {
			t.Fatalf("HealPluginConfig=%v want %v", healedP, len(origOwnPQ) > 0)
		}
		for i := range origOwnPQ {
			if crdt.Quarantined(ToHLC(ptrOwnPQ[i]), phys) {
				t.Fatalf("healed plugin stamp still quarantined: %v", ptrOwnPQ[i])
			}
			for j := range origOwnPQ {
				if crdt.Compare(origOwnPQ[i], origOwnPQ[j], "k") != crdt.Compare(ToHLC(ptrOwnPQ[i]), ToHLC(ptrOwnPQ[j]), "k") {
					t.Fatalf("HealPluginConfig reordered own stamps %d vs %d", i, j)
				}
			}
		}
		if HealPluginConfig(pq, pClk, phys) {
			t.Fatalf("HealPluginConfig not idempotent")
		}

		aq := t.Draw("aq", agentQGen)
		aClk := crdt.NewClock("na", true)
		var origOwnAQ []crdt.HLC
		var ptrOwnAQ []*protocol.HLC
		for h := range agentConfigStamps(aq) {
			ch := ToHLC(h)
			if ch.NodeID == "na" && crdt.Quarantined(ch, phys) {
				origOwnAQ = append(origOwnAQ, ch)
				ptrOwnAQ = append(ptrOwnAQ, h)
			}
		}
		healedA := HealAgentConfig(aq, aClk, phys)
		if healedA != (len(origOwnAQ) > 0) {
			t.Fatalf("HealAgentConfig=%v want %v", healedA, len(origOwnAQ) > 0)
		}
		for i := range origOwnAQ {
			if crdt.Quarantined(ToHLC(ptrOwnAQ[i]), phys) {
				t.Fatalf("healed agent stamp still quarantined: %v", ptrOwnAQ[i])
			}
			for j := range origOwnAQ {
				if crdt.Compare(origOwnAQ[i], origOwnAQ[j], "k") != crdt.Compare(ToHLC(ptrOwnAQ[i]), ToHLC(ptrOwnAQ[j]), "k") {
					t.Fatalf("HealAgentConfig reordered own stamps %d vs %d", i, j)
				}
			}
		}
		if HealAgentConfig(aq, aClk, phys) {
			t.Fatalf("HealAgentConfig not idempotent")
		}

		// Ensure no accidental quarantine leak on math.MaxInt64 merge.
		full := &protocol.AgentSyncState{}
		MergeAgentConfig(full, aq, nil, math.MaxInt64)
		if MergeAgentConfig(full, aq, nil, math.MaxInt64) {
			t.Fatalf("MergeAgentConfig(MaxInt64) not idempotent")
		}

		// 4. Secret-stripping sanitization: idempotent and zero secret leak.
		secretToken := fmt.Sprintf("SECRET_TOKEN_%d", t.Draw("sec_num", hgen.IntRange(1000, 9999)))
		endpointSecret := fmt.Sprintf("unix:///tmp/secret-%d.sock", t.Draw("ep_num", hgen.IntRange(1, 999)))
		rawAgent := agentspec.Agent{
			Command:  []string{"my-agent"},
			Args:     []string{"--fast"},
			Protocol: t.Draw("proto", hgen.OneOf("", "pty", "acp", "omp-rpc")),
			Env:      map[string]string{"API_KEY": secretToken},
			ACP: &agentspec.ACPSettings{
				Version:       "v2",
				Transport:     "http",
				Endpoint:      endpointSecret,
				AllowFS:       t.Draw("allow_fs", hgen.Bool()),
				AllowTerminal: t.Draw("allow_term", hgen.Bool()),
			},
			Profiles: []agentspec.Profile{
				{
					Name: "work",
					Env:  map[string]string{"PROFILE_SECRET": secretToken},
				},
			},
		}
		san1 := SanitizeAgent(rawAgent)
		san2 := SanitizeAgent(san1)
		if !SameAgent(san1, san2) {
			t.Fatalf("SanitizeAgent not idempotent")
		}
		if len(san1.Env) != 0 || (san1.ACP != nil && san1.ACP.Endpoint != "") || len(san1.Profiles[0].Env) != 0 {
			t.Fatalf("SanitizeAgent retained node-local secret fields: %+v", san1)
		}
		rawBytes, err := MarshalAgent(rawAgent)
		if err != nil {
			t.Fatalf("MarshalAgent: %v", err)
		}
		if strings.Contains(string(rawBytes), secretToken) || strings.Contains(string(rawBytes), endpointSecret) {
			t.Fatalf("MarshalAgent leaked secret into JSON: %s", rawBytes)
		}

		rawMCP := mcp.Server{
			AllowExtensionExec: true,
			Settings:           []byte(`{ "b": 1, "a": 2 }`),
			Command: &mcp.Command{
				Path: "/usr/bin/mcp",
				Args: []string{"serve"},
				Env:  map[string]string{"MCP_SECRET": secretToken},
			},
		}
		msan1 := SanitizeMCPServer(rawMCP)
		msan2 := SanitizeMCPServer(msan1)
		if !SameMCPServer(msan1, msan2) {
			t.Fatalf("SanitizeMCPServer not idempotent")
		}
		if msan1.AllowExtensionExec || (msan1.Command != nil && len(msan1.Command.Env) != 0) {
			t.Fatalf("SanitizeMCPServer retained node-local secret/exec fields: %+v", msan1)
		}
		mcpBytes, err := MarshalMCPServer(rawMCP)
		if err != nil {
			t.Fatalf("MarshalMCPServer: %v", err)
		}
		if strings.Contains(string(mcpBytes), secretToken) {
			t.Fatalf("MarshalMCPServer leaked secret into JSON: %s", mcpBytes)
		}
	}, homun.WithChecks(250))
}
