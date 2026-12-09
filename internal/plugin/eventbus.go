package plugin

import (
	"cmp"
	"container/list"
	"errors"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/plugin/hostapi"
	"github.com/ironpark/mako/internal/wire/protocol"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

// The descriptor owns the public topic contract. The mailbox adds the local
// queue family and the operation used to combine pending payloads.
type DeliveryClass = hostapi.DeliveryClass

const (
	DeliveryGuaranteed = hostapi.DeliveryClass_DELIVERY_GUARANTEED
	DeliveryOrdered    = hostapi.DeliveryClass_DELIVERY_ORDERED
	DeliveryMerged     = hostapi.DeliveryClass_DELIVERY_MERGED

	terminalLimit      = 2048
	orderedFamilyLimit = 32
	mergedKeyLimit     = 64
	mergedByteLimit    = 256 << 10
)

type BusTopicSpec struct {
	Topic, Permission, Family string
	DeliveryClass             DeliveryClass
	WakeAllowed               bool
	CoalesceKey               func(BusEvent) string
	Merge                     func(first, next BusEvent) BusEvent
	payload                   protoreflect.MessageType
}

var busTopics = func() map[string]BusTopicSpec {
	topics := make(map[string]BusTopicSpec, len(hostapi.Topics))
	fields := (&hostapi.PluginEvent{}).ProtoReflect().Descriptor().Fields()
	for name, meta := range hostapi.Topics {
		descriptor := fields.ByName(protoreflect.Name(meta.Field)).Message()
		// The generated arm and its linked Go type must agree.
		payload, err := protoregistry.GlobalTypes.FindMessageByName(descriptor.FullName())
		if err != nil {
			panic(err)
		}
		s := BusTopicSpec{
			Topic: name, Permission: meta.Permission, Family: name, DeliveryClass: meta.DeliveryClass, WakeAllowed: meta.WakeAllowed,
			payload: payload,
		}
		switch name {
		case TopicSessionStarted, TopicSessionEnded, TopicSessionSlept:
			s.Family = "session.lifecycle"
		case TopicSessionStatus:
			s.CoalesceKey = func(e BusEvent) string { return e.Session }
			s.Merge = mergeStatus
		case "db.synced":
			s.CoalesceKey = func(e BusEvent) string { return e.Scope }
			s.Merge = mergeDB
		case "git.changed":
			s.CoalesceKey = func(e BusEvent) string { return e.Path }
			s.Merge = mergeGit
		case "settings.changed":
			// The bucket already includes the envelope scope.
			s.CoalesceKey = func(e BusEvent) string { return e.Payload.(*hostapi.SettingsChanged).GetKey() }
			s.Merge = func(_, next BusEvent) BusEvent { return next }
		}
		topics[name] = s
	}
	return topics
}()

type BusFilter struct {
	Scopes, Nodes, Projects, Sessions, PathGlobs []string
}

func (f BusFilter) Match(e BusEvent) bool {
	matches := func(values []string, value string) bool { return len(values) == 0 || slices.Contains(values, value) }
	if !matches(f.Scopes, e.Scope) || !matches(f.Nodes, e.Node) || !matches(f.Projects, e.Project) || !matches(f.Sessions, e.Session) {
		return false
	}
	if len(f.PathGlobs) == 0 {
		return true
	}
	if e.Path == "" {
		return false
	}
	for _, pattern := range f.PathGlobs {
		if ok, _ := path.Match(pattern, e.Path); ok {
			return true
		}
		// A literal directory (also spelled dir/**) matches its subtree.
		dir := strings.TrimSuffix(pattern, "/**")
		if dir != "" && !strings.ContainsAny(dir, `*?[\`) && strings.HasPrefix(e.Path, strings.TrimSuffix(dir, "/")+"/") {
			return true
		}
	}
	return false
}

// Payload is the generated protobuf message for the topic. Producers transfer
// immutable snapshots to the mailbox. A delayed producer supplies the install
// and auth generation captured when its work began.
type BusEvent struct {
	ID, Topic, SubscriptionID           string
	Scope, Node, Project, Session, Path string
	folderScope                         string
	projectScope                        string // owning project of a session, resolved from its scope
	Resync                              bool
	Origin                              *hostapi.EventOrigin
	EntityKind, EntityID                string
	InstallID, AuthEpoch, Seq           uint64
	Payload                             proto.Message
}

func mergeStatus(first, next BusEvent) BusEvent {
	n := proto.CloneOf(next.Payload.(*hostapi.SessionStatusChange))
	n.PreviousStatus = first.Payload.(*hostapi.SessionStatusChange).PreviousStatus
	next.Payload = n
	return next
}

func mergedStrings(a, b []string) []string {
	out := append(slices.Clone(a), b...)
	slices.Sort(out)
	return slices.Compact(out)
}

func mergeDB(first, next BusEvent) BusEvent {
	a, b := first.Payload.(*hostapi.DbSynced), next.Payload.(*hostapi.DbSynced)
	rows := uint64(a.Rows) + uint64(b.Rows)
	n := &hostapi.DbSynced{Tables: mergedStrings(a.Tables, b.Tables), Rows: uint32(min(rows, math.MaxUint32))}
	next.Resync = next.Resync || rows > math.MaxUint32
	next.Payload = n
	return next
}

func mergeGit(first, next BusEvent) BusEvent {
	next.Payload = &hostapi.GitChanged{Paths: mergedStrings(first.Payload.(*hostapi.GitChanged).Paths, next.Payload.(*hostapi.GitChanged).Paths)}
	return next
}

func (e BusEvent) size() int {
	return 64 + len(e.ID) + len(e.Topic) + len(e.SubscriptionID) + len(e.Scope) + len(e.Node) + len(e.Project) + len(e.folderScope) + len(e.projectScope) + len(e.Session) + len(e.Path) + len(e.EntityKind) + len(e.EntityID) + proto.Size(e.Origin) + proto.Size(e.Payload)
}

// Terminal events seal an entity until its producer reports a new start.
type entityKey struct {
	node, kind, id string
}
type terminalEvent struct {
	topic, id string
	order     *list.Element
}

func (b *pluginMailbox) reopen(key entityKey) {
	if end, ok := b.terminal[key]; ok {
		b.terminalOrder.Remove(end.order)
		delete(b.terminal, key)
		if key.kind == "session" {
			b.sessionTerminals--
		}
	}
}

func (b *pluginMailbox) markTerminal(key entityKey, ev BusEvent) {
	if _, exists := b.terminal[key]; exists {
		return // one entry for all matching subscriptions
	}
	if len(b.terminal) == terminalLimit {
		b.reopen(b.terminalOrder.Front().Value.(entityKey))
	}
	b.terminal[key] = terminalEvent{ev.Topic, ev.ID, b.terminalOrder.PushBack(key)}
	if key.kind == "session" {
		b.sessionTerminals++
	}
}

func (e BusEvent) entity() entityKey {
	return entityKey{e.Node, e.EntityKind, e.EntityID}
}

type handlerKey struct{ topic, subscription string }
type bucketKey struct {
	handlerKey
	entityKey
	scope, key string
}
type mailboxItem struct {
	event  BusEvent
	spec   BusTopicSpec
	wake   bool
	handle func(BusEvent) error
	bucket bucketKey
	bytes  int
}

// QueuedCount is the current depth. The remaining counters are cumulative.
type mailboxStats struct{ MergedCount, DroppedCount, ResyncCount, QueuedCount uint64 }

func (b *pluginMailbox) snapshotStats() mailboxStats {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.stats
}

// Each handler has a FIFO. Picking the smallest ingress sequence among ready
// heads preserves ordering across classes while a suspended handler can retain
// its guaranteed head. Ordered capacity is charged to the family across all
// subscriptions. Both sealed and open merge buckets count against the caps.
type pluginMailbox struct {
	mu                      sync.Mutex
	wakeCh                  chan struct{}
	generation, seq         uint64
	install, auth           uint64
	queues                  map[handlerKey][]*mailboxItem
	ordered                 map[string]int
	open                    map[bucketKey]*mailboxItem
	mergedKeys, mergedBytes int
	terminal                map[entityKey]terminalEvent
	terminalOrder           list.List
	sessionTerminals        int
	resync                  map[string]*mailboxItem
	failures                map[handlerKey]int
	controls                []func()
	subs                    map[string]busSubscription
	stats                   mailboxStats
}

func newPluginMailbox() *pluginMailbox {
	return &pluginMailbox{
		wakeCh:   make(chan struct{}, 1),
		queues:   make(map[handlerKey][]*mailboxItem),
		ordered:  make(map[string]int),
		open:     make(map[bucketKey]*mailboxItem),
		terminal: make(map[entityKey]terminalEvent),
		resync:   make(map[string]*mailboxItem),
		failures: make(map[handlerKey]int),
		subs:     make(map[string]busSubscription),
	}
}

func (b *pluginMailbox) signal() {
	select {
	case b.wakeCh <- struct{}{}:
	default:
	}
}

func (b *pluginMailbox) purge() {
	b.generation++
	clear(b.queues)
	clear(b.ordered)
	clear(b.open)
	clear(b.terminal)
	b.terminalOrder.Init()
	b.sessionTerminals = 0
	clear(b.resync)
	clear(b.failures)
	b.mergedKeys, b.mergedBytes = 0, 0
	b.stats.QueuedCount = 0
}

// Controls are host cleanup and survive permission changes. Removal ends the
// actor and releases the mailbox, including any remaining controls.
func (p *plugin) purgeMailbox() {
	b := p.mailbox
	b.mu.Lock()
	defer b.mu.Unlock()
	p.syncMailboxFenceLocked()
	b.purge()
}

func (p *plugin) resetMailboxHandlers() {
	b := p.mailbox
	b.mu.Lock()
	clear(b.failures)
	b.mu.Unlock()
	b.signal()
}

func (p *plugin) syncMailboxFenceLocked() {
	b := p.mailbox
	i, a := p.currentInstallID(), p.currentAuthEpoch()
	if b.install != i || b.auth != a {
		b.purge()
		if b.install != i {
			clear(b.subs)
		}
		b.install, b.auth = i, a
	}
}

func (p *plugin) enqueueControl(fn func()) {
	b := p.mailbox
	b.mu.Lock()
	defer b.mu.Unlock()
	select {
	case <-p.done:
		return
	case <-p.m.ctx.Done():
		return
	default:
	}
	p.syncMailboxFenceLocked()
	b.controls = append(b.controls, fn)
	b.signal()
}

func (p *plugin) enqueueMailboxEvent(ev BusEvent, wake bool, handle func(BusEvent) error) bool {
	return p.routeMailboxEvent(ev, &busSubscription{ID: ev.SubscriptionID, Wake: wake, Handle: handle})
}

// prepare resolves the generated payload arm and its canonical entity before
// entering the mailbox lock.
func (ev *BusEvent) prepare() (BusTopicSpec, bool) {
	spec, ok := busTopics[ev.Topic]
	if !ok {
		return BusTopicSpec{}, false
	}
	if ev.Payload == nil || !ev.Payload.ProtoReflect().IsValid() || ev.Payload.ProtoReflect().Type() != spec.payload {
		return BusTopicSpec{}, false
	}
	if ev.EntityKind == "" {
		switch hostapi.Topics[ev.Topic].EntityKey {
		case "session":
			ev.EntityKind, ev.EntityID = "session", cmp.Or(ev.EntityID, ev.Session)
		case "scope":
			ev.EntityKind, ev.EntityID = "scope", cmp.Or(ev.EntityID, ev.Scope)
		case "path":
			ev.EntityKind, ev.EntityID = "path", cmp.Or(ev.EntityID, ev.Path)
		case "payload.job_id":
			ev.EntityKind, ev.EntityID = "job", cmp.Or(ev.EntityID, ev.Payload.(*hostapi.Job).GetJobId())
		}
	}
	return spec, true
}

// Stamp once and fan out under one lock so a competing producer cannot put a
// terminal event between two deliveries of the same logical transition.
func (p *plugin) routeMailboxEvent(ev BusEvent, direct *busSubscription) bool {
	spec, ok := ev.prepare()
	if !ok {
		return false
	}
	if ev.InstallID == 0 {
		ev.InstallID, ev.AuthEpoch = p.currentInstallID(), p.currentAuthEpoch()
	}
	if !p.hasGrant(spec.Permission) {
		return false
	}
	state, _ := p.state()
	running := state == protocol.PluginRunning
	parkedGuarantee := spec.DeliveryClass == DeliveryGuaranteed && (state == protocol.PluginFailed || state == protocol.PluginDisabled)
	if !running && state != protocol.PluginReady && !parkedGuarantee {
		return false
	}
	b := p.mailbox
	b.mu.Lock()
	defer b.mu.Unlock()
	p.syncMailboxFenceLocked()
	select {
	case <-p.done:
		return false
	default:
	}
	if !p.fencedAuth(ev.InstallID, ev.AuthEpoch) {
		return false
	}

	b.seq++
	ev.Seq = b.seq
	if ev.ID == "" {
		ev.ID = strconv.FormatUint(ev.InstallID, 36) + "-" + strconv.FormatUint(ev.Seq, 36)
	}
	admit := func(sub busSubscription) bool {
		ev.SubscriptionID = sub.ID
		return sub.Handle != nil && b.admit(ev, spec, sub.Wake && spec.WakeAllowed, running, p.m.lim.Failures, sub.Handle)
	}
	if direct != nil {
		if direct.block != nil && b.subs[direct.ID].block != direct.block {
			return false
		}
		return admit(*direct)
	}
	accepted := false
	for _, s := range b.subs {
		if s.matches(ev) && admit(s) {
			accepted = true
		}
	}
	return accepted
}

func (b *pluginMailbox) loss(ev BusEvent, spec BusTopicSpec, handle func(BusEvent) error) {
	b.stats.DroppedCount++
	if _, pending := b.resync[ev.SubscriptionID]; pending {
		return
	}
	b.stats.ResyncCount++
	// Keep just the route and authority, even if the dropped payload exceeded
	// the entire mailbox budget.
	marker := &mailboxItem{spec: spec, event: BusEvent{
		ID: ev.ID, Topic: ev.Topic, Seq: ev.Seq, SubscriptionID: ev.SubscriptionID,
		InstallID: ev.InstallID, AuthEpoch: ev.AuthEpoch, Resync: true,
	}}
	marker.handle = handle
	marker.event.Payload = spec.payload.New().Interface()
	b.signal()
	b.resync[ev.SubscriptionID] = marker
}

func (b *pluginMailbox) admit(ev BusEvent, spec BusTopicSpec, wake, running bool, limit int, handle func(BusEvent) error) bool {

	entity := ev.entity()
	key := handlerKey{ev.Topic, ev.SubscriptionID}
	if ev.Topic == TopicSessionStarted {
		b.reopen(entity) // Explicit start of a new session lifetime.
	} else if end, done := b.terminal[entity]; done && (end.topic != ev.Topic || end.id != ev.ID) {
		b.stats.DroppedCount++
		return false
	}
	if spec.DeliveryClass != DeliveryMerged {
		// The old bucket keeps its position and capacity charge, but no
		// subsequent event can find it to merge across this boundary.
		for k := range b.open {
			if k.entityKey == entity {
				delete(b.open, k)
			}
		}
		switch ev.Topic {
		case TopicSessionEnded, "job.completed", "job.failed":
			b.markTerminal(entity, ev)
		}
	}
	if spec.DeliveryClass != DeliveryGuaranteed && b.failures[key] >= limit {
		b.loss(ev, spec, handle)
		return false
	}

	item := &mailboxItem{event: ev, spec: spec, wake: wake, handle: handle}
	switch spec.DeliveryClass {
	case DeliveryOrdered:
		if (!running && !wake) || b.ordered[spec.Family] >= orderedFamilyLimit {
			b.loss(ev, spec, handle)
			return false
		}
		b.ordered[spec.Family]++
	case DeliveryMerged:
		item.bucket = bucketKey{key, entity, ev.Scope, spec.CoalesceKey(ev)}
		item.bytes = ev.size()
		if item.bytes > mergedByteLimit {
			b.loss(ev, spec, handle)
			return false
		}
		if prev := b.open[item.bucket]; prev != nil {
			merged := spec.Merge(prev.event, ev)
			merged.Seq, merged.ID = prev.event.Seq, prev.event.ID
			merged.Resync = merged.Resync || prev.event.Resync
			size := merged.size()
			if b.mergedBytes-prev.bytes+size > mergedByteLimit {
				b.loss(ev, spec, handle)
				return false
			}
			b.mergedBytes += size - prev.bytes
			prev.event, prev.bytes, prev.handle = merged, size, handle
			if wake && !prev.wake {
				prev.wake = true
				b.signal()
			}
			b.stats.MergedCount++
			return true
		}
		if b.mergedKeys >= mergedKeyLimit || b.mergedBytes+item.bytes > mergedByteLimit {
			b.loss(ev, spec, handle)
			return false
		}
		b.mergedKeys++
		b.mergedBytes += item.bytes
		b.open[item.bucket] = item
	}
	b.queues[key] = append(b.queues[key], item)
	b.stats.QueuedCount++
	if b.failures[key] < limit {
		b.signal()
	}
	return true
}

func (b *pluginMailbox) removeHead(k handlerKey) {
	q := b.queues[k]
	item := q[0]
	q[0] = nil
	if len(q) == 1 {
		delete(b.queues, k)
	} else {
		b.queues[k] = q[1:]
	}
	switch item.spec.DeliveryClass {
	case DeliveryOrdered:
		b.ordered[item.spec.Family]--
	case DeliveryMerged:
		if b.open[item.bucket] == item {
			delete(b.open, item.bucket)
		}
		b.mergedKeys--
		b.mergedBytes -= item.bytes
	}
	b.stats.QueuedCount--
}

// A guaranteed head stays in the queue through invocation, until finish sees
// its acknowledgement. Others detach before guest entry so a concurrent merge
// can never mutate an in-flight event.
func (b *pluginMailbox) next(limit int) *mailboxItem {
	var head *mailboxItem
	var key handlerKey
	for k, q := range b.queues {
		if b.failures[k] >= limit {
			continue
		}
		if head == nil || q[0].event.Seq < head.event.Seq {
			head, key = q[0], k
		}
	}
	var standalone *mailboxItem
	for sub, marker := range b.resync {
		k := handlerKey{marker.event.Topic, sub}
		if marker.handle == nil || b.failures[k] >= limit || (head != nil && (sub == key.subscription || marker.event.Seq >= head.event.Seq)) {
			continue
		}
		if standalone == nil || marker.event.Seq < standalone.event.Seq {
			standalone = marker
		}
	}
	if standalone != nil {
		delete(b.resync, standalone.event.SubscriptionID)
		return standalone
	}
	if head == nil {
		return nil
	}
	if b.resync[key.subscription] != nil {
		head.event.Resync = true
		delete(b.resync, key.subscription)
	}
	if head.spec.DeliveryClass != DeliveryGuaranteed {
		b.removeHead(key)
	}
	return head
}

func (b *pluginMailbox) finish(item *mailboxItem, err error, limit int) {
	key := handlerKey{item.event.Topic, item.event.SubscriptionID}
	if err == nil {
		delete(b.failures, key)
		if item.spec.DeliveryClass == DeliveryGuaranteed {
			b.removeHead(key)
		}
	} else {
		if item.spec.DeliveryClass != DeliveryGuaranteed {
			b.loss(item.event, item.spec, item.handle)
		}
		b.failures[key]++
		if b.failures[key] >= limit && item.spec.DeliveryClass != DeliveryGuaranteed {
			for len(b.queues[key]) > 0 {
				discard := b.queues[key][0]
				b.loss(discard.event, discard.spec, discard.handle)
				b.removeHead(key)
			}
		}
	}
	b.signal()
}

// One event per turn leaves ordinary actor work and shutdown selectable.
func (p *plugin) drainMailbox() {
	b := p.mailbox
	b.mu.Lock()
	p.syncMailboxFenceLocked()
	if len(b.controls) > 0 {
		fn := b.controls[0]
		b.controls[0] = nil
		b.controls = b.controls[1:]
		b.signal()
		b.mu.Unlock()
		fn()
		return
	}
	canRun := p.rt != nil && len(b.resync) > 0
	for k, q := range b.queues {
		if b.failures[k] >= p.m.lim.Failures {
			continue
		}
		// A non-waking ordered subscription can also lose its runtime
		// after admission but before the actor takes the event.
		for len(q) > 0 && p.rt == nil && !q[0].wake && q[0].spec.DeliveryClass == DeliveryOrdered {
			b.loss(q[0].event, q[0].spec, q[0].handle)
			b.removeHead(k)
			q = b.queues[k]
		}
		if len(q) > 0 && (p.rt != nil || slices.ContainsFunc(q, func(item *mailboxItem) bool { return item.wake })) {
			canRun = true
		}
	}
	b.mu.Unlock()
	if !canRun || p.ensure() != nil {
		return
	}

	b.mu.Lock()
	p.syncMailboxFenceLocked()
	generation := b.generation
	item := b.next(p.m.lim.Failures)
	var route *blockRoute
	if item != nil {
		route = b.subs[item.event.SubscriptionID].block
	}
	b.mu.Unlock()
	if item == nil {
		return
	}
	ev := item.event
	var err error
	if p.fencedAuth(ev.InstallID, ev.AuthEpoch) && p.hasGrant(item.spec.Permission) {
		err = item.handle(ev)
	}
	var over *limitError
	if errors.As(err, &over) && p.rt != nil {
		p.kill(over.msg)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	p.syncMailboxFenceLocked()
	if generation == b.generation && (route == nil || b.subs[ev.SubscriptionID].block == route) {
		b.finish(item, err, p.m.lim.Failures)
	}
}

// Mailbox handlers have a per-subscription circuit breaker.
func (p *plugin) invokeMailboxHandler(method string, args ...any) (string, error) {
	b, finish := p.newInvocationBudget(method, false)
	out, err := p.rt.invoke(b, method, args...)
	if err == nil {
		out, err = p.applyEffects(b, p.activeInstance, out)
	}
	finish()
	if !p.isInBackground() {
		p.lastUsed = time.Now()
	}
	err = classify(b, err)
	if over, ok := errors.AsType[*limitError](err); ok {
		p.kill(over.msg)
	}
	return out, err
}

// busSubscription is a host-side route. The same event ID is shared by
// matching subscriptions.
type busSubscription struct {
	ID     string
	Topics []string
	Filter BusFilter
	block  *blockRoute
	Wake   bool
	Handle func(BusEvent) error
}

func (p *plugin) subscribeBus(s busSubscription) {
	b := p.mailbox
	b.mu.Lock()
	defer b.mu.Unlock()
	p.syncMailboxFenceLocked()
	b.subs[s.ID] = s
}

func (b *pluginMailbox) hasBlockRoutes(in *instance) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, sub := range b.subs {
		if sub.block != nil && sub.block.instance == in {
			return true
		}
	}
	return false
}

func (b *pluginMailbox) removeBlockRoutes(in *instance) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, sub := range b.subs {
		if sub.block != nil && sub.block.instance == in {
			b.removeBlockRouteLocked(sub)
		}
	}
}

// A retired route cannot acknowledge queued events, including a guaranteed
// head parked behind its circuit breaker. Release their capacity with it.
func (b *pluginMailbox) removeBlockRouteLocked(sub busSubscription) {
	delete(b.subs, sub.ID)
	delete(b.resync, sub.ID)
	for _, topic := range sub.Topics {
		k := handlerKey{topic, sub.ID}
		delete(b.failures, k)
		for len(b.queues[k]) > 0 {
			b.removeHead(k)
		}
	}
}

func (p *plugin) busWanted(topic string) bool {
	b := p.mailbox
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, s := range b.subs {
		if slices.Contains(s.Topics, topic) {
			return true
		}
	}
	return false
}

func (p *plugin) publishBusEvent(ev BusEvent) { p.routeMailboxEvent(ev, nil) }

// A block route names one mounted declaration. Queued events retain that
// identity while successive renders keep the same subscription.
type blockRoute struct {
	instance        *instance
	generation      uint64
	declaration     *hostapi.BlockSubscription
	target          GitTarget
	inheritedScopes []string
}

func (s busSubscription) matches(e BusEvent) bool {
	if !slices.Contains(s.Topics, e.Topic) || !s.Filter.Match(e) {
		return false
	}
	b := s.block
	if b == nil {
		return true
	}
	if e.Topic == "git.changed" && (e.Path != b.target.Path || e.Node != b.target.Node) {
		return false
	}
	if len(s.Filter.Scopes) > 0 || b.instance.scopeKey == "" {
		return true
	}
	if e.Topic == "settings.changed" {
		return slices.Contains(b.inheritedScopes, e.Scope)
	}
	if (strings.HasPrefix(e.Topic, "session.") || strings.HasPrefix(e.Topic, "meta.")) && e.Project != "" {
		if b.instance.scopeKey == e.projectScope {
			return true
		}
		if b.instance.scopeKey == e.folderScope || b.instance.scopeKey == protocol.FolderScope(e.Node, e.Project) {
			return true
		}
	}
	return b.instance.scopeKey == e.Scope
}
