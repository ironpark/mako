package syncstate

import (
	"bytes"
	"cmp"
	"fmt"
	"maps"
	"math"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/crdt"
)

// phys is the time the tests run at, in Unix ms.
const phys = int64(1_763_000_000_000)

// retentionMs is crdt.TombstoneRetention in milliseconds.
const retentionMs = int64(crdt.TombstoneRetention / time.Millisecond)

// ahead is a wall time further ahead of phys than crdt.MaxClockDrift.
const ahead = phys + int64(time.Hour/time.Millisecond)

func stamp(wall int64, logical uint32, node string) *protocol.HLC {
	return &protocol.HLC{WallTime: wall, Logical: logical, NodeId: node}
}

// TestHealPluginConfigKeepsReAddedRegistryLive is a registry removed and
// added again while the node's clock was ahead: healed, it must stay
// added, whichever order the maps are walked in.
func TestHealPluginConfigKeepsReAddedRegistryLive(t *testing.T) {
	for i := range 50 {
		st := &protocol.PluginConfigSyncState{
			Registries: map[string]*protocol.ElementMeta{},
			Settings:   map[string]*protocol.BytesReg{},
		}
		// Enough entries that the map walk differs from run to run.
		for j := range 8 {
			url := fmt.Sprintf("https://reg.example/%d", j)
			st.Registries[url] = &protocol.ElementMeta{
				RemovedAt: stamp(ahead, uint32(2*j), "self"),
				AddedAt:   stamp(ahead, uint32(2*j+1), "self"),
			}
		}
		// A setting set later still, then unset: the unset stays last.
		st.Settings[SettingSyncKey("p", "", "set")] = &protocol.BytesReg{Value: []byte(`1`), Clock: stamp(ahead, 100, "self")}
		st.Settings[SettingSyncKey("p", "", "unset")] = &protocol.BytesReg{Deleted: true, Clock: stamp(ahead, 101, "self")}
		other := stamp(phys-10, 0, "peer")
		st.NoDefaultRegistry = &protocol.BoolReg{Value: true, Clock: other}

		clock := crdt.NewClock("self", AnchoredPluginConfig(st, "self"))
		ObservePluginConfig(st, clock, phys)
		if !HealPluginConfig(st, clock, phys) {
			t.Fatal("nothing healed")
		}
		for url, m := range st.GetRegistries() {
			if !ElementLive(m, registryKey(url)) {
				t.Fatalf("run %d: %s flipped to removed: added %v removed %v", i, url, m.GetAddedAt(), m.GetRemovedAt())
			}
			if crdt.Quarantined(ToHLC(m.GetAddedAt()), phys) || !ToHLC(m.GetAddedAt()).After(ToHLC(other), "") {
				t.Fatalf("healed stamp %v is not after every other stamp", m.GetAddedAt())
			}
		}
		set := ToHLC(st.Settings[SettingSyncKey("p", "", "set")].GetClock())
		unset := ToHLC(st.Settings[SettingSyncKey("p", "", "unset")].GetClock())
		if !unset.After(set, "") {
			t.Fatalf("setting edits reordered: set %v unset %v", set, unset)
		}
		if !proto.Equal(st.GetNoDefaultRegistry().GetClock(), other) {
			t.Fatal("another node's stamp was healed")
		}
	}
}

