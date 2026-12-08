package daemon

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/acp-go/acp2"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/acp"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	acpCatalogCacheTTL      = 24 * time.Hour
	acpCatalogEmptyCacheTTL = 1 * time.Hour
	acpCatalogNegCacheTTL   = 1 * time.Minute
	acpCatalogProbeTime     = 15 * time.Second
)

type acpCatalogEntry struct {
	key    string
	models []agent.ModelInfo
	at     time.Time
	gen    uint64
	empty  bool
	failed bool
}

type acpCatalogFlight struct {
	done   chan struct{}
	models []agent.ModelInfo
	err    error
}

type acpCatalogCache struct {
	mu      sync.Mutex
	gen     uint64
	entries map[string]acpCatalogEntry
	flights map[string]*acpCatalogFlight
	closed  bool           // closeAndWait began: the catalog file is written no more
	saves   sync.WaitGroup // writes of the catalog file taken and not yet done
}

func acpCatalogCacheKey(launch agentspec.Launch, isolateHome bool) string {
	binKey := acpBinaryCacheKey(launch.Command)
	if binKey == "" {
		binKey = strings.Join(launch.Command, "\x00")
	}
	ver := agentspec.ACPVersionAuto
	auth := ""
	if launch.ACP != nil {
		if v := strings.TrimSpace(launch.ACP.Version); v != "" {
			ver = v
		}
		auth = strings.TrimSpace(launch.ACP.AuthMethod)
	}
	iso := "0"
	if isolateHome {
		iso = "1"
	}
	envHash := hashACPConfigEnv(launch.Env)
	key := binKey + "\x00ver=" + ver + "\x00auth=" + auth + "\x00iso=" + iso + "\x00sb=" + launch.Sandbox + "\x00env=" + envHash
	// An endpoint-only agent has no command to tell it apart, so its
	// transport and endpoint do. Stdio keys stay as they were, so their
	// cached catalogs on disk remain valid.
	if t, err := launch.ACP.EffectiveTransport(); err == nil && t != agentspec.ACPTransportStdio {
		key += "\x00transport=" + t + "\x00endpoint=" + hashACPEndpoint(launch.ACP.Endpoint)
	}
	return key
}

// hashACPEndpoint hashes an ACP endpoint for a catalog key, so credentials
// or tokens in its URL never reach the disk cache file.
func hashACPEndpoint(endpoint string) string {
	sum := sha256.Sum256([]byte(endpoint))
	return hex.EncodeToString(sum[:8])
}

