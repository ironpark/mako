package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/acp"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/resume"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/skills"
	"github.com/ironpark/mako/internal/agent/sshdirect"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/app/daemon/acpbridge"
	"github.com/ironpark/mako/internal/app/daemon/codexbridge"
	"github.com/ironpark/mako/internal/app/daemon/launchgate"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/fsutil"
)

// startAttempt describes a single serialized session start to execute through
// the unified runStartAttempt pipeline.
type startAttempt struct {
	lease      *sessionstore.Lease // optional: when nil, runStartAttempt acquires LeaseStart
	id         string              // session ID (derived from lease when lease != nil)
	req        *protocol.OpenSession
	parent     string
	parentNode string
	owner      string
	origin     launchgate.SandboxOrigin
	remote     bool // direct SSH
	launcher   sessionLauncher
}

// startState holds mutable attempt-local state shared across runStartAttempt
// stages. It never mutates committed Record state until CommitRun (Invariant I1).
type startState struct {
	d                *Daemon
	lease            *sessionstore.Lease
	id               string
	req              *protocol.OpenSession
	env              map[string]string
	configured       map[string]agentspec.Agent
	parent           string
	parentNode       string
	owner            string
	pluginID         string
	installID        uint64
	prior            *sessionstore.Record
	existed          bool
	origin           launchgate.SandboxOrigin
	holder           string // temporary device lease holder until CommitRun transferLeases
	checked          launchgate.CheckedLaunch
	createdWorktree  *protocol.Worktree
	createdMade      gitops.MadeWorktree
	worktreeSource   string
	pendingSetup     *gitops.PendingSetup
	launchHasSecrets bool

	exitCleanups  []func() // run on failure/panic, OR transferred to live session exit cleanup
	abortCleanups []func() // run ONLY on failure/panic
	deferCleanups []func() // always run when runStartAttempt returns
}

func (st *startState) addExitCleanup(fn func()) {
	if fn != nil {
		st.exitCleanups = append(st.exitCleanups, fn)
	}
}

func (st *startState) addAbortCleanup(fn func()) {
	if fn != nil {
		st.abortCleanups = append(st.abortCleanups, fn)
	}
}

func (st *startState) addDeferCleanup(fn func()) {
	if fn != nil {
		st.deferCleanups = append(st.deferCleanups, fn)
	}
}

func (st *startState) runExitCleanups() {
	for i := len(st.exitCleanups) - 1; i >= 0; i-- {
		st.exitCleanups[i]()
	}
	st.exitCleanups = nil
}

func (st *startState) runAbortCleanups() {
	for i := len(st.abortCleanups) - 1; i >= 0; i-- {
		st.abortCleanups[i]()
	}
	st.abortCleanups = nil
}

func (st *startState) runDeferCleanups() {
	for i := len(st.deferCleanups) - 1; i >= 0; i-- {
		st.deferCleanups[i]()
	}
	st.deferCleanups = nil
}

func (st *startState) takeExitCleanupFunc() func() {
	fns := slices.Clone(st.exitCleanups)
	st.exitCleanups = nil
	return func() {
		for i := len(fns) - 1; i >= 0; i-- {
			fns[i]()
		}
	}
}

func (st *startState) rollbackWorktree() {
	if st.createdWorktree == nil {
		return
	}
	d := st.d
	wt := st.createdWorktree
	made := st.createdMade
	sourceProject := st.worktreeSource
	st.createdWorktree = nil

	rmCtx, rmCancel := context.WithTimeout(context.Background(), gitops.RemoveWorktreeTimeout)
	defer rmCancel()
	_ = d.worktreeHooks.cancelAndWait(rmCtx, wt.GetPath())
	_, rmErr := gitops.Retire(rmCtx, gitops.RetireTarget{
		Repo:           made.Repo,
		WorktreePath:   made.Path,
		Branch:         made.Branch,
		BaseOID:        made.BaseOID,
		Token:          made.Token,
		BootstrapFiles: made.BootstrapFiles,
	}, gitops.RetireAllow{})
	if rmErr != nil {
		d.log.Warn("retaining freshly created worktree as orphaned after session start error",
			"path", wt.GetPath(), "err", rmErr)
		tok := made.Token
		if tok == "" {
			tok, _ = gitops.NewPromotionToken()
		}
		if tok != "" && d.promotions != nil {
			_ = d.promotions.Put(PromotionEntry{
				Token:          tok,
				SessionID:      st.id,
				Repo:           made.Repo,
				SourceProject:  sourceProject,
				WorktreePath:   made.Path,
				DestProject:    wt.GetPath(),
				Branch:         made.Branch,
				BaseOID:        made.BaseOID,
				BootstrapFiles: made.BootstrapFiles,
				Phase:          PromoOrphaned,
				OrphanReason:   fmt.Sprintf("session start failed; worktree preserved (%v)", rmErr),
			})
		}
	} else {
		d.worktreeHooks.forgetStatus(wt.GetPath())
	}
}

// launcherPrepResult holds the durable Run inputs produced by Launcher.prepare
// before BeginRun commits PhaseStarting.
type launcherPrepResult struct {
	def            sessionstore.Definition
	place          sessionstore.Place
	initialExec    sessionstore.ExecState
	conversationID string
	transcriptPath string
	hooksAttached  bool
	resumeWorkDir  string
	appliedHint    *resume.Hint
}

// launcherSpawnResult holds the live session and final commit inputs produced
// by Launcher.spawn after BeginRun.
type launcherSpawnResult struct {
	session         *session.Session
	sessionPreAdded bool // true when launcher already called d.sessions.add(s) before CommitRun
	remoteSession   bool // true for direct-SSH PTY sessions
	conv            sessionstore.Conversation
	initialMeta     sessionstore.Meta
	provider        sessionstore.ProviderState
	finalExec       sessionstore.ExecState
	startedAt       *time.Time
	preserveTitles  bool // skip re-applying old Meta titles when bridge reported fresh ones
	postCommit      func(committedRec *sessionstore.Record)
	afterWire       func(committedRec *sessionstore.Record)
	afterPostWire   func(committedRec *sessionstore.Record)
}

// sessionLauncher encapsulates protocol-specific launch preparation and
// spawning behind the unified runStartAttempt pipeline.
type sessionLauncher interface {
	name() string
	needsHomeGate() bool
	resolveLaunch(ctx context.Context, st *startState) (launchgate.CheckedLaunch, error)
	prepareWorktree(ctx context.Context, st *startState) error
	prepare(ctx context.Context, st *startState) (*launcherPrepResult, error)
	spawn(ctx context.Context, st *startState, run *sessionstore.Run, prep *launcherPrepResult) (*launcherSpawnResult, error)
}