// TestHealAgentConfigKeepsOrderAcrossMaps heals stamps spread over every
// map, meta prompts too, and checks their order among themselves holds.
func TestHealAgentConfigKeepsOrderAcrossMaps(t *testing.T) {
	st := &protocol.AgentSyncState{
		Agents:         map[string]*protocol.BytesReg{"bot": {Value: []byte(`{}`), Clock: stamp(ahead, 4, "self")}},
		ContextServers: map[string]*protocol.BytesReg{"mcp": {Deleted: true, Clock: stamp(ahead, 1, "self")}},
		Skills:         map[string]*protocol.BytesReg{"mako": {Value: []byte("x"), Clock: stamp(ahead, 3, "self")}},
		MetaPrompts: map[string]*protocol.BytesReg{
			"a.md": {Value: []byte("a"), Clock: stamp(ahead, 2, "self")},
			"b.md": {Value: []byte("b"), Clock: stamp(ahead, 4, "self")},
			"c.md": {Value: []byte("c"), Clock: stamp(ahead+1, 0, "self")},
		},
	}
	clock := crdt.NewClock("self", true)
	if !HealAgentConfig(st, clock, phys) {
		t.Fatal("nothing healed")
	}
	order := []crdt.HLC{
		ToHLC(st.ContextServers["mcp"].GetClock()),
		ToHLC(st.MetaPrompts["a.md"].GetClock()),
		ToHLC(st.Skills["mako"].GetClock()),
		ToHLC(st.Agents["bot"].GetClock()),
		ToHLC(st.MetaPrompts["c.md"].GetClock()),
	}
	for i := 1; i < len(order); i++ {
		if !order[i].After(order[i-1], "") {
			t.Fatalf("healed stamps out of order: %v", order)
		}
	}
	if ToHLC(st.Agents["bot"].GetClock()) != ToHLC(st.MetaPrompts["b.md"].GetClock()) {
		t.Fatal("equal stamps healed to different ones")
	}
	for h := range agentConfigStamps(st) {
		if crdt.Quarantined(ToHLC(h), phys) {
			t.Fatalf("stamp %v still quarantined", h)
		}
	}
}

// TestMergeEqualStampsConverges merges registers of one stamp and different
// payloads both ways round: both ends must hold the same.
func TestMergeEqualStampsConverges(t *testing.T) {
	h := stamp(phys, 3, "n")
	pa := &protocol.PluginConfigSyncState{
		NoDefaultRegistry: &protocol.BoolReg{Value: false, Clock: h},
		Installs:          map[string]*protocol.PluginInstallSyncEntry{"p": {Installed: true, Registry: "r1", Key: "k", Version: "1.0.0", Clock: h}},
		Disabled:          map[string]*protocol.BoolReg{"p": {Value: true, Clock: h}},
		Settings:          map[string]*protocol.BytesReg{SettingSyncKey("p", "", "k"): {Value: []byte(`"a"`), Clock: h}},
	}
	pb := &protocol.PluginConfigSyncState{
		NoDefaultRegistry: &protocol.BoolReg{Value: true, Clock: h},
		Installs:          map[string]*protocol.PluginInstallSyncEntry{"p": {Installed: true, Registry: "r1", Key: "k", Version: "1.0.1", Clock: h}},
		Disabled:          map[string]*protocol.BoolReg{"p": {Value: false, Clock: h}},
		Settings:          map[string]*protocol.BytesReg{SettingSyncKey("p", "", "k"): {Deleted: true, Clock: h}},
	}
	ab, ba := proto.CloneOf(pa), proto.CloneOf(pb)
	MergePluginConfig(ab, pb, nil, math.MaxInt64)
	MergePluginConfig(ba, pa, nil, math.MaxInt64)
	if !bytes.Equal(DigestPluginConfig(ab), DigestPluginConfig(ba)) {
		t.Fatalf("plugin config diverged:\nab %v\nba %v", ab, ba)
	}

	aa := &protocol.AgentSyncState{MetaPrompts: map[string]*protocol.BytesReg{"x.md": {Value: []byte("one"), Clock: h}}, Agents: map[string]*protocol.BytesReg{"bot": {Value: []byte(`{}`), Clock: h}}}
	ag := &protocol.AgentSyncState{MetaPrompts: map[string]*protocol.BytesReg{"x.md": {Value: []byte("two"), Clock: h}}, Agents: map[string]*protocol.BytesReg{"bot": {Deleted: true, Clock: h}}}
	ab2, ba2 := proto.CloneOf(aa), proto.CloneOf(ag)
	MergeAgentConfig(ab2, ag, nil, math.MaxInt64)
	MergeAgentConfig(ba2, aa, nil, math.MaxInt64)
	if !bytes.Equal(DigestAgentConfig(ab2), DigestAgentConfig(ba2)) {
		t.Fatalf("agent config diverged:\nab %v\nba %v", ab2, ba2)
	}
}