// hashACPConfigEnv hashes sorted non-session-scoped environment variables so
// provider/base-URL/API-endpoint env changes invalidate cached model catalogs
// without leaking env values into the disk cache file.
func hashACPConfigEnv(env map[string]string) string {
	if len(env) == 0 {
		return ""
	}
	h := sha256.New()
	wrote := false
	for _, k := range slices.Sorted(maps.Keys(env)) {
		if agent.IsSessionScopedEnv(k) || strings.HasPrefix(k, "AGENT_MAKO_") {
			continue
		}
		wrote = true
		_, _ = h.Write([]byte(k))
		_, _ = h.Write([]byte{'='})
		_, _ = h.Write([]byte(env[k]))
		_, _ = h.Write([]byte{0})
	}
	if !wrote {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

func cloneAgentModels(in []agent.ModelInfo) []agent.ModelInfo {
	if len(in) == 0 {
		return nil
	}
	out := make([]agent.ModelInfo, len(in))
	for i, m := range in {
		out[i] = agent.ModelInfo{
			ID:       m.ID,
			Name:     m.Name,
			Efforts:  slices.Clone(m.Efforts),
			Overflow: m.Overflow,
		}
	}
	return out
}

func (c *acpCatalogCache) get(agentName, key string) ([]agent.ModelInfo, bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[agentName]
	if !ok || (key != "" && e.key != key) {
		return nil, false, false
	}
	if e.failed {
		if time.Since(e.at) < acpCatalogNegCacheTTL {
			return nil, true, true
		}
		delete(c.entries, agentName)
		return nil, false, false
	}
	ttl := acpCatalogCacheTTL
	if e.empty {
		ttl = acpCatalogEmptyCacheTTL
	}
	if time.Since(e.at) >= ttl {
		delete(c.entries, agentName)
		return nil, false, false
	}
	return cloneAgentModels(e.models), true, false
}

func (c *acpCatalogCache) put(agentName, key string, models []agent.ModelInfo) uint64 {
	if agentName == "" {
		return 0
	}
	c.mu.Lock()
	if c.entries == nil {
		c.entries = map[string]acpCatalogEntry{}
	}
	c.gen++
	gen := c.gen
	c.entries[agentName] = acpCatalogEntry{
		key:    key,
		models: cloneAgentModels(models),
		at:     time.Now(),
		gen:    gen,
		empty:  len(models) == 0,
	}
	c.mu.Unlock()
	return gen
}

func (c *acpCatalogCache) isLatest(agentName string, gen uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[agentName]
	return ok && e.gen == gen
}

func (c *acpCatalogCache) putFailure(agentName, key string) {
	if agentName == "" {
		return
	}
	c.mu.Lock()
	if c.entries == nil {
		c.entries = map[string]acpCatalogEntry{}
	}
	// Do not overwrite a valid cached catalog with a transient failure.
	if prev, ok := c.entries[agentName]; ok && !prev.failed && prev.key == key {
		ttl := acpCatalogCacheTTL
		if prev.empty {
			ttl = acpCatalogEmptyCacheTTL
		}
		if time.Since(prev.at) < ttl {
			c.mu.Unlock()
			return
		}
	}
	c.gen++
	c.entries[agentName] = acpCatalogEntry{
		key:    key,
		at:     time.Now(),
		gen:    c.gen,
		failed: true,
	}
	c.mu.Unlock()
}

// admitSave reserves a catalog file write in c.saves while c is open.
// Serializing Add(1) with closeAndWait under c.mu ensures no write begins
// after closeAndWait and WaitGroup.Add never races with Wait.
func (c *acpCatalogCache) admitSave() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	c.saves.Add(1)
	return true
}

// save runs write synchronously if c is still open, tracked by c.saves.
func (c *acpCatalogCache) save(write func()) {
	if !c.admitSave() {
		return
	}
	defer c.saves.Done()
	write()
}

// saveLater runs write in a goroutine if c is still open, tracked by c.saves.
func (c *acpCatalogCache) saveLater(write func()) {
	if !c.admitSave() {
		return
	}
	go func() {
		defer c.saves.Done()
		write()
	}()
}

// closeAndWait rejects further catalog file writes and waits for those
// already admitted to finish.
func (c *acpCatalogCache) closeAndWait() {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	c.saves.Wait()
}

// writeACPModelCatalog writes agentName's catalog of generation gen to the
// daemon's folder, unless a newer one landed.
func (d *Daemon) writeACPModelCatalog(agentName, key string, gen uint64, models []agent.ModelInfo) {
	makoDir, err := d.configDir()
	if err != nil || makoDir == "" || !d.acpCatalog.isLatest(agentName, gen) {
		return
	}
	if err := acp.SaveCatalog(makoDir, agentName, key, models); err != nil {
		d.log.Debug("acp catalog save failed", "agent", agentName, "err", err)
	}
}

// recordACPModelCatalog updates both the in-memory and on-disk model catalog
// cache whenever a live base ACP session discovers model/effort options.
func (d *Daemon) recordACPModelCatalog(agentName string, launch agentspec.Launch, models []agent.ModelInfo) {
	if d == nil || agentName == "" || len(models) == 0 {
		return
	}
	key := acpCatalogCacheKey(launch, d.isolateHome())
	gen := d.acpCatalog.put(agentName, key, models)
	copied := cloneAgentModels(models)
	d.acpCatalog.saveLater(func() {
		d.writeACPModelCatalog(agentName, key, gen, copied)
	})
}

// liveACPModels returns discovered models from any running base ACP bridge for
// agentName whose cache key matches wantKey.
func (d *Daemon) liveACPModels(agentName, wantKey string) ([]agent.ModelInfo, bool) {
	d.acpMu.Lock()
	var bridges []*acpBridge
	for _, b := range d.acpBridges {
		if b != nil && b.agentName == agentName && b.profile == "" {
			bridges = append(bridges, b)
		}
	}
	d.acpMu.Unlock()
	isolateHome := d.isolateHome()
	for _, b := range bridges {
		if wantKey != "" && acpCatalogCacheKey(b.launch, isolateHome) != wantKey {
			continue
		}
		if models := b.discoveredModels(); len(models) > 0 {
			return models, true
		}
	}
	return nil, false
}

// listACPModelsLocal returns the discovered model catalog for a configured ACP
// agent.
//
// When refresh is false, it reads only from live matching sessions, the
// in-memory cache, and the on-disk cache (~/.mako/acp-catalog.json) without
// spawning external binaries or triggering secret-ref resolution (so opening
// the composer or listing prompt templates never produces surprise prompts or
// side effects).
//
// When refresh is true (e.g. clicking Refresh models in Settings ▸ Agents), it
// runs a coalesced, read-only ACP probe (preferring session/options when
// advertised, otherwise session/new followed by session/delete/close) and
// persists the result (including verified empty results) to memory and disk.
func (d *Daemon) listACPModelsLocal(
	ctx context.Context,
	name string,
	configured map[string]agentspec.Agent,
	refresh bool,
) (*protocol.AgentModels, error) {
	isolateHome := d.isolateHome()
	launch, err := agentspec.ResolveWith(name, "", nil, nil, agentspec.ResolveOptions{}, configured)
	if err != nil {
		if !refresh {
			if models, ok, failed := d.acpCatalog.get(name, ""); ok && !failed {
				return &protocol.AgentModels{Models: toProtoModels(models)}, nil
			}
			if makoDir, cerr := d.configDir(); cerr == nil && makoDir != "" {
				if models, ok := acp.LoadCatalogWithEmptyTTL(makoDir, name, "", acpCatalogCacheTTL, acpCatalogEmptyCacheTTL); ok {
					return &protocol.AgentModels{Models: toProtoModels(models)}, nil
				}
			}
			return &protocol.AgentModels{}, nil
		}
		return nil, err
	}
	if !launch.IsACP() {
		return &protocol.AgentModels{}, nil
	}

	cacheKey := acpCatalogCacheKey(launch, isolateHome)
	if !refresh {
		if models, ok := d.liveACPModels(name, cacheKey); ok {
			d.acpCatalog.put(name, cacheKey, models)
			return &protocol.AgentModels{Models: toProtoModels(models)}, nil
		}
		if models, ok, failed := d.acpCatalog.get(name, cacheKey); ok {
			if failed {
				return &protocol.AgentModels{}, nil
			}
			return &protocol.AgentModels{Models: toProtoModels(models)}, nil
		}
		if makoDir, cerr := d.configDir(); cerr == nil && makoDir != "" {
			if models, ok := acp.LoadCatalogWithEmptyTTL(makoDir, name, cacheKey, acpCatalogCacheTTL, acpCatalogEmptyCacheTTL); ok {
				d.acpCatalog.put(name, cacheKey, models)
				return &protocol.AgentModels{Models: toProtoModels(models)}, nil
			}
		}
		return &protocol.AgentModels{}, nil
	}

	flightKey := name + "\x00" + cacheKey
	d.acpCatalog.mu.Lock()
	if d.acpCatalog.flights == nil {
		d.acpCatalog.flights = map[string]*acpCatalogFlight{}
	}
	if existing, ok := d.acpCatalog.flights[flightKey]; ok {
		d.acpCatalog.mu.Unlock()
		select {
		case <-existing.done:
			if existing.err != nil {
				return nil, existing.err
			}
			return &protocol.AgentModels{Models: toProtoModels(existing.models)}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	flight := &acpCatalogFlight{done: make(chan struct{})}
	d.acpCatalog.flights[flightKey] = flight
	d.acpCatalog.mu.Unlock()

	// Decouple the shared probe from the leader's caller context so one
	// cancelled caller does not abort the probe for coalesced followers or
	// poison the negative cache.
	baseCtx := d.ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	probeCtx, probeCancel := context.WithTimeout(context.WithoutCancel(baseCtx), acpCatalogProbeTime)

	go func() {
		defer probeCancel()
		models, perr := d.probeACPModelCatalog(probeCtx, name, launch, configured)
		if perr == nil {
			// Cache both non-empty and verified-empty successful probes.
			gen := d.acpCatalog.put(name, cacheKey, models)
			d.acpCatalog.save(func() {
				d.writeACPModelCatalog(name, cacheKey, gen, models)
			})
		} else if !errors.Is(perr, context.Canceled) && !errors.Is(perr, context.DeadlineExceeded) {
			d.acpCatalog.putFailure(name, cacheKey)
		}

		flight.models = cloneAgentModels(models)
		flight.err = perr

		d.acpCatalog.mu.Lock()
		if d.acpCatalog.flights[flightKey] == flight {
			delete(d.acpCatalog.flights, flightKey)
		}
		d.acpCatalog.mu.Unlock()

		close(flight.done)
	}()

	select {
	case <-flight.done:
		if flight.err != nil {
			return nil, flight.err
		}
		return &protocol.AgentModels{Models: toProtoModels(flight.models)}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// probeACPModelCatalog starts a short-lived, read-only ACP subprocess (or,
// for an endpoint-only agent, connects to its endpoint) in an empty temporary
// directory (with no MCP servers, no fs/*, and no terminal/* callbacks),
// prefers session/options when advertised (falling back to session/new +
// session/delete/close), waits for the child process to exit, and returns
// the discovered model/effort options.
func (d *Daemon) probeACPModelCatalog(
	probeCtx context.Context,
	agentName string,
	launch agentspec.Launch,
	configured map[string]agentspec.Agent,
) ([]agent.ModelInfo, error) {
	verPref, err := launch.ACP.EffectiveVersion()
	if err != nil {
		return nil, err
	}

	if err := d.resolveLaunchSecretsWith(probeCtx, agentName, "", nil, configured, &launch); err != nil {
		return nil, err
	}

	tempDir, err := os.MkdirTemp("", "mako-acp-catalog-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tempDir)

	sandboxHome, err := d.withSandboxHome(agentName, &launch)
	if err != nil {
		return nil, err
	}

	probeID := "acp-probe-" + conversationUUID()
	var box *sandbox.Spec
	if launch.Sandbox != "" {
		spec, removeTemp, serr := d.newSandbox(probeID, agentName, launch.Sandbox, []string{tempDir}, sandboxHome, &launch.Launch)
		if serr != nil {
			return nil, serr
		}
		defer removeTemp()
		box = spec
	}

	parentCtx := d.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	bridgeCtx, bridgeCancel := context.WithCancel(parentCtx)
	stopGuard := context.AfterFunc(probeCtx, bridgeCancel)
	defer func() {
		stopGuard()
		bridgeCancel()
	}()

	b := &acpBridge{
		d:           d,
		sessionID:   probeID,
		agentName:   agentName,
		project:     tempDir,
		roots:       []string{tempDir},
		launch:      launch,
		box:         box,
		stderr:      newACPStderrTail(acpMaxStderrTailSize, nil),
		ctx:         bridgeCtx,
		cancel:      bridgeCancel,
		procExited:  make(chan struct{}),
		tools:       map[string]*acpToolState{},
		v2Terms:     map[string]*strings.Builder{},
		v2TermCodes: map[string]*int32{},
		v1Queue:     make(chan acpQueuedPrompt, 1),
	}

	// Strictly read-only probe: never enable client fs/* or terminal/* callbacks.
	ra, protoVer, err := b.spawnAndInitialize(bridgeCtx, verPref, false, false)
	if err != nil {
		b.killTrackedProcess()
		return nil, err
	}
	b.agent = ra
	b.protoVersion = protoVer
	defer func() {
		b.deleteEphemeralSession()
		_ = b.Close()
		// Wait for subprocess exit before deferred tempDir / sandbox removeTemp runs.
		_ = ra.Wait()
	}()

	if authMethod := strings.TrimSpace(acpAuthMethod(launch.ACP)); authMethod != "" {
		if err := b.authenticate(probeCtx, authMethod); err != nil {
			return nil, fmt.Errorf("acp authenticate %q: %w", authMethod, err)
		}
	}

	// Prefer sessionless session/options when the agent advertises it so we
	// never create an entry in the agent's persisted session history.
	if probed, err := b.probeSessionOptions(probeCtx); probed {
		if err != nil {
			return nil, err
		}
		return b.discoveredModels(), nil
	}

	if err := b.openOrResumeSession(probeCtx, nil, "", false); err != nil {
		return nil, err
	}
	return b.discoveredModels(), nil
}

func (b *acpBridge) probeSessionOptions(ctx context.Context) (bool, error) {
	if b.agent.V2 != nil {
		if b.agent.V2Init.GetCapabilities().GetSession().GetOptions() == nil {
			return false, nil
		}
		resp, err := b.agent.V2.GetSessionOptions(ctx, &acp2.SessionOptionsRequest{
			Cwd: acp2.AbsolutePath(b.project),
		})
		if err != nil {
			return true, err
		}
		if resp != nil {
			b.applyV2ConfigOptions(resp.ConfigOptions)
		}
		return true, nil
	}
	if b.agent.V1 != nil {
		if b.agent.V1Init.GetAgentCapabilities().GetSessionCapabilities().GetOptions() == nil {
			return false, nil
		}
		resp, err := b.agent.V1.GetSessionOptions(ctx, &acp1.SessionOptionsRequest{
			Cwd: b.project,
		})
		if err != nil {
			return true, err
		}
		if resp != nil {
			b.applyV1Modes(resp.Modes)
			b.applyV1ConfigOptions(resp.ConfigOptions)
		}
		return true, nil
	}
	return false, nil
}

func buildACPModelInfos(modelOpt, effortOpt acpConfigChoice) []agent.ModelInfo {
	if len(modelOpt.items) == 0 && len(modelOpt.values) == 0 {
		return nil
	}
	efforts := slices.Clone(effortOpt.values)
	if len(modelOpt.items) > 0 {
		out := make([]agent.ModelInfo, 0, len(modelOpt.items))
		seen := make(map[string]bool, len(modelOpt.items))
		for _, item := range modelOpt.items {
			if item.value == "" || seen[item.value] {
				continue
			}
			seen[item.value] = true
			out = append(out, agent.ModelInfo{
				ID:      item.value,
				Name:    cmp.Or(item.name, item.value),
				Efforts: slices.Clone(efforts),
			})
		}
		return out
	}
	out := make([]agent.ModelInfo, 0, len(modelOpt.values))
	seen := make(map[string]bool, len(modelOpt.values))
	for _, id := range modelOpt.values {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, agent.ModelInfo{
			ID:      id,
			Name:    id,
			Efforts: slices.Clone(efforts),
		})
	}
	return out
}