// runStartAttempt executes the single unified session startup pipeline:
//
//	AcquireLease -> resolve & launchgate.CheckedLaunch + device startHolder ->
//	homeGate.RLock -> MaterializeHome -> prepareWorktree -> prepare ->
//	BeginRun -> spawn(*Exec) -> CommitRun (PromoteScope(ScopeLive)) +
//	transferLeases -> wire live session / postCommit.
//
// On any error or panic before CommitRun succeeds, all temporary resources
// (spawned session, cleanups, temp device leases, newly created worktrees)
// are undone and AbortRun removes runs[id] without touching Record (I1, I9).
func (d *Daemon) runStartAttempt(ctx context.Context, attempt startAttempt) (_ *session.Session, err error) {
	lease := attempt.lease
	id := attempt.id
	if lease != nil {
		id = lease.SessionID()
	} else {
		if id == "" {
			id = newSessionID()
		}
		lease, err = d.storeSessions().AcquireLease(ctx, id, sessionstore.LeaseStart)
		if err != nil {
			return nil, err
		}
		defer lease.Release()
	}

	if s, werr := d.waitSessionCleanupByID(ctx, id); s != nil || werr != nil {
		return s, werr
	}

	if !attempt.remote {
		if rp, hasRun := d.storeSessions().RunPersist(id); hasRun {
			if live, ok := d.sessions.get(id); ok {
				return live, nil
			}
			if rp.Exec.RunID != "" || rp.Exec.CodexRunID != "" || rp.Exec.DialsEndpoint() {
				return nil, d.unresolvedIntentError(id, string(rp.Phase))
			}
			if cerr := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
				return tx.EndRun(id, nil, lease, sessionstore.EndRunOpts{})
			}); cerr != nil {
				return nil, cerr
			}
		}
	} else if live, ok := d.sessions.get(id); ok {
		return live, nil
	}

	releaseSlot, lerr := d.reserveSessionSlot(id)
	if lerr != nil {
		return nil, lerr
	}
	defer releaseSlot()

	reqEnv := maps.Clone(attempt.req.GetEnv())
	if len(reqEnv) == 0 {
		reqEnv = d.sessionRequestEnv(id)
	} else {
		d.setSessionRequestEnv(id, reqEnv)
	}
	st := &startState{
		d:          d,
		lease:      lease,
		id:         id,
		req:        proto.CloneOf(attempt.req),
		env:        reqEnv,
		configured: d.agents(),
		parent:     attempt.parent,
		parentNode: attempt.parentNode,
		owner:      attempt.owner,
	}

	var (
		committed       bool
		run             *sessionstore.Run
		spawnedSess     *session.Session
		sessionPreAdded bool
	)
	defer func() {
		recovered := recover()
		defer st.runDeferCleanups()
		if committed && recovered == nil {
			return
		}
		if spawnedSess != nil {
			if sessionPreAdded {
				d.sessions.remove(id)
			}
			_ = spawnedSess.Close()
		}
		st.runExitCleanups()
		st.runAbortCleanups()
		if run != nil {
			d.storeSessions().EndRunExec(run, sessionstore.ErrExecEnded)
			_ = d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
				return tx.AbortRun(lease, run)
			})
		}
		if st.holder != "" {
			d.releaseSession(st.holder)
			st.holder = ""
		}
		st.rollbackWorktree()
		if !committed && !st.existed {
			d.deleteSessionRequestEnv(id)
		}
		if recovered != nil {
			panic(recovered)
		}
	}()

	prior, existed := d.storeSessions().Get(id)
	st.prior = prior
	st.existed = existed
	if isAutoRestoring(ctx) && !existed {
		return nil, fmt.Errorf("session %q was removed before auto-restore", id)
	}

	// Build unified launchgate.SandboxOrigin from attempt, context, parent session, and prior Record.
	origin := launchgate.Merge(attempt.origin, launchgate.OriginOf(ctx))
	if ctxFloor := sandboxFloorOf(ctx); ctxFloor != "" {
		origin.ParentFloor = launchgate.JoinFloors(origin.ParentFloor, ctxFloor)
	}
	priorParentID, priorParentNodeID := "", ""
	if existed {
		priorParentID = prior.Def.ParentID
		priorParentNodeID = prior.Def.ParentNodeID
	}
	// The user put a joined one in its lead's team: the lead's sandbox is no
	// floor for it, as it is for one the lead starts.
	if parentID := cmp.Or(priorParentID, st.parent); parentID != "" && (!existed || !prior.Def.Joined) {
		pluginParent := (st.owner != "" || existed) && strings.HasPrefix(parentID, plugin.ParentOf(""))
		localParent := !pluginParent && st.parentNode == "" && (!existed || priorParentNodeID == "")
		if localParent {
			pmode, pknown := d.storeSessions().Sandbox(parentID)
			if !pknown {
				if attempt.remote {
					return nil, errSandboxRemote
				}
				if !existed {
					return nil, fmt.Errorf("unknown parent session %q: cannot determine sandbox", parentID)
				}
			} else {
				origin.ParentFloor = launchgate.JoinFloors(origin.ParentFloor, pmode)
			}
		}
	}
	if existed {
		origin.Prior = prior.Def.Sandbox
		if !attempt.remote {
			if isSwitching(ctx) {
				origin.PriorSwitch = true
			} else {
				origin.PriorPreserved = true
			}
		}
	}
	st.origin = origin

	if !attempt.remote {
		project, perr := normalizeLocalProjectPath(st.req.GetProject())
		if perr != nil {
			return nil, perr
		}
		st.req.Project = project

		// Borrow devices under temporary startHolder(id) BEFORE launch resolution
		// so device env vars expand into launch args/env and are cleanly returned
		// on any preflight refusal or failure without disturbing existing holds.
		if len(st.req.GetDevices()) > 0 {
			st.holder = startHolder(id)
			lent, derr := d.deviceEnvForHolder(ctx, id, st.holder, st.req.GetDevices())
			if derr != nil {
				return nil, derr
			}
			env := maps.Clone(st.env)
			if env == nil {
				env = map[string]string{}
			}
			maps.Copy(env, lent)
			st.env = env
		}
	}

	// Select launcher and run single launchgate.CheckedLaunch validation gate (I9).
	launcher := attempt.launcher
	switch {
	case launcher != nil:
		st.checked, err = launcher.resolveLaunch(ctx, st)
	case attempt.remote:
		launcher = &sshDirectLauncher{}
		st.checked, err = launcher.resolveLaunch(ctx, st)
	default:
		var raw agentspec.Launch
		raw, err = recordResolveLaunch(st.prior, st.req, st.env, st.configured)
		if err == nil {
			st.checked, err = d.checkLaunchAndSandbox(ctx, raw, checkLaunchOpts{
				RunID:     id,
				AgentName: st.req.GetAgent(),
				Profile:   st.req.GetProfile(),
				Dir:       st.req.GetProject(),
				ExtraDirs: d.sessionExtraDirs(st.req.GetProject(), st.prior),
				Origin:    st.origin,
			})
		}
		if err == nil {
			launcher = d.selectSessionLauncher(st.checked)
		}
	}
	if err != nil {
		return nil, err
	}
	if !st.checked.Valid() {
		return nil, errors.New("unchecked launch")
	}

	// Acquire per-agent homeGate.RLock from target resolution through start
	// completion (released before Lease.Release; closes #187-2 and #184-2).
	if launcher.needsHomeGate() {
		homeGate, herr := d.storeSessions().AcquireHomeRead(ctx, st.checked.Agent(), id)
		if herr != nil {
			return nil, herr
		}
		defer homeGate.Release()
	}

	if !attempt.remote {
		st.checked, err = st.checked.MaterializeHome(d)
		if err != nil {
			return nil, err
		}
	}

	if err = launcher.prepareWorktree(ctx, st); err != nil {
		return nil, err
	}

	prep, err := launcher.prepare(ctx, st)
	if err != nil {
		return nil, err
	}

	// Invariant I1: BeginRun publishes ONLY runs[id] (PhaseStarting) without
	// mutating Record. Reader.Sandbox(id) immediately sees prep.def.Sandbox.
	if err = d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		var berr error
		run, berr = tx.BeginRun(lease, prep.def, prep.place, prep.initialExec)
		return berr
	}); err != nil {
		return nil, fmt.Errorf("journal launch of session %q: %w", id, err)
	}

	spawnRes, err := launcher.spawn(ctx, st, run, prep)
	if err != nil {
		return nil, err
	}
	s := spawnRes.session
	spawnedSess = s
	sessionPreAdded = spawnRes.sessionPreAdded

	// Re-apply latest independent Meta (e.g. a concurrent rename during start).
	if latestRec, ok := d.storeSessions().Get(id); ok {
		if latestRec.Meta.Name != "" || latestRec.Meta.UserNamed || latestRec.Meta.Rev > 0 {
			s.SetNameRev(latestRec.Meta.Name, latestRec.Meta.Rev, latestRec.Meta.UserNamed)
		}
		if (!spawnRes.preserveTitles || s.AutoTitle() == "") && latestRec.Meta.AutoTitle != "" {
			s.SetAutoTitle(latestRec.Meta.AutoTitle)
		}
		if (!spawnRes.preserveTitles || s.Info().GetTitle() == "") && latestRec.Meta.Title != "" {
			s.SetTitle(latestRec.Meta.Title)
		}
	}

	liveInfo := s.Info()
	initialMeta := spawnRes.initialMeta
	if initialMeta.IsZero() && !spawnRes.remoteSession {
		initialMeta = sessionstore.Meta{
			Name:      liveInfo.GetName(),
			AutoTitle: liveInfo.GetAutoTitle(),
			Title:     liveInfo.GetTitle(),
		}
	}
	providerSnap := spawnRes.provider
	if providerSnap.Cols == 0 && providerSnap.Rows == 0 && providerSnap.Controls == nil && providerSnap.Goal == nil && !providerSnap.FastMode {
		providerSnap = sessionstore.ProviderState{
			Controls: proto.CloneOf(liveInfo.GetControls()),
			Goal:     proto.CloneOf(liveInfo.GetGoal()),
			FastMode: liveInfo.GetFastMode(),
			Cols:     liveInfo.GetCols(),
			Rows:     liveInfo.GetRows(),
		}
	}

	var committedRec *sessionstore.Record
	if err = d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		var cerr error
		committedRec, cerr = tx.CommitRun(lease, run, sessionstore.CommitRunOpts{
			Def:             prep.def,
			InitialMeta:     initialMeta,
			Place:           prep.place,
			Conv:            spawnRes.conv,
			Provider:        providerSnap,
			AppliedHint:     prep.appliedHint,
			Restored:        prep.appliedHint != nil,
			WorkDir:         prep.resumeWorkDir,
			Exec:            spawnRes.finalExec,
			StartedAt:       spawnRes.startedAt,
			Session:         s,
			ClearForceFresh: !spawnRes.remoteSession,
		})
		return cerr
	}); err != nil {
		return nil, err
	}
	committed = true

	// Transfer temporary startHolder device leases to the committed session ID.
	if st.holder != "" {
		d.transferLeases(st.holder, id)
		st.holder = ""
	}

	// Re-sync any concurrent rename that landed between liveInfo read and CommitRun.
	if committedRec != nil && (committedRec.Meta.Name != s.Info().GetName() || committedRec.Meta.UserNamed || committedRec.Meta.Rev > 0) {
		s.SetNameRev(committedRec.Meta.Name, committedRec.Meta.Rev, committedRec.Meta.UserNamed)
	}

	if spawnRes.postCommit != nil {
		spawnRes.postCommit(committedRec)
	}

	exitCleanup := st.takeExitCleanupFunc()
	if spawnRes.remoteSession {
		d.sessions.add(s)
		done := d.registerSessionCleanup(s)
		d.pluginSessionStarted(s)
		go func() {
			defer d.finishSessionCleanup(s, done)
			<-s.Done()
			// D3: Synchronously EndRun BEFORE plugin lifecycle listeners observe exit.
			if registered, _ := d.sessions.get(id); registered == s {
				now := time.Now().UTC()
				_ = d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
					return tx.EndRun(id, run, nil, sessionstore.EndRunOpts{
						ExitCode: s.Info().ExitCode,
						EndedAt:  &now,
					})
				})
			}
			if !s.Detached() && !s.TransportLost() {
				d.closeChildrenOnExit(s)
				d.pluginSessionExited(s)
			}
			exitCleanup()
		}()
		return s, nil
	}

	var cleanupDone chan struct{}
	if spawnRes.sessionPreAdded {
		cleanupDone = d.registerSessionCleanup(s)
		d.pluginSessionStarted(s)
		if spawnRes.afterWire != nil {
			spawnRes.afterWire(committedRec)
		}
	} else {
		cleanupDone = d.wireLiveSession(s, committedRec)
		d.pluginSessionStarted(s)
	}

	d.postWireLiveSession(s, committedRec, run, exitCleanup, cleanupDone)
	if spawnRes.afterPostWire != nil {
		spawnRes.afterPostWire(committedRec)
	}
	if st.pendingSetup != nil && st.checked.Sandbox() == "" {
		d.worktreeHooks.startSetup(d, *st.pendingSetup)
	}
	d.passAllowed() // what it asked for, and was allowed while it did not run
	if committedRec != nil && committedRec.Outbox.PendingHandoff != "" {
		if d.deliverSessionNotice(d.ctx, s, committedRec.Outbox.PendingHandoff) {
			d.log.Info("first prompt: given to the agent", "session", s.ID())
			d.storeSessions().RunAckHandoff(run, committedRec.Outbox.PendingHandoff)
		}
	}
	if startsSession(ctx, st.existed) && st.checked.Sandbox() == "" {
		d.sessionStartHooks(s)
	}
	return s, nil
}