// TestRegistryTieAgreesWithLiveness: an add and a removal of one stamp
// leave a registry in, whether they arrive together or apart.
func TestRegistryTieAgreesWithLiveness(t *testing.T) {
	url := "https://reg.example/x"
	h := stamp(phys, 1, "n")
	dst := &protocol.PluginConfigSyncState{Registries: map[string]*protocol.ElementMeta{url: {AddedAt: h}}}
	MergePluginConfig(dst, &protocol.PluginConfigSyncState{Registries: map[string]*protocol.ElementMeta{url: {RemovedAt: h}}}, nil, math.MaxInt64)
	if !slices.Equal(LiveRegistries(dst), []string{url}) {
		t.Fatalf("LiveRegistries = %v", LiveRegistries(dst))
	}
}

func TestAnchoredConfig(t *testing.T) {
	cases := []struct {
		name string
		h    *protocol.HLC
		want bool
	}{
		{"own counted", stamp(0, 3, "self"), false},
		{"own timed", stamp(phys, 0, "self"), true},
		{"other counted", stamp(0, 1, "peer"), true},
		{"no node", stamp(0, 1, ""), false},
	}
	if AnchoredPluginConfig(&protocol.PluginConfigSyncState{}, "self") || AnchoredAgentConfig(nil, "self") {
		t.Fatal("an empty state is anchored")
	}
	for _, c := range cases {
		ps := &protocol.PluginConfigSyncState{Disabled: map[string]*protocol.BoolReg{"p": {Clock: c.h}}}
		as := &protocol.AgentSyncState{MetaPrompts: map[string]*protocol.BytesReg{"p.md": {Clock: c.h}}}
		if got := AnchoredPluginConfig(ps, "self"); got != c.want {
			t.Errorf("%s: AnchoredPluginConfig = %v", c.name, got)
		}
		if got := AnchoredAgentConfig(as, "self"); got != c.want {
			t.Errorf("%s: AnchoredAgentConfig = %v", c.name, got)
		}
	}
}

// TestFreshNodeYieldsToMesh: what a node stamps before it ever joined
// another's state loses to what the mesh had, however much later in real
// time it was made; once joined, its edits win as any other's.
func TestFreshNodeYieldsToMesh(t *testing.T) {
	mesh := &protocol.AgentSyncState{MetaPrompts: map[string]*protocol.BytesReg{"review.md": {Value: []byte("mesh"), Clock: stamp(phys-int64(time.Hour/time.Millisecond), 0, "old")}}}

	fresh := &protocol.AgentSyncState{}
	clock := crdt.NewClock("new", AnchoredAgentConfig(fresh, "new"))
	fresh.MetaPrompts = map[string]*protocol.BytesReg{"review.md": {Value: []byte("local default"), Clock: FromHLC(clock.Now(phys))}}
	if fresh.MetaPrompts["review.md"].GetClock().GetWallTime() != 0 {
		t.Fatal("a fresh node timed its stamp")
	}
	MergeAgentConfig(fresh, mesh, clock, phys)
	clock.Anchor()
	if got := string(fresh.MetaPrompts["review.md"].GetValue()); got != "mesh" {
		t.Fatalf("fresh node's default won over the mesh: %q", got)
	}
	if !AnchoredAgentConfig(fresh, "new") {
		t.Fatal("a joined state does not say its clock is anchored")
	}
	fresh.MetaPrompts["review.md"] = &protocol.BytesReg{Value: []byte("edited"), Clock: FromHLC(clock.Now(phys))}
	MergeAgentConfig(mesh, fresh, nil, phys)
	if got := string(mesh.MetaPrompts["review.md"].GetValue()); got != "edited" {
		t.Fatalf("joined node's edit lost: %q", got)
	}
}