func normalizeLocalProjectPath(raw string) (string, error) {
	project := strings.TrimSpace(raw)
	if project == "" {
		var err error
		project, err = os.UserHomeDir()
		if err != nil {
			return "", err
		}
	} else {
		project = fsutil.ExpandHome(project)
		if !filepath.IsAbs(project) {
			if home, herr := os.UserHomeDir(); herr == nil && home != "" {
				project = filepath.Join(home, project)
			}
		}
		var err error
		project, err = filepath.Abs(project)
		if err != nil {
			return "", err
		}
	}
	if real, err := filepath.EvalSymlinks(project); runtime.GOOS == "windows" && err == nil && strings.EqualFold(real, project) {
		project = real
	}
	return project, nil
}

// prepareLocalWorktree creates a new git worktree when requested, relocates
// launchgate.CheckedLaunch onto the new checkout, and persists sandbox taint before start.
func prepareLocalWorktree(ctx context.Context, st *startState) error {
	d := st.d
	req := st.req
	id := st.id
	project := req.GetProject()
	if w := req.GetWorktree(); w != nil && w.GetPath() == "" {
		wtCtx, cancel := context.WithTimeout(ctx, gitops.WorktreeTimeout)
		var trusted gitops.HookTrust
		if st.checked.Sandbox() == "" && d.repoTrust != nil {
			trusted = d.repoTrust.Trusted
		}
		made, err := gitops.AddWorktree(wtCtx, project, gitops.NewWorktree{
			Branch:     w.GetBranch(),
			Suggest:    w.GetSuggest(),
			Start:      cmp.Or(w.GetStart(), w.GetBase()),
			Base:       w.GetBase(),
			Trusted:    trusted,
			SetupAsync: w.SetupAsync,
		})
		cancel()
		if err != nil {
			var preserved *gitops.WorktreePreservedError
			if errors.As(err, &preserved) && preserved.Made.Path != "" && d.promotions != nil {
				tok := preserved.Made.Token
				if tok == "" {
					tok, _ = gitops.NewPromotionToken()
				}
				if tok != "" {
					_ = d.promotions.Put(PromotionEntry{
						Token:          tok,
						SessionID:      id,
						Repo:           preserved.Made.Repo,
						SourceProject:  project,
						WorktreePath:   preserved.Made.Path,
						DestProject:    preserved.Made.Path,
						Branch:         preserved.Made.Branch,
						BaseOID:        preserved.Made.BaseOID,
						BootstrapFiles: preserved.Made.BootstrapFiles,
						Phase:          PromoOrphaned,
						OrphanReason:   fmt.Sprintf("worktree bootstrap failed; preserved (%v)", err),
					})
				}
			}
			return err
		}
		w.Repo, w.Path, w.Branch, w.SkippedHooks = made.Repo, made.Path, made.Branch, made.SkippedHooks
		w.Base = made.Base
		if w.GetStart() == "" && made.Start != w.GetBase() {
			w.Start = made.Start
		}
		req.Project = w.GetPath()
		st.pendingSetup = made.PendingSetup
		st.createdWorktree = proto.CloneOf(w)
		st.createdMade = made
		st.worktreeSource = project

		relocated, err := st.checked.RelocateDir(d, id, req.GetProject(), d.projectDirs(req.GetProject()))
		if err != nil {
			return err
		}
		st.checked = relocated
	}

	if st.checked.Sandbox() != "" {
		if err := d.persistSandboxedCheckout(req.GetWorktree().GetPath(), req.GetProject()); err != nil {
			return err
		}
		if wtRoot := cmp.Or(req.GetWorktree().GetPath(), linkedWorktreeForPath(req.GetProject()).GetPath()); wtRoot != "" {
			if err := d.worktreeHooks.cancelAndWait(ctx, wtRoot); err != nil {
				return fmt.Errorf("waiting for worktree hooks before sandboxed launch: %w", err)
			}
		}
	}
	return nil
}