func TestCompactConfig(t *testing.T) {
	old := stamp(phys-retentionMs-1, 0, "n")
	fresh := stamp(phys-retentionMs+1, 0, "n")
	counted := stamp(0, 9, "n")
	ps := &protocol.PluginConfigSyncState{
		Registries: map[string]*protocol.ElementMeta{
			"https://gone":      {AddedAt: stamp(1, 0, "n"), RemovedAt: old},
			"https://recent":    {AddedAt: stamp(1, 0, "n"), RemovedAt: fresh},
			"https://live":      {AddedAt: old},
			"https://counted":   {AddedAt: counted, RemovedAt: old},
			"https://readded":   {AddedAt: old, RemovedAt: stamp(1, 0, "n")},
			"https://ahead-rem": {AddedAt: old, RemovedAt: stamp(ahead, 0, "n")},
		},
		Installs: map[string]*protocol.PluginInstallSyncEntry{
			"gone": {Clock: old},
			"kept": {Installed: true, Clock: old},
		},
		Settings: map[string]*protocol.BytesReg{
			SettingSyncKey("p", "", "gone"): {Deleted: true, Clock: old},
			SettingSyncKey("p", "", "kept"): {Value: []byte(`1`), Clock: old},
			SettingSyncKey("p", "", "cnt"):  {Deleted: true, Clock: counted},
		},
		Disabled: map[string]*protocol.BoolReg{"p": {Clock: old}},
	}
	if !CompactPluginConfig(ps, phys) {
		t.Fatal("nothing compacted")
	}
	want := []string{"https://ahead-rem", "https://counted", "https://live", "https://readded", "https://recent"}
	if got := slices.Sorted(maps.Keys(ps.GetRegistries())); !slices.Equal(got, want) {
		t.Fatalf("registries kept = %v, want %v", got, want)
	}
	if got := slices.Sorted(maps.Keys(ps.GetInstalls())); !slices.Equal(got, []string{"kept"}) {
		t.Fatalf("installs kept = %v", got)
	}
	if got := slices.Sorted(maps.Keys(ps.GetSettings())); !slices.Equal(got, []string{SettingSyncKey("p", "", "cnt"), SettingSyncKey("p", "", "kept")}) {
		t.Fatalf("settings kept = %q", got)
	}
	if len(ps.GetDisabled()) != 1 {
		t.Fatal("a disabled flag, no tombstone, was dropped")
	}

	as := &protocol.AgentSyncState{
		Agents:         map[string]*protocol.BytesReg{"gone": {Deleted: true, Clock: old}, "live": {Value: []byte(`{}`), Clock: old}},
		ContextServers: map[string]*protocol.BytesReg{"gone": {Deleted: true, Clock: old}},
		Skills:         map[string]*protocol.BytesReg{"gone": {Deleted: true, Clock: old}, "recent": {Deleted: true, Clock: fresh}},
		MetaPrompts:    map[string]*protocol.BytesReg{"gone.md": {Deleted: true, Clock: old}, "live.md": {Value: []byte("x"), Clock: old}},
	}
	if !CompactAgentConfig(as, phys) || CompactAgentConfig(as, phys) {
		t.Fatal("compaction is not done in one pass")
	}
	if len(as.GetAgents()) != 1 || len(as.GetContextServers()) != 0 || len(as.GetSkills()) != 1 || len(as.GetMetaPrompts()) != 1 || as.GetMetaPrompts()["live.md"] == nil {
		t.Fatalf("agent config after compaction = %v", as)
	}
}

// Fuzzing ---------------------------------------------------------------------

// fuzzPhys is the time the fuzzed states are judged at; fuzzLater is one at
// which the stamps fuzzWall makes some expire and others not.
const (
	fuzzPhys  = int64(10_000_000_000)
	fuzzLater = fuzzPhys + retentionMs
)

// fuzzWall are the wall times a fuzzed stamp takes: counted, expiring at
// fuzzLater, not, and quarantined at fuzzPhys.
var fuzzWall = []int64{0, fuzzPhys - 5_000, fuzzPhys, fuzzPhys + 3_600_000, fuzzPhys + 3_600_001}