// prepareLocalLaunchCommon applies worktree flag cleanup, project dirs, pinned
// git lineage, secret resolution, session env, hook token, auto-restore filter,
// and builds the baseline Definition & Place for all local launchers.
func prepareLocalLaunchCommon(
	ctx context.Context,
	st *startState,
	overridePinnedRepo, overridePinnedRemote *string,
) (ctxOut context.Context, def sessionstore.Definition, place sessionstore.Place, claimed map[string]bool, err error) {
	d := st.d
	req := st.req
	id := st.id
	previous, existed := st.prior, st.existed
	extraDirs := st.checked.ExtraDirs()

	st.checked = st.checked.MutateLaunch(func(l *agentspec.Launch) {
		if req.GetWorktree().GetPath() != "" && len(l.Command) > 1 {
			l.Command = stripWorktreeLaunchFlags(req.GetAgent(), l.Command)
		}
		if !l.IsACP() {
			l.Command = withProjectDirs(req.GetAgent(), l.Command, extraDirs)
		}
	})

	pluginID, installID, _ := plugin.ParseParentInstall(st.owner)
	var pinnedRepo, pinnedRemote *string
	var parentProject string
	var parentPinnedRepo, parentPinnedRemote *string
	if existed {
		st.parent = previous.Def.ParentID
		st.parentNode = previous.Def.ParentNodeID
		pluginID, installID = previous.Def.PluginID, previous.Def.PluginInstallID
		pinnedRepo = cloneStringPtr(previous.Def.PinnedRepo)
		pinnedRemote = cloneStringPtr(previous.Def.PinnedRemote)
	} else {
		if overridePinnedRepo != nil {
			pinnedRepo = cloneStringPtr(overridePinnedRepo)
		}
		if overridePinnedRemote != nil {
			pinnedRemote = cloneStringPtr(overridePinnedRemote)
		}
		if st.parent != "" && st.parentNode == "" {
			if parentRec, ok := d.storeSessions().Get(st.parent); ok && parentRec.Def.PinnedRemote != nil {
				parentProject = parentRec.Place.Project
				parentPinnedRepo = cloneStringPtr(parentRec.Def.PinnedRepo)
				parentPinnedRemote = cloneStringPtr(parentRec.Def.PinnedRemote)
			}
		}
	}
	st.pluginID, st.installID = pluginID, installID
	if existed && previous.Conv.ConversationID == "" {
		claimed = d.storeSessions().ClaimedConversations(id)
	}

	if pinnedRemote == nil && parentPinnedRemote != nil && parentProject != "" && cleanPath(parentProject) == cleanPath(req.GetProject()) {
		pinnedRepo = parentPinnedRepo
		pinnedRemote = parentPinnedRemote
	}
	if pinnedRepo == nil || pinnedRemote == nil {
		_, repo, _, remote := gitops.Head(req.GetProject())
		if pinnedRepo == nil {
			pinnedRepo = &repo
		}
		if pinnedRemote == nil {
			pinnedRemote = &remote
		}
	}

	st.launchHasSecrets = hasConfiguredSecretRefs(req.GetAgent(), req.GetProfile(), st.env, st.configured)
	launch := st.checked.Launch()
	if err := d.resolveLaunchSecretsWith(ctx, req.GetAgent(), req.GetProfile(), st.env, st.configured, &launch); err != nil {
		return ctx, sessionstore.Definition{}, sessionstore.Place{}, nil, err
	}
	d.setSessionEnv(id, st.parent, st.parentNode, req, &launch)
	if st.checked.Sandbox() == "" && !isExternalRemoteCodexLaunch(st.checked) && len(launch.Command) > 0 && runtime.GOOS != "windows" {
		if origSock := d.resolveLaunchSSHAuthSock(launch.Env); origSock != "" {
			if proxySock, fallbackSock, stopProxy, perr := d.startSessionSSHAgentProxy(id, origSock, ""); perr == nil && proxySock != "" {
				st.addExitCleanup(stopProxy)
				launch.SetEnv("SSH_AUTH_SOCK", proxySock)
				launch.SSHAgentSock = proxySock
				launch.SSHAgentFallback = fallbackSock
			} else if perr != nil {
				d.log.Warn("session ssh-agent proxy: not listening", "id", id, "err", perr)
			}
		}
	}
	if d.hookCommand != "" {
		if err := d.giveHookToken(id); err != nil {
			if _, isPreTool := agentreg.As[agent.PreToolHooks](req.GetAgent()); isPreTool {
				if gateErr := d.checkPreToolGateFailure(req.GetAgent(), req.GetProject(), fmt.Sprintf("failed to write hook token (%v)", err)); gateErr != nil {
					return ctx, sessionstore.Definition{}, sessionstore.Place{}, nil, gateErr
				}
			}
			d.log.Warn("hooks: no token for the session", "id", id, "err", err)
		}
	}

	ctxOut = ctx
	if existed && previous.Outbox.ForceFresh {
		ctxOut = switching(ctxOut)
	}
	if err := d.filterAutoRestoreAgentLaunch(ctxOut, id, req, &launch, previous); err != nil {
		return ctxOut, sessionstore.Definition{}, sessionstore.Place{}, nil, err
	}
	st.checked = st.checked.MutateLaunch(func(dst *agentspec.Launch) {
		*dst = launch
	})

	isOMPRPC := st.checked.Protocol() == agentspec.ProtocolOMPRPC
	launchProto := st.checked.Protocol()
	if st.checked.IsACP() {
		launchProto = agentspec.ProtocolACP
	}
	externalRemote := isExternalRemoteCodexLaunch(st.checked)
	def = sessionstore.Definition{
		Request:         proto.CloneOf(req),
		NodeID:          d.config().NodeID,
		Agent:           req.GetAgent(),
		Profile:         req.GetProfile(),
		Protocol:        launchProto,
		Headless:        st.checked.IsACP() || isOMPRPC,
		Sandbox:         st.checked.Sandbox(),
		ParentID:        st.parent,
		ParentNodeID:    st.parentNode,
		PluginID:        pluginID,
		PluginInstallID: installID,
		PinnedRepo:      pinnedRepo,
		PinnedRemote:    pinnedRemote,
		ExternalRemote:  externalRemote,
	}
	place = sessionstore.Place{
		Project:  req.GetProject(),
		Worktree: proto.CloneOf(req.GetWorktree()),
	}
	if existed && len(previous.Place.ExtraDirs) > 0 &&
		(previous.Place.Project == "" || filepath.Clean(previous.Place.Project) == filepath.Clean(place.Project)) {
		place.ExtraDirs = slices.Clone(previous.Place.ExtraDirs)
	}
	if existed && previous.Place.PromotionToken != "" &&
		previous.Place.Worktree.GetPath() != "" &&
		previous.Place.Worktree.GetPath() == place.Worktree.GetPath() {
		place.PromotionToken = previous.Place.PromotionToken
	}
	return ctxOut, def, place, claimed, nil
}

// sessionExtraDirs combines subproject directories discovered under dir with
// any per-session additional workspace directories persisted on rec.Place
// (such as multi-root directories imported from an external ACP session).
func (d *Daemon) sessionExtraDirs(dir string, rec *sessionstore.Record) []string {
	base := d.projectDirs(dir)
	if rec == nil || len(rec.Place.ExtraDirs) == 0 {
		return base
	}
	cleanDir := ""
	if dir != "" {
		cleanDir = filepath.Clean(dir)
	}
	if rec.Place.Project != "" && cleanDir != "" && filepath.Clean(rec.Place.Project) != cleanDir {
		return base
	}
	out := slices.Clone(base)
	for _, extra := range rec.Place.ExtraDirs {
		clean := filepath.Clean(strings.TrimSpace(extra))
		if clean == "" || clean == "." || (cleanDir != "" && clean == cleanDir) || slices.Contains(out, clean) {
			continue
		}
		out = append(out, clean)
	}
	return out
}

// -----------------------------------------------------------------------------
// 1. ptyLauncher — standard interactive PTY sessions
// -----------------------------------------------------------------------------

type ptyLauncher struct {
	managedCodex bool
}

func (l *ptyLauncher) name() string        { return "pty" }
func (l *ptyLauncher) needsHomeGate() bool { return true }

func (l *ptyLauncher) resolveLaunch(ctx context.Context, st *startState) (launchgate.CheckedLaunch, error) {
	raw, err := recordResolveLaunch(st.prior, st.req, st.env, st.configured)
	if err != nil {
		return launchgate.CheckedLaunch{}, err
	}
	return st.d.checkLaunchAndSandbox(ctx, raw, checkLaunchOpts{
		RunID:     st.id,
		AgentName: st.req.GetAgent(),
		Profile:   st.req.GetProfile(),
		Dir:       st.req.GetProject(),
		ExtraDirs: st.d.sessionExtraDirs(st.req.GetProject(), st.prior),
		Origin:    st.origin,
	})
}

func (l *ptyLauncher) prepareWorktree(ctx context.Context, st *startState) error {
	return prepareLocalWorktree(ctx, st)
}

func (l *ptyLauncher) prepare(ctx context.Context, st *startState) (*launcherPrepResult, error) {
	d := st.d
	req := st.req
	ctx, def, place, claimed, err := prepareLocalLaunchCommon(ctx, st, nil, nil)
	if err != nil {
		return nil, err
	}
	launch := st.checked.Launch()
	conversationID, transcriptPath, hooksAttached, err := d.conversationFor(ctx, req, &launch, st.prior, st.existed, claimed)
	if err != nil {
		return nil, err
	}
	if launch.Shown == nil {
		launch.Shown = slices.Clone(launch.Command)
	}
	st.checked = st.checked.MutateLaunch(func(dst *agentspec.Launch) { *dst = launch })

	var initialExec sessionstore.ExecState
	if st.checked.Sandbox() != "" {
		initialExec.ExemptADBPorts = normalizeExemptADBPorts(d.sessionBorrowedADBPorts(st.id))
	}
	if d.coreBinary != "" {
		initialExec.RunID = newSessionID()
		if l.managedCodex {
			initialExec.CodexRunID = newSessionID()
		}
	}
	return &launcherPrepResult{
		def:            def,
		place:          place,
		initialExec:    initialExec,
		conversationID: conversationID,
		transcriptPath: transcriptPath,
		hooksAttached:  hooksAttached,
	}, nil
}

func (l *ptyLauncher) spawn(ctx context.Context, st *startState, run *sessionstore.Run, prep *launcherPrepResult) (*launcherSpawnResult, error) {
	d := st.d
	id := st.id
	req := st.req
	extraDirs := st.checked.ExtraDirs()

	launch := st.checked.Launch()
	cleanup, err := d.withContextServers(ctx, &launch, id, st.parent)
	if err != nil {
		return nil, err
	}
	st.addExitCleanup(cleanup)
	if err := checkPlanned(ctx, req.GetProject()); err != nil {
		return nil, err
	}
	if st.parentNode != "" {
		d.projectAgents.setParentNode(id, st.parentNode)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.withLive(ctx, &launch.Launch, req.GetAgent(), id)
	d.withFollowUpKeys(&launch.Launch, req.GetAgent())
	if err := skills.EnsureAgentSkills(req.GetAgent(), launch.Env); err != nil {
		d.log.Warn("failed to sync mako built-in skills", "agent", req.GetAgent(), "err", err)
	}
	d.trustLaunchDirs(req.GetAgent(), req.GetProject(), extraDirs, &launch.Launch)
	st.addExitCleanup(d.attachSessionInstructions(ctx, id, req, &launch, st.parent, st.parentNode, st.checked.Sandbox() != "", prep.hooksAttached))
	st.checked = st.checked.MutateLaunch(func(dst *agentspec.Launch) { *dst = launch })

	if st.checked.Sandbox() != "" {
		boxed, removeTemp, err := st.checked.MaterializeSandbox(d, id)
		if err != nil {
			return nil, err
		}
		st.addExitCleanup(removeTemp)
		st.checked = boxed

		if l.managedCodex && isNative(req.GetAgent(), firstCommandArg(st.checked.Command())) {
			st.checked = st.checked.MutateLaunch(func(dst *agentspec.Launch) {
				dst.Command = appserver.WithoutOwnSandboxTopLevel(dst.Command)
			})
			boxCopy := st.checked.Box()
			removeCodexSock, err := d.withCodexSocket(boxCopy)
			if err != nil {
				return nil, err
			}
			st.addExitCleanup(removeCodexSock)
			st.checked = st.checked.WithSandboxSpec(boxCopy)
		}
	}

	spec := session.Spec{
		ID: id, NodeID: d.config().NodeID, Agent: req.GetAgent(), Profile: req.GetProfile(),
		Project: req.GetProject(), Cols: uint16(req.GetCols()), Rows: uint16(req.GetRows()),
		Worktree: req.GetWorktree(), OnChange: d.pokeStatus,
	}
	var opts codexbridge.CoreOptions
	if prep.initialExec.RunID != "" {
		spec.RunID = prep.initialExec.RunID
		if prep.initialExec.CodexRunID != "" {
			opts = codexbridge.CoreOptions{
				CoreBinary:          d.coreBinary,
				BuildHash:           d.coreBuildHash,
				CodexRunID:          prep.initialExec.CodexRunID,
				MaxDetachedLogBytes: d.maxDetachedLogBytes(),
				WriteAheadRunID:     d.codexWriteAhead(run),
			}
		}
		runDir, err := d.runDir()
		if err != nil {
			return nil, err
		}
		spec.Spawner = d.sessionSpawner(run, runDir)
	}
	if d.program != nil {
		spec.Spawner = d.program
	}

	// Capture pre-rewrite resolved command BEFORE prepareCodexAppServerWithCore
	// rewrites st.checked.Command to `codex --remote`.
	origCmd := slices.Clone(st.checked.Command())
	conversationID, transcriptPath := prep.conversationID, prep.transcriptPath
	var codexBridge *codexbridge.Bridge
	if l.managedCodex {
		var stopCodex func()
		st.checked, codexBridge, stopCodex = d.prepareCodexAppServerWithCore(ctx, id, st.checked, run, &conversationID, &transcriptPath, opts)
		st.addExitCleanup(stopCodex)
		if spec.RunID != "" && codexBridge == nil {
			if _, err = d.storeSessions().RunSetExec(run, func(ex *sessionstore.ExecState) {
				ex.CodexRunID = ""
			}); err != nil {
				return nil, err
			}
		}
		if conversationID != "" || transcriptPath != "" {
			_, _ = d.storeSessions().RunBindConversation(run, sessionstore.ConversationUpdate{
				ConversationID: &conversationID,
				TranscriptPath: &transcriptPath,
			})
		}
	}

	launchForHint := st.checked.Launch()
	resumeWorkDir, appliedHint := d.applyResumeHint(ctx, id, req, &launchForHint, st.prior, st.existed, st.launchHasSecrets, st.checked.Box(), st.checked.Roots())
	st.checked = st.checked.MutateLaunch(func(dst *agentspec.Launch) { *dst = launchForHint })
	prep.resumeWorkDir = resumeWorkDir
	prep.appliedHint = appliedHint

	argv, err := st.checked.CommandArgv()
	if err != nil {
		return nil, err
	}
	spec.Command, spec.Shown, spec.Env = argv, st.checked.Shown(), st.checked.Env()
	spec.SSHAgentSock = st.checked.Launch().SSHAgentSock
	spec.SSHAgentFallback = st.checked.Launch().SSHAgentFallback
	spec.WorkDir = resumeWorkDir
	spec.OnResumeHint = func(h *resume.Hint) { d.persistResumeHint(run, h) }
	spec.LifecycleEventWanted, spec.OnLifecycleEvent = d.pluginLifecycleWanted, d.pluginLifecycleEvent
	spec.OnWork = func(ev session.WorkEvent) { d.agentWorkOn(id, ev) }
	var bindUsage func(*session.Session)
	var teardownUsage func()
	spec.UsageAccount, spec.OnUsageReport, bindUsage, teardownUsage = d.sessionUsageForLaunch(req.GetAgent(), spec.Env, st.checked.Sandbox(), origCmd, codexBridge)
	st.addExitCleanup(teardownUsage)
	spec.InitialResumeHint = appliedHint.Clone()
	spec.Restored = appliedHint != nil
	d.bindProcessHooks(&spec, run)

	s, err := session.Start(spec)
	if err != nil {
		return nil, err
	}
	if bindUsage != nil {
		bindUsage(s)
	}
	s.SetConversation(conversationID, transcriptPath)

	if codexBridge == nil {
		var initUsage protocol.Usage
		if dsr, ok := agentreg.As[agent.DefaultSettingsReader](req.GetAgent()); ok {
			m, e := dsr.DefaultModelEffort(st.checked.Launch().Launch)
			initUsage.Model = cmp.Or(m, strings.TrimSpace(req.GetModel()))
			initUsage.Effort = cmp.Or(e, strings.TrimSpace(req.GetEffort()))
		} else {
			initUsage.Model = strings.TrimSpace(req.GetModel())
			initUsage.Effort = strings.TrimSpace(req.GetEffort())
		}
		if osr, ok := agentreg.As[agent.Orchestrator](req.GetAgent()); ok {
			p, e := osr.DefaultOrchestrator(st.checked.Launch().Launch)
			initUsage.OrchestratorPlanner = cmp.Or(p, strings.TrimSpace(req.GetOrchestratorPlanner()))
			initUsage.OrchestratorExecutor = cmp.Or(e, strings.TrimSpace(req.GetOrchestratorExecutor()))
		} else {
			initUsage.OrchestratorPlanner = strings.TrimSpace(req.GetOrchestratorPlanner())
			initUsage.OrchestratorExecutor = strings.TrimSpace(req.GetOrchestratorExecutor())
		}
		if fmr, ok := agentreg.As[agent.FastMode](req.GetAgent()); ok {
			if fast, ok := fmr.InitialFastMode(st.checked.Launch().Launch); ok {
				s.ReportFastMode(fast)
				initUsage.FastMode = new(fast)
			}
		}
		if !initUsage.IsZero() {
			s.Report(&initUsage)
		}
	}

	finalExec := run.Exec()
	if spec.RunID != "" {
		finalExec.AgentPID = s.PID()
	}

	return &launcherSpawnResult{
		session: s,
		conv: sessionstore.Conversation{
			ConversationID: conversationID,
			TranscriptPath: transcriptPath,
		},
		finalExec: finalExec,
		postCommit: func(_ *sessionstore.Record) {
			if codexBridge != nil {
				d.attachCodexBridge(s, codexBridge)
			}
			d.log.Info("session started", "id", id, "agent", req.GetAgent(), "project", req.GetProject())
		},
	}, nil
}

// -----------------------------------------------------------------------------
// 2. codexLauncher — managed Codex app-server + --remote PTY sessions
// -----------------------------------------------------------------------------

type codexLauncher struct {
	ptyLauncher
}

func newCodexLauncher() *codexLauncher {
	return &codexLauncher{ptyLauncher: ptyLauncher{managedCodex: true}}
}

func (l *codexLauncher) name() string { return "codex" }

// -----------------------------------------------------------------------------
// 3. acpLauncher — headless ACP sessions (stdio / exec / remote endpoint)
// -----------------------------------------------------------------------------

type acpLauncher struct {
	conversationID   string
	transcriptPath   string
	resumeACPID      string
	requireResume    bool
	importedExternal bool
	externalHydrated bool
	hydrateExternal  bool
	mcpServers       []agent.Server
	bridge           *acpbridge.Bridge
	startupModel     string
	peer             *agentPeer
}

func (l *acpLauncher) name() string        { return "acp" }
func (l *acpLauncher) needsHomeGate() bool { return true }

func (l *acpLauncher) resolveLaunch(ctx context.Context, st *startState) (launchgate.CheckedLaunch, error) {
	raw, err := recordResolveLaunch(st.prior, st.req, st.env, st.configured)
	if err != nil {
		return launchgate.CheckedLaunch{}, err
	}
	return st.d.checkLaunchAndSandbox(ctx, raw, checkLaunchOpts{
		RunID:     st.id,
		AgentName: st.req.GetAgent(),
		Profile:   st.req.GetProfile(),
		Dir:       st.req.GetProject(),
		ExtraDirs: st.d.sessionExtraDirs(st.req.GetProject(), st.prior),
		Origin:    st.origin,
	})
}

func (l *acpLauncher) prepareWorktree(ctx context.Context, st *startState) error {
	return prepareLocalWorktree(ctx, st)
}

func (l *acpLauncher) prepare(ctx context.Context, st *startState) (*launcherPrepResult, error) {
	d := st.d
	req := st.req
	id := st.id
	ctx, def, place, _, err := prepareLocalLaunchCommon(ctx, st, nil, nil)
	if err != nil {
		return nil, err
	}

	launch := st.checked.Launch()
	if launch.Shown == nil {
		launch.Shown = slices.Clone(launch.Command)
	}
	mcpServers, cleanup := d.resolveACPMCPServers(ctx, &launch, id, st.parent)
	st.addExitCleanup(cleanup)
	if err := checkPlanned(ctx, req.GetProject()); err != nil {
		return nil, err
	}
	if st.parentNode != "" {
		d.projectAgents.setParentNode(id, st.parentNode)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	st.checked = st.checked.MutateLaunch(func(dst *agentspec.Launch) { *dst = launch })
	l.mcpServers = mcpServers

	if st.checked.Sandbox() != "" {
		boxed, removeTemp, err := st.checked.MaterializeSandbox(d, id)
		if err != nil {
			return nil, err
		}
		st.addExitCleanup(removeTemp)
		st.checked = boxed
	}

	makoDir, err := d.configDir()
	if err != nil {
		return nil, err
	}
	conversationID := ""
	prevTranscript := ""
	prevACPID := ""
	prevForceFresh := false
	prevImportedExternal := false
	prevExternalHydrated := false
	if st.existed && st.prior != nil {
		conversationID = st.prior.Conv.ConversationID
		prevTranscript = st.prior.Conv.TranscriptPath
		prevACPID = st.prior.Conv.ACPSessionID
		prevForceFresh = st.prior.Outbox.ForceFresh
		if !prevForceFresh {
			prevImportedExternal = st.prior.Conv.ImportedExternal
			prevExternalHydrated = st.prior.Conv.ExternalHydrated
		}
	}
	if conversationID == "" {
		conversationID = conversationUUID()
	}
	transcriptPath := ""
	if acp.IsLogPath(prevTranscript) {
		transcriptPath = prevTranscript
	} else {
		transcriptPath = acp.LogPath(makoDir, conversationID)
	}
	resumeACPID := ""
	if st.existed && !prevForceFresh {
		resumeACPID = prevACPID
	}
	hydrateExternal := resumeACPID != "" && prevImportedExternal && !prevExternalHydrated
	rewound, _ := ctx.Value(rewindStart{}).(bool)
	requireResume, err := validateACPLaunchResume(req.GetAgent(), st.existed, prevForceFresh, resumeACPID, rewound, prevImportedExternal)
	if err != nil {
		return nil, err
	}

	l.conversationID = conversationID
	l.transcriptPath = transcriptPath
	l.resumeACPID = resumeACPID
	l.requireResume = requireResume
	l.importedExternal = prevImportedExternal
	l.externalHydrated = prevExternalHydrated
	l.hydrateExternal = hydrateExternal

	var initialExec sessionstore.ExecState
	if st.checked.Sandbox() != "" {
		initialExec.ExemptADBPorts = normalizeExemptADBPorts(d.sessionBorrowedADBPorts(id))
	}
	if d.coreBinary != "" && len(st.checked.Command()) > 0 {
		initialExec.RunID = newSessionID()
	}

	return &launcherPrepResult{
		def:            def,
		place:          place,
		initialExec:    initialExec,
		conversationID: conversationID,
		transcriptPath: transcriptPath,
	}, nil
}

func (l *acpLauncher) spawn(ctx context.Context, st *startState, run *sessionstore.Run, prep *launcherPrepResult) (*launcherSpawnResult, error) {
	d := st.d
	id := st.id
	req := st.req

	var bridgeRef atomic.Pointer[acpbridge.Bridge]
	s, err := session.StartHeadless(session.Spec{
		ID:                   id,
		NodeID:               d.config().NodeID,
		Agent:                req.GetAgent(),
		Profile:              req.GetProfile(),
		Project:              req.GetProject(),
		Command:              st.checked.Command(),
		Shown:                st.checked.Shown(),
		Env:                  st.checked.Env(),
		Cols:                 uint16(req.GetCols()),
		Rows:                 uint16(req.GetRows()),
		Worktree:             req.GetWorktree(),
		MaxDetachedLogBytes:  d.maxDetachedLogBytes(),
		OnChange:             d.pokeStatus,
		OnReportedChanged:    func(controlsChanged bool) { d.onSessionReportedChanged(id, controlsChanged) },
		LifecycleEventWanted: d.pluginLifecycleWanted,
		OnWork:               func(ev session.WorkEvent) { d.agentWorkOn(id, ev) },
		OnLifecycleEvent:     d.pluginLifecycleEvent,
		Caps:                 acp.Caps,
		OnProcessDown: func() {
			d.storeSessions().EndRunExec(run, sessionstore.ErrExecEnded)
		},
		OnDetach: func() error {
			if b := bridgeRef.Load(); b != nil {
				return b.Detach()
			}
			return nil
		},
		OnClose: func() error {
			if b := bridgeRef.Load(); b != nil {
				return b.Close()
			}
			return nil
		},
	})
	if err != nil {
		return nil, err
	}
	s.SetConversation(l.conversationID, l.transcriptPath)
	if st.existed && st.prior != nil {
		s.SetNameRev(st.prior.Meta.Name, st.prior.Meta.Rev, st.prior.Meta.UserNamed)
		s.SetAutoTitle(st.prior.Meta.AutoTitle)
		s.SetTitle(st.prior.Meta.Title)
	}

	// Register headless session and activate MCP peer BEFORE startACPBridge so
	// ACP agents that connect to Mako's built-in MCP during session/new do not
	// deadlock on peer.ready.
	d.sessions.add(s)
	d.showLinkAsks(s)
	peer := d.projectAgents.activate(s)
	l.peer = peer

	bridge, err := d.startACPBridge(
		ctx, s, run, id, st.checked,
		l.mcpServers, l.conversationID, l.transcriptPath, l.resumeACPID, l.requireResume, l.hydrateExternal,
	)
	if err != nil {
		d.sessions.remove(id)
		_ = s.Close()
		return nil, err
	}
	bridgeRef.Store(bridge)
	l.bridge = bridge
	st.addExitCleanup(func() {
		_ = bridge.Close()
		d.removeACPBridge(id, bridge)
	})

	startupModel, err := validateACPStartupModel(ctx, req, st.checked.Launch().Model, st.existed, l.resumeACPID, bridge)
	if err != nil {
		bridge.DeleteEphemeralSession()
		d.sessions.remove(id)
		_ = s.Close()
		return nil, err
	}
	l.startupModel = startupModel

	finalExec := run.Exec()
	if d.coreBinary != "" {
		cm := bridge.CoreMeta()
		finalExec.RunID = bridge.RunID()
		finalExec.AgentPID = bridge.AgentPID()
		finalExec.ACP = &cm
		if cm.ConnectionID != "" {
			finalExec.ACPInit, _ = bridge.CheckpointInitRaw()
		}
	}

	return &launcherSpawnResult{
		session:         s,
		sessionPreAdded: true,
		preserveTitles:  true,
		conv: sessionstore.Conversation{
			ConversationID:   bridge.ConversationID(),
			TranscriptPath:   bridge.TranscriptPath(),
			ACPSessionID:     bridge.ACPSessionID(),
			ImportedExternal: l.importedExternal && !bridge.ResumedFallback(),
			ExternalHydrated: (l.externalHydrated || bridge.ExternalHydrated()) && !bridge.ResumedFallback(),
		},
		finalExec: finalExec,
		postCommit: func(_ *sessionstore.Record) {
			d.setACPBridge(id, bridge)
		},
		afterWire: func(_ *sessionstore.Record) {
			bridge.Attach(s)
			// Apply startup model/effort/mode RPCs strictly outside store locks.
			bridge.ApplyStartupConfig(ctx, startupModel)
			if peer != nil {
				go d.deliverAgentMessages(peer)
			}
			d.trackConversation(s)
			d.leads.follow(d, s)
			d.log.Info("acp session started", "id", id, "agent", req.GetAgent(), "protocol", bridge.ProtoVersion(), "project", req.GetProject())
		},
	}, nil
}

// -----------------------------------------------------------------------------
// 4. ompRPCLauncher — native OMP RPC sessions and #184-2 OMP tree forks
// -----------------------------------------------------------------------------

type ompTreeForkPlan struct {
	bridge     *ompRPCBridge
	source     *sessionstore.Record
	entryID    string
	treeLeaf   string
	stamp      os.FileInfo
	sourceFile string
}

type ompRPCLauncher struct {
	fork      *ompTreeForkPlan
	rpcTarget ompRPCResumeTarget
	rpcBridge *ompRPCBridge
	rpcPeer   *agentPeer
}

func (l *ompRPCLauncher) name() string        { return "omp-rpc" }
func (l *ompRPCLauncher) needsHomeGate() bool { return true }

func (l *ompRPCLauncher) resolveLaunch(ctx context.Context, st *startState) (launchgate.CheckedLaunch, error) {
	refRec := st.prior
	if l.fork != nil && l.fork.source != nil {
		refRec = l.fork.source
	}
	raw, err := recordResolveLaunch(refRec, st.req, st.env, st.configured)
	if err != nil {
		return launchgate.CheckedLaunch{}, err
	}
	if l.fork != nil {
		if len(raw.Command) == 0 || !isNative(st.req.GetAgent(), raw.Command[0]) {
			return launchgate.CheckedLaunch{}, errors.New("OMP tree branching requires a native omp command")
		}
	}
	dir := st.req.GetProject()
	if l.fork != nil && l.fork.source != nil && l.fork.source.Restore.WorkDir != "" {
		dir = l.fork.source.Restore.WorkDir
	}
	return st.d.checkLaunchAndSandbox(ctx, raw, checkLaunchOpts{
		RunID:     st.id,
		AgentName: st.req.GetAgent(),
		Profile:   st.req.GetProfile(),
		Dir:       dir,
		ExtraDirs: st.d.sessionExtraDirs(dir, refRec),
		Origin:    st.origin,
	})
}

func (l *ompRPCLauncher) prepareWorktree(ctx context.Context, st *startState) error {
	return prepareLocalWorktree(ctx, st)
}

func (l *ompRPCLauncher) prepare(ctx context.Context, st *startState) (*launcherPrepResult, error) {
	d := st.d
	var overridePinnedRepo, overridePinnedRemote *string
	if l.fork != nil && l.fork.source != nil {
		overridePinnedRepo = l.fork.source.Def.PinnedRepo
		overridePinnedRemote = l.fork.source.Def.PinnedRemote
	}

	ctx, def, place, _, err := prepareLocalLaunchCommon(ctx, st, overridePinnedRepo, overridePinnedRemote)
	if err != nil {
		return nil, err
	}

	resumeSource := st.prior
	resumeSaved := st.existed && !isSwitching(ctx)
	forceFresh := isSwitching(ctx)

	// #184-2: Execute the OMP tree fork sidecar strictly inside ompRPCLauncher.prepare,
	// AFTER target newID's Lease, launchgate.CheckedLaunch validation, homeGate.RLock, and
	// MaterializeHome have all succeeded.
	if l.fork != nil {
		fp := l.fork
		stage, serr := os.MkdirTemp(filepath.Dir(fp.sourceFile), "mako-tree-")
		if serr != nil {
			return nil, serr
		}
		st.addAbortCleanup(func() {
			_ = os.RemoveAll(stage)
		})

		forked, cloneFile, ferr := d.ompTreeForkSidecar(ctx, st.checked, fp.source, stage, fp.entryID)
		if ferr != nil {
			return nil, ferr
		}
		after, afterStamp, aerr := fp.bridge.ompTreeForkSource(ctx)
		if aerr != nil {
			return nil, aerr
		}
		if fp.treeLeaf != after.Leaf || !os.SameFile(fp.stamp, afterStamp) || fp.stamp.Size() != afterStamp.Size() || !fp.stamp.ModTime().Equal(afterStamp.ModTime()) {
			return nil, errors.New("OMP source changed while branching; refresh the tree and try again")
		}
		forkFile := ompRPCValue(forked.SessionFile)
		if err := ompTreeVerifyArtifacts(ctx, fp.sourceFile, forkFile); err != nil {
			return nil, fmt.Errorf("verify forked OMP artifacts: %w", err)
		}
		if err := os.Remove(cloneFile); err != nil {
			return nil, err
		}
		if err := os.RemoveAll(strings.TrimSuffix(cloneFile, ".jsonl")); err != nil {
			return nil, err
		}
		verifyRec := sessionstore.Record{
			ID:    st.id,
			Def:   def.Clone(),
			Place: place.Clone(),
			Conv: sessionstore.Conversation{
				ConversationID:        forked.SessionID,
				TranscriptPath:        forkFile,
				OMPTranscriptExpected: true,
			},
		}
		verifyInfo := sessionstore.SynthesizeStoppedInfo(&verifyRec, d.config().NodeID)
		if err := transcript.Verify(verifyInfo, forkFile); err != nil {
			return nil, fmt.Errorf("verify forked OMP conversation: %w", err)
		}
		resumeSource = &verifyRec
		resumeSaved = true
		forceFresh = false
	}

	launch := st.checked.Launch()
	rpcTarget, err := prepareOMPRPCLaunch(&launch, resumeSource, resumeSaved, forceFresh)
	if err != nil {
		return nil, err
	}
	if launch.Shown == nil {
		launch.Shown = slices.Clone(launch.Command)
	}
	st.checked = st.checked.MutateLaunch(func(dst *agentspec.Launch) { *dst = launch })
	l.rpcTarget = rpcTarget

	var initialExec sessionstore.ExecState
	if st.checked.Sandbox() != "" {
		initialExec.ExemptADBPorts = normalizeExemptADBPorts(d.sessionBorrowedADBPorts(st.id))
	}
	return &launcherPrepResult{
		def:         def,
		place:       place,
		initialExec: initialExec,
	}, nil
}

func (l *ompRPCLauncher) spawn(ctx context.Context, st *startState, run *sessionstore.Run, prep *launcherPrepResult) (*launcherSpawnResult, error) {
	d := st.d
	id := st.id
	req := st.req
	extraDirs := st.checked.ExtraDirs()

	launch := st.checked.Launch()
	rpcMCPDir, cleanup, err := d.withOMPRPCMCP(ctx, &launch, id, st.parent)
	if err != nil {
		return nil, fmt.Errorf("prepare OMP RPC MCP: %w", err)
	}
	st.addExitCleanup(cleanup)
	if err := checkPlanned(ctx, req.GetProject()); err != nil {
		return nil, err
	}
	if st.parentNode != "" {
		d.projectAgents.setParentNode(id, st.parentNode)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.withLive(ctx, &launch.Launch, req.GetAgent(), id)
	d.withFollowUpKeys(&launch.Launch, req.GetAgent())
	if err := skills.EnsureAgentSkills(req.GetAgent(), launch.Env); err != nil {
		d.log.Warn("failed to sync mako built-in skills", "agent", req.GetAgent(), "err", err)
	}
	d.trustLaunchDirs(req.GetAgent(), req.GetProject(), extraDirs, &launch.Launch)
	st.addExitCleanup(d.attachSessionInstructions(ctx, id, req, &launch, st.parent, st.parentNode, st.checked.Sandbox() != "", false))
	st.checked = st.checked.MutateLaunch(func(dst *agentspec.Launch) { *dst = launch })

	if st.checked.Sandbox() != "" {
		boxed, removeTemp, err := st.checked.MaterializeSandbox(d, id)
		if err != nil {
			return nil, err
		}
		st.addExitCleanup(removeTemp)
		if rpcMCPDir != "" {
			boxed = boxed.WithBoxMutated(func(b *sandbox.Spec) {
				b.Readable = append(b.Readable, rpcMCPDir)
			})
		}
		st.checked = boxed
	}

	launchForHint := st.checked.Launch()
	resumeWorkDir, appliedHint := d.applyResumeHint(ctx, id, req, &launchForHint, st.prior, st.existed, st.launchHasSecrets, st.checked.Box(), st.checked.Roots())
	st.checked = st.checked.MutateLaunch(func(dst *agentspec.Launch) { *dst = launchForHint })
	prep.resumeWorkDir = resumeWorkDir
	prep.appliedHint = appliedHint

	argv, err := st.checked.CommandArgv()
	if err != nil {
		return nil, err
	}

	spec := session.Spec{
		ID: id, NodeID: d.config().NodeID, Agent: req.GetAgent(), Profile: req.GetProfile(),
		Project: req.GetProject(), Cols: uint16(req.GetCols()), Rows: uint16(req.GetRows()),
		Worktree: req.GetWorktree(), OnChange: d.pokeStatus,
		AgentProtocol:        agentspec.ProtocolOMPRPC,
		Caps:                 ompRPCCaps,
		Command:              argv,
		Shown:                st.checked.Shown(),
		Env:                  st.checked.Env(),
		WorkDir:              resumeWorkDir,
		OnResumeHint:         func(h *resume.Hint) { d.persistResumeHint(run, h) },
		LifecycleEventWanted: d.pluginLifecycleWanted,
		OnWork:               func(ev session.WorkEvent) { d.agentWorkOn(id, ev) },
		OnLifecycleEvent:     d.pluginLifecycleEvent,
		InitialResumeHint:    appliedHint.Clone(),
		Restored:             appliedHint != nil,
	}
	spec.UsageAccount, spec.OnUsageReport = d.sessionUsage(req.GetAgent(), spec.Env, st.checked.Sandbox())
	d.bindProcessHooks(&spec, run)

	if exec, berr := d.storeSessions().BeginExec(run, sessionstore.ScopeBootstrap, "", d.execOriginForRun(run)); berr == nil {
		d.bindSessionTokensToExec(id, exec.Ref())
	}
	s, rpcBridge, rpcPeer, err := d.startOMPRPCSession(ctx, spec, l.rpcTarget)
	if err != nil {
		return nil, err
	}
	rpcBridge.run = run
	l.rpcBridge = rpcBridge
	l.rpcPeer = rpcPeer
	st.addExitCleanup(func() {
		d.removeOMPRPCBridge(id, rpcBridge)
		_ = rpcBridge.Close()
	})

	conversationID, transcriptPath := rpcBridge.sessionID, rpcBridge.sessionFile
	ompTranscriptExpected := l.rpcTarget.file != ""
	if stat, err := os.Stat(transcriptPath); err == nil && stat.Mode().IsRegular() && stat.Size() > 0 {
		ompTranscriptExpected = true
	}
	s.SetConversation(conversationID, transcriptPath)

	return &launcherSpawnResult{
		session:        s,
		preserveTitles: true,
		conv: sessionstore.Conversation{
			ConversationID:        conversationID,
			TranscriptPath:        transcriptPath,
			OMPTranscriptExpected: ompTranscriptExpected,
		},
		finalExec: run.Exec(),
		postCommit: func(_ *sessionstore.Record) {
			d.auxMu.Lock()
			if d.ompRPCBridges == nil {
				d.ompRPCBridges = make(map[string]*ompRPCBridge)
			}
			d.ompRPCBridges[id] = rpcBridge
			d.auxMu.Unlock()
			d.log.Info("session started", "id", id, "agent", req.GetAgent(), "project", req.GetProject())
		},
		afterPostWire: func(_ *sessionstore.Record) {
			if rpcPeer != nil {
				go d.deliverAgentMessages(rpcPeer)
			}
		},
	}, nil
}

// -----------------------------------------------------------------------------
// 5. sshDirectLauncher — #184-1 direct-SSH PTY sessions
// -----------------------------------------------------------------------------

type sshDirectLauncher struct {
	nodeID      string
	localAgents map[string]agentspec.Agent
	host        config.SSHHost
	ctrl        string
	remoteHome  string
	remoteShell string
}

func (l *sshDirectLauncher) name() string        { return "ssh-direct" }
func (l *sshDirectLauncher) needsHomeGate() bool { return false }

func (l *sshDirectLauncher) resolveLaunch(ctx context.Context, st *startState) (launchgate.CheckedLaunch, error) {
	d := st.d
	req := st.req
	if req.GetOmpAcp() {
		return launchgate.CheckedLaunch{}, &protocol.CodedError{
			Code:    protocol.CodeUnsupported,
			Message: "OMP ACP requires a remote makod daemon and cannot run over direct SSH",
		}
	}

	localAgents := d.directSSHLocalAgents(st.prior, req, st.configured)
	l.localAgents = localAgents

	// Resolve local sandbox configuration (even for unknown/custom remote-only
	// agent names) so checkLaunchAndSandbox enforces both launchgate.SandboxOrigin floors
	// (including parent sandbox across direct/daemon transitions) and local
	// configured sandbox BEFORE beginDirectSession / EnsureWorktree.
	mode, merr := d.configuredSandbox(req.GetAgent(), req.GetProfile())
	if merr != nil {
		return launchgate.CheckedLaunch{}, merr
	}
	raw := agentspec.Launch{Sandbox: mode}
	cl, err := d.checkLaunchAndSandbox(ctx, raw, checkLaunchOpts{
		RunID:     st.id,
		AgentName: req.GetAgent(),
		Profile:   req.GetProfile(),
		Dir:       req.GetProject(),
		Origin:    st.origin,
		Remote:    true,
	})
	if err != nil {
		return launchgate.CheckedLaunch{}, err
	}

	// Refuse secret references BEFORE creating a remote git worktree.
	if err := sshdirect.RefuseSecretRefs(sshdirect.SessionLaunch{
		Agent:       req.GetAgent(),
		Profile:     req.GetProfile(),
		Env:         st.env,
		LocalAgents: localAgents,
	}); err != nil {
		return launchgate.CheckedLaunch{}, err
	}

	nodeID := req.GetNodeId()
	l.nodeID = nodeID
	if d.ssh == nil {
		return launchgate.CheckedLaunch{}, errors.New("SSH hosts are not active")
	}
	host, ctrl, remoteHome, remoteShell, releaseDirect, err := d.ssh.beginDirectSession(ctx, nodeID)
	if err != nil {
		return launchgate.CheckedLaunch{}, err
	}
	st.addDeferCleanup(releaseDirect)
	l.host = host
	l.ctrl = ctrl
	l.remoteHome = remoteHome
	l.remoteShell = remoteShell

	project := strings.TrimSpace(req.GetProject())
	if project == "" {
		project = strings.TrimSpace(host.DefaultDir)
	}
	project = sshremote.ExpandRemotePath(project, remoteHome)
	if project == "" {
		project = remoteHome
	}
	req.Project = project

	return cl, nil
}

func (l *sshDirectLauncher) prepareWorktree(ctx context.Context, st *startState) error {
	req := st.req
	if req.GetWorktree() != nil && req.GetWorktree().GetPath() == "" {
		wtCtx, cancel := context.WithTimeout(ctx, time.Minute)
		err := sshdirect.EnsureWorktree(wtCtx, l.host, l.ctrl, req)
		cancel()
		if err != nil {
			return err
		}
	}
	return nil
}

func (l *sshDirectLauncher) prepare(_ context.Context, st *startState) (*launcherPrepResult, error) {
	req := st.req
	argv, shown, err := sshdirect.BuildSessionCommand(sshdirect.SessionLaunch{
		Host:        l.host,
		ControlPath: l.ctrl,
		RemoteHome:  l.remoteHome,
		RemoteShell: l.remoteShell,
		Agent:       req.GetAgent(),
		Profile:     req.GetProfile(),
		Project:     req.GetProject(),
		Args:        req.GetArgs(),
		Env:         st.env,
		Model:       req.GetModel(),
		Effort:      req.GetEffort(),
		Yolo:        req.Yolo,
		LocalAgents: l.localAgents,
	})
	if err != nil {
		return nil, err
	}
	st.checked = st.checked.MutateLaunch(func(dst *agentspec.Launch) {
		dst.Command = argv
		dst.Shown = shown
		dst.Dir = req.GetProject()
	})
	def := sessionstore.Definition{
		NodeID:   l.nodeID,
		Agent:    req.GetAgent(),
		Profile:  req.GetProfile(),
		Request:  proto.CloneOf(req),
		ParentID: st.parent,
	}
	place := sessionstore.Place{
		Project:  req.GetProject(),
		Worktree: proto.CloneOf(req.GetWorktree()),
	}
	return &launcherPrepResult{
		def:   def,
		place: place,
	}, nil
}

func (l *sshDirectLauncher) spawn(_ context.Context, st *startState, run *sessionstore.Run, _ *launcherPrepResult) (*launcherSpawnResult, error) {
	d := st.d
	req := st.req
	argv, err := st.checked.CommandArgv()
	if err != nil {
		return nil, err
	}
	spec := session.Spec{
		ID:                   st.id,
		NodeID:               l.nodeID,
		Agent:                req.GetAgent(),
		Profile:              req.GetProfile(),
		Project:              req.GetProject(),
		Command:              argv,
		Shown:                st.checked.Shown(),
		Cols:                 uint16(req.GetCols()),
		Rows:                 uint16(req.GetRows()),
		Worktree:             req.GetWorktree(),
		Remote:               true,
		OnChange:             d.pokeStatus,
		LifecycleEventWanted: d.pluginLifecycleWanted,
		OnWork:               func(ev session.WorkEvent) { d.agentWorkOn(st.id, ev) },
		OnLifecycleEvent:     d.pluginLifecycleEvent,
	}
	d.bindProcessHooks(&spec, run)
	s, err := session.Start(spec)
	if err != nil {
		return nil, err
	}
	info := s.Info()
	now := time.Now().UTC()
	return &launcherSpawnResult{
		session:       s,
		remoteSession: true,
		provider: sessionstore.ProviderState{
			Cols: info.GetCols(),
			Rows: info.GetRows(),
		},
		finalExec: run.Exec(),
		startedAt: &now,
	}, nil
}

func firstCommandArg(cmd []string) string {
	if len(cmd) == 0 {
		return ""
	}
	return cmd[0]
}