// gen draws fuzzed states from bytes, from small domains so that equal
// stamps with different payloads come up.
type gen struct{ data []byte }

func (g *gen) next(n int) int {
	if len(g.data) == 0 {
		return 0
	}
	b := g.data[0]
	g.data = g.data[1:]
	return int(b) % n
}

func (g *gen) stamp() *protocol.HLC {
	return stamp(fuzzWall[g.next(len(fuzzWall))], uint32(g.next(3)), []string{"a", "b"}[g.next(2)])
}

func (g *gen) maybeStamp() *protocol.HLC {
	if g.next(3) == 0 {
		return nil
	}
	return g.stamp()
}

func (g *gen) bytesReg() *protocol.BytesReg {
	r := &protocol.BytesReg{Clock: g.stamp()}
	if g.next(3) == 0 {
		r.Deleted = true
	} else {
		r.Value = []byte{byte('x' + g.next(3))}
	}
	return r
}

func (g *gen) bytesMap(keys []string) map[string]*protocol.BytesReg {
	m := map[string]*protocol.BytesReg{}
	for range g.next(4) {
		m[keys[g.next(len(keys))]] = g.bytesReg()
	}
	return m
}

func (g *gen) plugin() *protocol.PluginConfigSyncState {
	st := &protocol.PluginConfigSyncState{Registries: map[string]*protocol.ElementMeta{}, Installs: map[string]*protocol.PluginInstallSyncEntry{}, Disabled: map[string]*protocol.BoolReg{}}
	for range g.next(4) {
		m := &protocol.ElementMeta{AddedAt: g.maybeStamp(), RemovedAt: g.maybeStamp()}
		if m.AddedAt == nil && m.RemovedAt == nil {
			m.AddedAt = g.stamp()
		}
		if g.next(4) == 0 {
			m.Rank, m.RankClock = []string{"a", "b"}[g.next(2)], g.stamp()
		}
		st.Registries[[]string{"https://r0", "https://r1", "https://r2"}[g.next(3)]] = m
	}
	if g.next(2) == 0 {
		st.NoDefaultRegistry = &protocol.BoolReg{Value: g.next(2) == 0, Clock: g.stamp()}
	}
	for range g.next(3) {
		st.Installs[[]string{"p0", "p1"}[g.next(2)]] = &protocol.PluginInstallSyncEntry{
			Installed: g.next(2) == 0, Registry: []string{"", "https://r0"}[g.next(2)], Version: []string{"1", "2"}[g.next(2)], Clock: g.stamp(),
		}
	}
	for range g.next(3) {
		st.Disabled[[]string{"p0", "p1"}[g.next(2)]] = &protocol.BoolReg{Value: g.next(2) == 0, Clock: g.stamp()}
	}
	st.Settings = g.bytesMap([]string{SettingSyncKey("p0", "", "k"), SettingSyncKey("p0", "s", "k"), SettingSyncKey("p1", "", "k")})
	return st
}

func (g *gen) agent() *protocol.AgentSyncState {
	return &protocol.AgentSyncState{
		Agents:         g.bytesMap([]string{"bot", "claude"}),
		ContextServers: g.bytesMap([]string{"m0", "m1"}),
		Skills:         g.bytesMap([]string{"mako", "mako/ref/x.md"}),
		MetaPrompts:    g.bytesMap([]string{"a.md", "b.md", "c.md"}),
		Instructions:   g.bytesMap([]string{"chat-tex.md", "korean.md", "_common.md"}),
	}
}

// livePlugin is what of st shows: st without its tombstones.
func livePlugin(st *protocol.PluginConfigSyncState) *protocol.PluginConfigSyncState {
	out := proto.CloneOf(st)
	for url, m := range out.GetRegistries() {
		if !ElementLive(m, registryKey(url)) {
			delete(out.Registries, url)
		}
	}
	for id, e := range out.GetInstalls() {
		if !e.GetInstalled() {
			delete(out.Installs, id)
		}
	}
	dropDeleted(out.GetSettings())
	return out
}

func liveAgent(st *protocol.AgentSyncState) *protocol.AgentSyncState {
	out := proto.CloneOf(st)
	for _, m := range []map[string]*protocol.BytesReg{out.GetAgents(), out.GetContextServers(), out.GetSkills(), out.GetMetaPrompts(), out.GetInstructions()} {
		dropDeleted(m)
	}
	return out
}

func dropDeleted(m map[string]*protocol.BytesReg) {
	for k, r := range m {
		if r.GetDeleted() {
			delete(m, k)
		}
	}
}

// healed is one of a state's own quarantined stamps, before and after Heal.
type healed struct {
	at  *protocol.HLC
	old crdt.HLC
}

// checkHeal heals st as node "a" at fuzzPhys and checks that the stamps
// healed keep their order among themselves, come after every other stamp
// not quarantined, and are no longer quarantined; and that registries
// whose stamps were all either own or not quarantined stay as live as
// they were.
func checkHeal(t *testing.T, st *protocol.PluginConfigSyncState) {
	var own []healed
	var others []crdt.HLC
	seen := map[*protocol.HLC]bool{}
	for h := range pluginConfigStamps(st) {
		c := ToHLC(h)
		switch {
		case c.NodeID == "a" && crdt.Quarantined(c, fuzzPhys):
			if !seen[h] {
				seen[h] = true
				own = append(own, healed{h, c})
			}
		case !crdt.Quarantined(c, fuzzPhys):
			others = append(others, c)
		}
	}
	judged := map[string]bool{}
	live := map[string]bool{}
	for url, m := range st.GetRegistries() {
		judged[url] = true
		for _, h := range []*protocol.HLC{m.GetAddedAt(), m.GetRemovedAt()} {
			if c := ToHLC(h); c.NodeID != "a" && crdt.Quarantined(c, fuzzPhys) {
				judged[url] = false
			}
		}
		live[url] = ElementLive(m, registryKey(url))
	}

	clock := crdt.NewClock("a", AnchoredPluginConfig(st, "a"))
	ObservePluginConfig(st, clock, fuzzPhys)
	if got := HealPluginConfig(st, clock, fuzzPhys); got != (len(own) > 0) {
		t.Fatalf("HealPluginConfig = %v with %d own quarantined stamps", got, len(own))
	}
	order := func(a, b crdt.HLC) int {
		return cmp.Or(cmp.Compare(a.WallTime, b.WallTime), cmp.Compare(a.Logical, b.Logical))
	}
	for i, x := range own {
		now := ToHLC(x.at)
		if crdt.Quarantined(now, fuzzPhys) || now.NodeID != "a" {
			t.Fatalf("healed stamp %v", now)
		}
		for _, o := range others {
			if order(now, o) <= 0 {
				t.Fatalf("healed stamp %v not after %v", now, o)
			}
		}
		for _, y := range own[:i] {
			if order(x.old, y.old) != order(now, ToHLC(y.at)) {
				t.Fatalf("heal reordered %v, %v into %v, %v", x.old, y.old, now, ToHLC(y.at))
			}
		}
	}
	for url, m := range st.GetRegistries() {
		if judged[url] && ElementLive(m, registryKey(url)) != live[url] {
			t.Fatalf("heal flipped %s: %v", url, m)
		}
	}
}

// FuzzSyncStateMergeHeal checks the plugin and agent config CRDTs on
// states drawn from data: merging is commutative, associative and
// idempotent, equal stamps and all; healing keeps the order of what it
// heals; compacting keeps what shows, and a node that compacted settles
// back to its state on merging one that has not.
func FuzzSyncStateMergeHeal(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte("\x03\x01\x02\x03\x04\x00\x01\x02\x03\x04\x01\x02\x03\x04\x00\x01\x02\x03"))
	f.Add(bytes.Repeat([]byte{3, 1, 4, 1, 5, 9, 2, 6, 5, 3, 5, 8, 9, 7, 9}, 12))
	f.Fuzz(func(t *testing.T, data []byte) {
		g := &gen{data}
		p := []*protocol.PluginConfigSyncState{g.plugin(), g.plugin(), g.plugin()}
		a := []*protocol.AgentSyncState{g.agent(), g.agent(), g.agent()}

		mergeP := func(x, y *protocol.PluginConfigSyncState) *protocol.PluginConfigSyncState {
			out := proto.CloneOf(x)
			MergePluginConfig(out, y, nil, math.MaxInt64)
			return out
		}
		mergeA := func(x, y *protocol.AgentSyncState) *protocol.AgentSyncState {
			out := proto.CloneOf(x)
			MergeAgentConfig(out, y, nil, math.MaxInt64)
			return out
		}
		if !bytes.Equal(DigestPluginConfig(mergeP(p[0], p[1])), DigestPluginConfig(mergeP(p[1], p[0]))) {
			t.Fatalf("plugin merge not commutative:\n%v\n%v", mergeP(p[0], p[1]), mergeP(p[1], p[0]))
		}
		if !bytes.Equal(DigestAgentConfig(mergeA(a[0], a[1])), DigestAgentConfig(mergeA(a[1], a[0]))) {
			t.Fatalf("agent merge not commutative:\n%v\n%v", mergeA(a[0], a[1]), mergeA(a[1], a[0]))
		}
		if !bytes.Equal(DigestPluginConfig(mergeP(mergeP(p[0], p[1]), p[2])), DigestPluginConfig(mergeP(p[0], mergeP(p[1], p[2])))) {
			t.Fatal("plugin merge not associative")
		}
		if !bytes.Equal(DigestAgentConfig(mergeA(mergeA(a[0], a[1]), a[2])), DigestAgentConfig(mergeA(a[0], mergeA(a[1], a[2])))) {
			t.Fatal("agent merge not associative")
		}
		pm, am := mergeP(mergeP(p[0], p[1]), p[2]), mergeA(mergeA(a[0], a[1]), a[2])
		if MergePluginConfig(proto.CloneOf(pm), p[1], nil, math.MaxInt64) || MergeAgentConfig(proto.CloneOf(am), a[1], nil, math.MaxInt64) {
			t.Fatal("merging what was merged already changed the state")
		}

		checkHeal(t, proto.CloneOf(pm))
		ac := crdt.NewClock("a", true)
		ah := proto.CloneOf(am)
		HealAgentConfig(ah, ac, fuzzPhys)
		for h := range agentConfigStamps(ah) {
			if c := ToHLC(h); c.NodeID == "a" && crdt.Quarantined(c, fuzzPhys) {
				t.Fatalf("agent stamp %v left quarantined", c)
			}
		}

		pc, ac2 := proto.CloneOf(pm), proto.CloneOf(am)
		CompactPluginConfig(pc, fuzzLater)
		CompactAgentConfig(ac2, fuzzLater)
		if !proto.Equal(livePlugin(pm), livePlugin(pc)) {
			t.Fatalf("plugin compaction changed what shows:\n%v\n%v", livePlugin(pm), livePlugin(pc))
		}
		if !proto.Equal(liveAgent(am), liveAgent(ac2)) {
			t.Fatalf("agent compaction changed what shows:\n%v\n%v", liveAgent(am), liveAgent(ac2))
		}
		if CompactPluginConfig(proto.CloneOf(pc), fuzzLater) || CompactAgentConfig(proto.CloneOf(ac2), fuzzLater) {
			t.Fatal("compacting again dropped more")
		}
		ps, as := mergeP(pc, pm), mergeA(ac2, am)
		CompactPluginConfig(ps, fuzzLater)
		CompactAgentConfig(as, fuzzLater)
		if !bytes.Equal(DigestPluginConfig(ps), DigestPluginConfig(pc)) || !bytes.Equal(DigestAgentConfig(as), DigestAgentConfig(ac2)) {
			t.Fatal("a compacted node merging an uncompacted one did not settle back")
		}
	})
}
