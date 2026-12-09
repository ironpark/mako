package daemon

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/metaprompt"
	"github.com/ironpark/mako/internal/agent/metaprompt/migrate"
	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/sys/repotrust"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
	"github.com/ironpark/mako/pkg/fsutil"
)

const (
	maxMetaPromptBytes = repotrust.MaxSize // 256 KiB
	projectMetaPrompts = ".mako/meta-prompts"
)

var (
	errMetaPromptPeer      = errors.New("meta prompt operations are only allowed from local clients or mutually trusted peers")
	errMetaPromptDirectSSH = errors.New("direct SSH hosts do not run a Mako daemon for meta prompts")
)

type untrustedMetaPromptError struct {
	file *protocol.TrustedFile
}

func (e *untrustedMetaPromptError) Error() string {
	if e == nil || e.file == nil {
		return "project meta prompt requires repository trust before running"
	}
	return fmt.Sprintf("project meta prompt %s requires repository trust before running", e.file.GetPath())
}

func untrustedForError(err error) *protocol.TrustedFile {
	if ue, ok := errors.AsType[*untrustedMetaPromptError](err); ok {
		return ue.file
	}
	return nil
}

func (d *Daemon) peerAllowed(ctx context.Context, fromPeer bool) bool {
	if !fromPeer {
		return true
	}
	return d.isMutuallyTrustedPeer(ctx)
}

func (d *Daemon) metaPromptsDir() string {
	if dir := d.syncDir(); dir != "" {
		return filepath.Join(dir, "meta-prompts")
	}
	dir, _ := config.MetaPromptsDir()
	return dir
}

func (d *Daemon) templatesLegacyDir() string {
	if dir := d.syncDir(); dir != "" {
		return filepath.Join(dir, "templates")
	}
	dir, _ := config.TemplatesLegacyDir()
	return dir
}

func (d *Daemon) pluginsDirForMigrate() string {
	if d.pluginsDir != "" {
		return d.pluginsDir
	}
	if dir := d.syncDir(); dir != "" {
		return filepath.Join(dir, "plugins")
	}
	if dir, err := config.Dir(); err == nil && dir != "" {
		return filepath.Join(dir, "plugins")
	}
	return ""
}

// ensureMetaPromptsMigrated runs deterministic v1 template migration at most
// once per target meta-prompts directory. Safe to call concurrently and from
// tests that construct a Daemon without calling Run.
func (d *Daemon) ensureMetaPromptsMigrated() {
	d.metaMigrateMu.Lock()
	targetDir := d.metaPromptsDir()
	if targetDir == "" || d.metaMigratedDir == targetDir {
		d.metaMigrateMu.Unlock()
		return
	}
	legacyDir := d.templatesLegacyDir()
	pluginsDir := d.pluginsDirForMigrate()
	rep, err := migrate.MigrateUserDir(legacyDir, targetDir, pluginsDir, migrate.Options{
		Validate: metaprompt.Validate,
	})
	if err != nil {
		d.log.Warn("meta prompts auto-migration failed", "err", err)
		d.metaMigrateMu.Unlock()
		return
	}
	d.metaMigratedDir = targetDir
	migrated := false
	for _, it := range rep.Items {
		if it.Status == migrate.StatusMigrated {
			migrated = true
			break
		}
	}
	d.metaMigrateMu.Unlock()

	if migrated && d.syncsAgents() {
		d.captureLocalAgentConfig()
	}
}

func (d *Daemon) resolveMetaPromptProjectDir(projectDir, sessionID string, builtins map[string]string) string {
	if p := strings.TrimSpace(projectDir); p != "" {
		return p
	}
	if sid := strings.TrimSpace(sessionID); sid != "" {
		if d.sessions != nil {
			if s, ok := d.sessions.get(sid); ok {
				if p := strings.TrimSpace(s.Info().GetProject()); p != "" {
					return p
				}
			}
		}
		if saved, ok := d.savedSession(sid); ok && saved.Info != nil {
			if p := strings.TrimSpace(saved.Info.GetProject()); p != "" {
				return p
			}
		}
	}
	if builtins != nil {
		if p := strings.TrimSpace(builtins["project"]); p != "" {
			if fi, err := os.Stat(p); err == nil && fi.IsDir() {
				return p
			}
		}
	}
	return ""
}

func canonicalPath(p string) string {
	if p == "" {
		return ""
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(real)
	}
	// Resolve symlinks on the deepest existing ancestor so non-existent leaf
	// directories (e.g. ~/.mako/meta-prompts before first write) still
	// canonicalize identically across symlinked parents such as /var -> /private/var.
	cur := filepath.Clean(abs)
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(abs)
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if real, err := filepath.EvalSymlinks(cur); err == nil {
			slices.Reverse(tail)
			parts := append([]string{real}, tail...)
			return filepath.Clean(filepath.Join(parts...))
		}
	}
}

func sameMetaPromptPath(a, b string) bool {
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// aliasesUserMetaPromptsDir reports whether <worktreeRoot>/.mako/meta-prompts
// points to the same directory as the daemon's user meta-prompts directory
// (for example when $HOME is a Git repo or MAKO_HOME points inside .mako).
func (d *Daemon) aliasesUserMetaPromptsDir(worktreeRoot string) bool {
	userDir := d.metaPromptsDir()
	if userDir == "" || worktreeRoot == "" {
		return false
	}
	projDir := filepath.Join(worktreeRoot, filepath.FromSlash(projectMetaPrompts))
	if sameMetaPromptPath(canonicalPath(projDir), canonicalPath(userDir)) {
		return true
	}
	if fi1, err1 := os.Stat(projDir); err1 == nil {
		if fi2, err2 := os.Stat(userDir); err2 == nil && os.SameFile(fi1, fi2) {
			return true
		}
	}
	return false
}

// resolveMetaPromptRepoRoot maps a project directory to the canonical active
// Git work tree root where <root>/.mako/meta-prompts lives. Non-Git folders
// and work trees whose .mako/meta-prompts aliases the user meta-prompts
// directory return "" so the project tier is skipped.
func (d *Daemon) resolveMetaPromptRepoRoot(projectDir string) (string, error) {
	p := strings.TrimSpace(projectDir)
	if p == "" {
		return "", nil
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	evalDir, err := filepath.EvalSymlinks(abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	fi, err := os.Stat(evalDir)
	if err != nil || !fi.IsDir() {
		return "", nil
	}
	top, _ := gitops.WorkTree(evalDir)
	if top == "" {
		return "", nil
	}
	real, err := filepath.EvalSymlinks(top)
	if err != nil {
		return "", err
	}
	if d.aliasesUserMetaPromptsDir(real) {
		return "", nil
	}
	return real, nil
}

func (d *Daemon) resolveMetaPromptRepoRootStrict(projectDir string) (string, error) {
	p := strings.TrimSpace(projectDir)
	if p == "" {
		return "", errors.New("project_dir is required for project scope")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	evalDir, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	fi, err := os.Stat(evalDir)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("project_dir %q is not a directory", p)
	}
	top, _ := gitops.WorkTree(evalDir)
	if top == "" {
		return "", errors.New("project meta prompts require a git repository")
	}
	real, err := filepath.EvalSymlinks(top)
	if err != nil {
		return "", err
	}
	if d.aliasesUserMetaPromptsDir(real) {
		return "", errors.New("project meta prompts directory aliases the user meta prompts directory; use user scope instead")
	}
	return real, nil
}

type resolvedMetaPrompt struct {
	name     string
	mp       *metaprompt.MetaPrompt
	scope    metaprompt.Scope
	raw      []byte
	path     string
	repoRoot string
	relPath  string
	sha256   string
	parseErr error
}

func projectMetaRelPath(name string) string {
	return projectMetaPrompts + "/" + name + ".md"
}

func readProjectMetaPrompt(repoRoot, name string) (*resolvedMetaPrompt, error) {
	relPath := projectMetaRelPath(name)
	raw, err := repotrust.Read(repoRoot, relPath)
	if err != nil {
		return nil, err
	}
	realRoot, canonRel, err := repotrust.Key(repoRoot, relPath)
	if err != nil {
		return nil, err
	}
	mp, parseErr := metaprompt.Parse(name, raw)
	if mp != nil {
		mp.Scope = metaprompt.ScopeProject
		mp.Path = filepath.Join(realRoot, filepath.FromSlash(canonRel))
	}
	return &resolvedMetaPrompt{
		name:     name,
		mp:       mp,
		scope:    metaprompt.ScopeProject,
		raw:      raw,
		path:     filepath.Join(realRoot, filepath.FromSlash(canonRel)),
		repoRoot: realRoot,
		relPath:  canonRel,
		sha256:   repotrust.Hash(raw),
		parseErr: parseErr,
	}, nil
}

func readBoundedRegularFile(path string, maxBytes int64) ([]byte, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", filepath.Base(path))
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", filepath.Base(path), maxBytes)
	}
	return data, nil
}

func (d *Daemon) readUserMetaPrompt(name string) (*resolvedMetaPrompt, error) {
	dir := d.metaPromptsDir()
	if dir == "" {
		return nil, fs.ErrNotExist
	}
	full := filepath.Join(dir, name+".md")
	raw, err := readBoundedRegularFile(full, maxMetaPromptBytes)
	if err != nil {
		return nil, err
	}
	mp, parseErr := metaprompt.Parse(name, raw)
	if mp != nil {
		mp.Scope = metaprompt.ScopeUser
		mp.Path = full
	}
	return &resolvedMetaPrompt{
		name:     name,
		mp:       mp,
		scope:    metaprompt.ScopeUser,
		raw:      raw,
		path:     full,
		sha256:   repotrust.Hash(raw),
		parseErr: parseErr,
	}, nil
}

func readBuiltinMetaPrompt(name string) (*resolvedMetaPrompt, bool) {
	b := metaprompt.BuiltinMetaPrompt(name)
	if b == nil {
		return nil, false
	}
	raw := metaprompt.BuiltinSource(name)
	return &resolvedMetaPrompt{
		name:   b.Name,
		mp:     b,
		scope:  metaprompt.ScopeBuiltin,
		raw:    raw,
		sha256: repotrust.Hash(raw),
	}, true
}

// resolveMetaPrompt resolves name in priority order project > user > builtin.
// Project files are read ONCE via repotrust.Read and parsed from those exact bytes.
func (d *Daemon) resolveMetaPrompt(repoRoot, name string) (*resolvedMetaPrompt, error) {
	if !metaprompt.ValidName(name) {
		return nil, fmt.Errorf("invalid meta prompt name %q", name)
	}
	if repoRoot != "" {
		res, err := readProjectMetaPrompt(repoRoot, name)
		if err == nil {
			if res.parseErr != nil {
				return nil, fmt.Errorf("project meta prompt %q: %w", name, res.parseErr)
			}
			return res, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("project meta prompt %q: %w", name, err)
		}
	}
	res, err := d.readUserMetaPrompt(name)
	if err == nil {
		if res.parseErr != nil {
			return nil, fmt.Errorf("user meta prompt %q: %w", name, res.parseErr)
		}
		return res, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("user meta prompt %q: %w", name, err)
	}
	if b, ok := readBuiltinMetaPrompt(name); ok {
		return b, nil
	}
	return nil, fmt.Errorf("meta prompt %q not found", name)
}

// checkProjectTrust verifies TOCTOU-free repotrust for a project-scoped meta
// prompt. Returns nil when execution is permitted, or an untrusted TrustedFile
// payload when execution must be blocked.
func (d *Daemon) checkProjectTrust(r *resolvedMetaPrompt) *protocol.TrustedFile {
	if r == nil || r.scope != metaprompt.ScopeProject {
		return nil
	}
	if r.mp != nil && !r.mp.NeedsTrust() {
		return nil
	}
	if d.repoTrust != nil && d.repoTrust.Trusted(r.repoRoot, r.relPath, r.raw) {
		return nil
	}
	return &protocol.TrustedFile{
		Root:    r.repoRoot,
		Path:    r.relPath,
		Sha256:  r.sha256,
		Trusted: false,
		Content: bytes.Clone(r.raw),
	}
}

func (d *Daemon) metaPromptInfoProto(r *resolvedMetaPrompt, includeContent bool) *protocol.MetaPromptInfo {
	info := &protocol.MetaPromptInfo{
		Name:             r.name,
		Scope:            string(r.scope),
		Path:             r.path,
		Sha256:           r.sha256,
		RepoRoot:         r.repoRoot,
		RelPath:          r.relPath,
		OverridesBuiltin: r.scope != metaprompt.ScopeBuiltin && metaprompt.BuiltinMetaPrompt(r.name) != nil,
	}
	if includeContent && len(r.raw) > 0 {
		info.Content = bytes.Clone(r.raw)
	}
	if r.parseErr != nil {
		info.ParseError = r.parseErr.Error()
		if r.scope == metaprompt.ScopeProject {
			info.NeedsTrust = true
			info.Trusted = false
		}
		// Best-effort front matter metadata if parse failed in body/JS.
		if meta, err := metaprompt.ParseMetadata(r.name, r.raw); err == nil {
			populateMetaPromptInfoFields(info, meta)
		}
		return info
	}
	if r.mp != nil {
		populateMetaPromptInfoFields(info, r.mp)
		if r.scope == metaprompt.ScopeProject {
			info.NeedsTrust = r.mp.NeedsTrust()
			if info.NeedsTrust {
				info.Trusted = d.repoTrust != nil && d.repoTrust.Trusted(r.repoRoot, r.relPath, r.raw)
			} else {
				info.Trusted = true
			}
		} else {
			info.Trusted = true
		}
	}
	return info
}

func populateMetaPromptInfoFields(info *protocol.MetaPromptInfo, mp *metaprompt.MetaPrompt) {
	info.Description = mp.Description
	info.Agents = slices.Clone(mp.Agents)
	info.Tags = slices.Clone(mp.Tags)
	info.Mode = string(mp.Mode)
	if info.Mode == "" {
		info.Mode = string(metaprompt.ModePrompt)
	}
	if len(mp.Args) > 0 {
		info.Args = make([]*protocol.MetaPromptArg, len(mp.Args))
		for i, a := range mp.Args {
			arg := &protocol.MetaPromptArg{
				Name:        a.Name,
				Type:        string(a.Type),
				Description: a.Description,
				Required:    a.Required,
				Options:     slices.Clone(a.Options),
				Rest:        a.Rest,
			}
			if a.Default != nil {
				v := *a.Default
				arg.DefaultValue = &v
			}
			info.Args[i] = arg
		}
	}
}

func migrationItemsProto(items []migrate.Item) []*protocol.MigrationItemInfo {
	if len(items) == 0 {
		return nil
	}
	out := make([]*protocol.MigrationItemInfo, len(items))
	for i, it := range items {
		out[i] = &protocol.MigrationItemInfo{
			Kind:        string(it.Kind),
			Name:        it.Name,
			Path:        it.Path,
			Status:      string(it.Status),
			Original:    it.Original,
			Diagnostics: slices.Clone(it.Diagnostics),
		}
	}
	return out
}

func (d *Daemon) scanProjectMetaPrompts(repoRoot string) []*resolvedMetaPrompt {
	if repoRoot == "" {
		return nil
	}
	rootFS, err := os.OpenRoot(repoRoot)
	if err != nil {
		return nil
	}
	defer rootFS.Close()

	dirFile, err := rootFS.Open(filepath.FromSlash(projectMetaPrompts))
	if err != nil {
		return nil
	}
	entries, err := dirFile.ReadDir(-1)
	_ = dirFile.Close()
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		fname := e.Name()
		if e.IsDir() || !strings.HasSuffix(fname, ".md") {
			continue
		}
		name := strings.TrimSuffix(fname, ".md")
		if !metaprompt.ValidName(name) {
			continue
		}
		names = append(names, name)
	}
	slices.Sort(names)

	var out []*resolvedMetaPrompt
	for _, name := range names {
		res, err := readProjectMetaPrompt(repoRoot, name)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			realRoot, canonRel, _ := repotrust.Key(repoRoot, projectMetaRelPath(name))
			out = append(out, &resolvedMetaPrompt{
				name:     name,
				scope:    metaprompt.ScopeProject,
				repoRoot: realRoot,
				relPath:  canonRel,
				path:     filepath.Join(realRoot, filepath.FromSlash(canonRel)),
				parseErr: err,
			})
			continue
		}
		out = append(out, res)
	}
	return out
}

func (d *Daemon) scanUserMetaPrompts() []*resolvedMetaPrompt {
	dir := d.metaPromptsDir()
	if dir == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		fname := e.Name()
		if e.IsDir() || !strings.HasSuffix(fname, ".md") {
			continue
		}
		name := strings.TrimSuffix(fname, ".md")
		if !metaprompt.ValidName(name) {
			continue
		}
		names = append(names, name)
	}
	slices.Sort(names)

	var out []*resolvedMetaPrompt
	for _, name := range names {
		res, err := d.readUserMetaPrompt(name)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			out = append(out, &resolvedMetaPrompt{
				name:     name,
				scope:    metaprompt.ScopeUser,
				path:     filepath.Join(dir, name+".md"),
				parseErr: err,
			})
			continue
		}
		out = append(out, res)
	}
	return out
}

func scopePriority(s string) int {
	switch s {
	case string(metaprompt.ScopeProject):
		return 0
	case string(metaprompt.ScopeUser):
		return 1
	default:
		return 2
	}
}

func (d *Daemon) listMetaPromptsLocal(req *protocol.ListMetaPrompts) (*protocol.MetaPrompts, error) {
	d.ensureMetaPromptsMigrated()

	projectDir := d.resolveMetaPromptProjectDir(req.GetProjectDir(), req.GetSessionId(), nil)
	repoRoot, _ := d.resolveMetaPromptRepoRoot(projectDir)

	projList := d.scanProjectMetaPrompts(repoRoot)
	userList := d.scanUserMetaPrompts()
	builtinMPs := metaprompt.BuiltinMetaPrompts()
	builtinList := make([]*resolvedMetaPrompt, 0, len(builtinMPs))
	for _, b := range builtinMPs {
		raw := metaprompt.BuiltinSource(b.Name)
		builtinList = append(builtinList, &resolvedMetaPrompt{
			name:   b.Name,
			mp:     b,
			scope:  metaprompt.ScopeBuiltin,
			raw:    raw,
			sha256: repotrust.Hash(raw),
		})
	}

	winners := map[string]string{}
	var items []*protocol.MetaPromptInfo
	includeContent := req.GetIncludeContent()
	includeShadowed := req.GetIncludeShadowed()

	addTier := func(list []*resolvedMetaPrompt) {
		for _, r := range list {
			info := d.metaPromptInfoProto(r, includeContent)
			if winner, taken := winners[r.name]; taken {
				if !includeShadowed {
					continue
				}
				info.ShadowedBy = winner
			} else {
				winners[r.name] = string(r.scope)
			}
			items = append(items, info)
		}
	}
	addTier(projList)
	addTier(userList)
	addTier(builtinList)

	slices.SortFunc(items, func(a, b *protocol.MetaPromptInfo) int {
		return cmp.Or(
			strings.Compare(a.GetName(), b.GetName()),
			cmp.Compare(scopePriority(a.GetScope()), scopePriority(b.GetScope())),
		)
	})

	reply := &protocol.MetaPrompts{Items: items}
	if req.GetIncludeMigration() {
		rep, err := migrate.MigrateUserDir(d.templatesLegacyDir(), d.metaPromptsDir(), d.pluginsDirForMigrate(), migrate.Options{
			DryRun:   true,
			Validate: metaprompt.Validate,
		})
		if err != nil {
			return nil, err
		}
		reply.MigrationItems = migrationItemsProto(rep.Items)
	}
	return reply, nil
}

type validatedMetaPromptWrite struct {
	name     string
	scope    string
	mp       *metaprompt.MetaPrompt
	res      *resolvedMetaPrompt
	userDir  string
	realRoot string
	canonRel string
}

// validateMetaPromptWrite performs full name, size, scope, parse, target-root,
// symlink-confinement, and replace validation shared by both RPC SaveMetaPrompt
// and MCP save_meta_prompt. It never modifies files on disk.
func (d *Daemon) validateMetaPromptWrite(scope, projectDir, rawName string, content []byte, replace, checkOnly bool) (*validatedMetaPromptWrite, error) {
	name := strings.TrimSpace(rawName)
	if !metaprompt.ValidName(name) {
		return nil, fmt.Errorf("the name %q is not valid for a meta prompt: must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$", rawName)
	}
	if len(content) > maxMetaPromptBytes {
		return nil, fmt.Errorf("the meta prompt is %d bytes; maximum allowed is %d bytes", len(content), maxMetaPromptBytes)
	}
	scope = strings.TrimSpace(scope)
	if scope == "" {
		scope = string(metaprompt.ScopeUser)
	}
	if scope != string(metaprompt.ScopeUser) && scope != string(metaprompt.ScopeProject) {
		return nil, fmt.Errorf("unsupported scope %q (want %q or %q)", scope, metaprompt.ScopeUser, metaprompt.ScopeProject)
	}
	mp, err := metaprompt.Parse(name, content)
	if err != nil {
		return nil, fmt.Errorf("the meta prompt does not read: %w", err)
	}

	res := &resolvedMetaPrompt{
		name:   name,
		mp:     mp,
		scope:  metaprompt.Scope(scope),
		raw:    content,
		sha256: repotrust.Hash(content),
	}

	if checkOnly {
		if scope == string(metaprompt.ScopeProject) && strings.TrimSpace(projectDir) != "" {
			if repoRoot, rerr := d.resolveMetaPromptRepoRoot(projectDir); rerr == nil && repoRoot != "" {
				if realRoot, canonRel, kerr := repotrust.Key(repoRoot, projectMetaRelPath(name)); kerr == nil {
					res.repoRoot = realRoot
					res.relPath = canonRel
					res.path = filepath.Join(realRoot, filepath.FromSlash(canonRel))
				}
			}
		}
		return &validatedMetaPromptWrite{name: name, scope: scope, mp: mp, res: res}, nil
	}

	d.ensureMetaPromptsMigrated()

	switch scope {
	case string(metaprompt.ScopeUser):
		dir := d.metaPromptsDir()
		if dir == "" {
			return nil, errors.New("no meta-prompts directory configured")
		}
		if !replace {
			if _, err := os.Lstat(filepath.Join(dir, name+".md")); err == nil {
				return nil, fmt.Errorf("//%s already exists in user scope; choose another name, or set replace to overwrite it", name)
			} else if !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
			if metaprompt.BuiltinMetaPrompt(name) != nil {
				return nil, fmt.Errorf("//%s is a built-in meta prompt; choose another name, or set replace to override it", name)
			}
		}
		return &validatedMetaPromptWrite{
			name:    name,
			scope:   scope,
			mp:      mp,
			res:     res,
			userDir: dir,
		}, nil

	case string(metaprompt.ScopeProject):
		repoRoot, err := d.resolveMetaPromptRepoRootStrict(projectDir)
		if err != nil {
			return nil, err
		}
		realRoot, canonRel, err := repotrust.Key(repoRoot, projectMetaRelPath(name))
		if err != nil {
			return nil, err
		}
		rootFS, err := os.OpenRoot(realRoot)
		if err != nil {
			return nil, err
		}
		defer rootFS.Close()

		if err := checkConfinedDirIfExists(rootFS, ".mako"); err != nil {
			return nil, err
		}
		if err := checkConfinedDirIfExists(rootFS, filepath.FromSlash(projectMetaPrompts)); err != nil {
			return nil, err
		}
		targetRel := filepath.FromSlash(canonRel)
		if fi, err := rootFS.Lstat(targetRel); err == nil {
			if fi.Mode()&os.ModeSymlink != 0 {
				return nil, fmt.Errorf("refusing to overwrite symlink at %s", canonRel)
			}
			if !replace {
				return nil, fmt.Errorf("//%s already exists in project scope; choose another name, or set replace to overwrite it", name)
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if !replace && metaprompt.BuiltinMetaPrompt(name) != nil {
			return nil, fmt.Errorf("//%s is a built-in meta prompt; choose another name, or set replace to override it", name)
		}
		return &validatedMetaPromptWrite{
			name:     name,
			scope:    scope,
			mp:       mp,
			res:      res,
			realRoot: realRoot,
			canonRel: canonRel,
		}, nil
	}
	return nil, fmt.Errorf("unsupported scope %q (want %q or %q)", scope, metaprompt.ScopeUser, metaprompt.ScopeProject)
}

// writeMetaPromptFile validates and atomically writes a meta prompt to user or
// project scope. When checkOnly is true, no disk writes or side effects occur.
func (d *Daemon) writeMetaPromptFile(scope, projectDir, name string, content []byte, replace, checkOnly bool) (*protocol.MetaPromptInfo, error) {
	v, err := d.validateMetaPromptWrite(scope, projectDir, name, content, replace, checkOnly)
	if err != nil {
		return nil, err
	}
	if checkOnly {
		return d.metaPromptInfoProto(v.res, false), nil
	}

	switch v.scope {
	case string(metaprompt.ScopeUser):
		dst := filepath.Join(v.userDir, v.name+".md")
		if err := os.MkdirAll(v.userDir, 0o755); err != nil {
			return nil, err
		}
		if err := fsutil.Write(dst, content); err != nil {
			return nil, err
		}
		v.res.path = dst
		if d.syncsAgents() {
			d.captureLocalAgentConfig()
		}
		d.changes.fireConfig()
		d.pokeStatus()
		return d.metaPromptInfoProto(v.res, false), nil

	case string(metaprompt.ScopeProject):
		rootFS, err := os.OpenRoot(v.realRoot)
		if err != nil {
			return nil, err
		}
		defer rootFS.Close()

		// Ensure .mako and .mako/meta-prompts stay confined inside realRoot.
		if err := ensureConfinedDir(rootFS, ".mako"); err != nil {
			return nil, err
		}
		if err := ensureConfinedDir(rootFS, filepath.FromSlash(projectMetaPrompts)); err != nil {
			return nil, err
		}
		targetRel := filepath.FromSlash(v.canonRel)
		if fi, err := rootFS.Lstat(targetRel); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("refusing to overwrite symlink at %s", v.canonRel)
		} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if err := writeFileAtomicInRoot(rootFS, targetRel, content, 0o644); err != nil {
			return nil, err
		}
		dst := filepath.Join(v.realRoot, targetRel)
		if d.repoTrust != nil {
			if _, err := d.repoTrust.Trust(v.realRoot, v.canonRel, v.res.sha256); err != nil {
				d.log.Warn("failed to record repo trust for saved meta prompt", "path", dst, "err", err)
			}
		}
		v.res.repoRoot = v.realRoot
		v.res.relPath = v.canonRel
		v.res.path = dst
		return d.metaPromptInfoProto(v.res, false), nil
	}
	return nil, fmt.Errorf("unsupported scope %q (want %q or %q)", v.scope, metaprompt.ScopeUser, metaprompt.ScopeProject)
}

func checkConfinedDirIfExists(rootFS *os.Root, relDir string) error {
	fi, err := rootFS.Lstat(relDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s must not be a symlink", filepath.ToSlash(relDir))
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", filepath.ToSlash(relDir))
	}
	return nil
}

func ensureConfinedDir(rootFS *os.Root, relDir string) error {
	if fi, err := rootFS.Lstat(relDir); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s must not be a symlink", filepath.ToSlash(relDir))
		}
		if !fi.IsDir() {
			return fmt.Errorf("%s is not a directory", filepath.ToSlash(relDir))
		}
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return rootFS.Mkdir(relDir, 0o755)
}

// writeFileAtomicInRoot atomically writes data to relPath strictly inside
// rootFS via a unique sibling temp file, fsync, and rootFS.Rename.
func writeFileAtomicInRoot(rootFS *os.Root, relPath string, data []byte, perm fs.FileMode) error {
	dir := filepath.Dir(relPath)
	base := filepath.Base(relPath)

	var (
		f       *os.File
		tmpName string
		err     error
	)
	for range 16 {
		var rnd [8]byte
		if _, rerr := rand.Read(rnd[:]); rerr != nil {
			return rerr
		}
		tmpName = filepath.Join(dir, "."+base+"-"+hex.EncodeToString(rnd[:])+".tmp")
		f, err = rootFS.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	if err != nil {
		return err
	}

	renamed := false
	defer func() {
		if !renamed {
			_ = rootFS.Remove(tmpName)
		}
	}()

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := rootFS.Rename(tmpName, relPath); err != nil {
		return err
	}
	renamed = true
	return nil
}

func (d *Daemon) deleteMetaPromptLocal(req *protocol.DeleteMetaPrompt) (*protocol.MetaPromptDeleted, error) {
	d.ensureMetaPromptsMigrated()

	name := strings.TrimSpace(req.GetName())
	if !metaprompt.ValidName(name) {
		return nil, fmt.Errorf("invalid meta prompt name %q", name)
	}
	scope := strings.TrimSpace(req.GetScope())
	switch scope {
	case string(metaprompt.ScopeUser):
		dir := d.metaPromptsDir()
		if dir == "" {
			return nil, errors.New("no meta-prompts directory configured")
		}
		dst := filepath.Join(dir, name+".md")
		if err := os.Remove(dst); err != nil {
			return nil, err
		}
		if d.syncsAgents() {
			d.captureLocalAgentConfig()
		}
		d.changes.fireConfig()
		d.pokeStatus()
		return &protocol.MetaPromptDeleted{Name: name, Scope: scope}, nil

	case string(metaprompt.ScopeProject):
		repoRoot, err := d.resolveMetaPromptRepoRootStrict(req.GetProjectDir())
		if err != nil {
			return nil, err
		}
		realRoot, canonRel, err := repotrust.Key(repoRoot, projectMetaRelPath(name))
		if err != nil {
			return nil, err
		}
		rootFS, err := os.OpenRoot(realRoot)
		if err != nil {
			return nil, err
		}
		defer rootFS.Close()
		if err := rootFS.Remove(filepath.FromSlash(canonRel)); err != nil {
			return nil, err
		}
		if d.repoTrust != nil {
			_, _ = d.repoTrust.Revoke(filepath.Join(realRoot, filepath.FromSlash(canonRel)))
		}
		return &protocol.MetaPromptDeleted{Name: name, Scope: scope}, nil

	default:
		return nil, fmt.Errorf("cannot delete meta prompt with scope %q (want %q or %q)", scope, metaprompt.ScopeUser, metaprompt.ScopeProject)
	}
}

func (d *Daemon) migrateMetaPromptsLocal(req *protocol.MigrateMetaPrompts) (*protocol.MetaPromptMigrationResult, error) {
	d.metaMigrateMu.Lock()
	targetDir := d.metaPromptsDir()
	rep, err := migrate.MigrateUserDir(d.templatesLegacyDir(), targetDir, d.pluginsDirForMigrate(), migrate.Options{
		DryRun:   req.GetDryRun(),
		Force:    req.GetForce(),
		Validate: metaprompt.Validate,
	})
	if err != nil {
		d.metaMigrateMu.Unlock()
		return nil, err
	}
	if !req.GetDryRun() && targetDir != "" {
		d.metaMigratedDir = targetDir
	}
	d.metaMigrateMu.Unlock()

	if !req.GetDryRun() {
		migrated := false
		for _, it := range rep.Items {
			if it.Status == migrate.StatusMigrated {
				migrated = true
				break
			}
		}
		if migrated {
			if d.syncsAgents() {
				d.captureLocalAgentConfig()
			}
			d.changes.fireConfig()
			d.pokeStatus()
		}
	}
	return &protocol.MetaPromptMigrationResult{Items: migrationItemsProto(rep.Items)}, nil
}

// --- RPC Handlers ---

func serveMetaPrompt[Req routed, Reply proto.Message](d *Daemon, ctx context.Context, stream *transport.Stream, env *protocol.Envelope,
	fromPeer bool, replyType protocol.Type, work func(context.Context, Req) (Reply, error)) error {
	if !d.peerAllowed(ctx, fromPeer) {
		return errMetaPromptPeer
	}
	req, err := protocol.Body[Req](env)
	if err != nil {
		return err
	}
	if err := d.denyPeerSSHTarget(ctx, req.GetNodeId(), localSessionID(req)); err != nil {
		return err
	}
	if d.isDirectSSH(req.GetNodeId()) {
		return errMetaPromptDirectSSH
	}
	reqCtx, stop := requestContext(ctx, stream, env)
	defer stop()

	var reply Reply
	if d.local(req.GetNodeId()) {
		reply, err = work(reqCtx, req)
	} else {
		reply, err = forward[Reply](reqCtx, d, env.Type(), req)
	}
	stop()
	if err != nil {
		return err
	}
	return stream.Send(replyType, env.GetId(), reply)
}

func (d *Daemon) handleListMetaPrompts(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	return serveMetaPrompt(d, ctx, stream, env, fromPeer, protocol.TypeMetaPrompts, func(_ context.Context, req *protocol.ListMetaPrompts) (*protocol.MetaPrompts, error) {
		return d.listMetaPromptsLocal(req)
	})
}

func (d *Daemon) handleSaveMetaPrompt(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	return serveMetaPrompt(d, ctx, stream, env, fromPeer, protocol.TypeMetaPromptSaved, func(_ context.Context, req *protocol.SaveMetaPrompt) (*protocol.MetaPromptSaved, error) {
		info, err := d.writeMetaPromptFile(req.GetScope(), req.GetProjectDir(), req.GetName(), req.GetContent(), req.GetReplace(), req.GetCheckOnly())
		if err != nil {
			return nil, err
		}
		return &protocol.MetaPromptSaved{Item: info}, nil
	})
}

func (d *Daemon) handleDeleteMetaPrompt(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	return serveMetaPrompt(d, ctx, stream, env, fromPeer, protocol.TypeMetaPromptDeleted, func(_ context.Context, req *protocol.DeleteMetaPrompt) (*protocol.MetaPromptDeleted, error) {
		return d.deleteMetaPromptLocal(req)
	})
}

func (d *Daemon) handleMigrateMetaPrompts(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	return serveMetaPrompt(d, ctx, stream, env, fromPeer, protocol.TypeMetaPromptMigrationResult, func(_ context.Context, req *protocol.MigrateMetaPrompts) (*protocol.MetaPromptMigrationResult, error) {
		return d.migrateMetaPromptsLocal(req)
	})
}

func (d *Daemon) handleRunMetaPrompt(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	if !d.peerAllowed(ctx, fromPeer) {
		return errMetaPromptPeer
	}
	req, err := protocol.Body[*protocol.RunMetaPrompt](env)
	if err != nil {
		return err
	}
	if err := d.denyPeerSSHTarget(ctx, req.GetNodeId(), strings.TrimSpace(req.GetSessionId())); err != nil {
		return err
	}
	if d.isDirectSSH(req.GetNodeId()) {
		return errMetaPromptDirectSSH
	}
	reqCtx, stop := requestContext(ctx, stream, env)
	defer stop()

	if req.GetNodeId() != "" && !d.local(req.GetNodeId()) {
		if sid := strings.TrimSpace(req.GetSessionId()); sid != "" && !d.remoteOwnsSession(req.GetNodeId(), sid) {
			if err := d.refuseRemoteFromSandbox(sid); err != nil {
				return err
			}
		}
		return d.forwardRunMetaPrompt(reqCtx, stop, stream, env.GetId(), req)
	}
	return d.runMetaPromptLocal(reqCtx, stop, stream, env.GetId(), req)
}

func (d *Daemon) forwardRunMetaPrompt(ctx context.Context, stop func(), client *transport.Stream, envID string, req *protocol.RunMetaPrompt) error {
	peer, err := d.streamFor(ctx, req)
	if err != nil {
		stop()
		return err
	}
	defer peer.Close()
	stopPeer := context.AfterFunc(ctx, func() { _ = peer.Hangup() })
	defer stopPeer()

	wireReq := routed(req)
	tunneled := d.ssh != nil && d.ssh.isDaemonTunnel(req.GetNodeId())
	if tunneled {
		wireReq = d.ssh.prepareDaemonRequest(req.GetNodeId(), req)
	}
	if err := peer.Send(protocol.TypeRunMetaPrompt, "", wireReq); err != nil {
		stop()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	var remoteID string
	if tunneled {
		remoteID = d.ssh.remoteNodeID(req.GetNodeId())
	}
	for {
		peerEnv, err := peer.Recv()
		if err != nil {
			stop()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		ev, err := transport.Reply[*protocol.MetaPromptEvent](peerEnv)
		if err != nil {
			stop()
			return err
		}
		if tunneled && len(ev.GetSpawned()) > 0 {
			cp := proto.CloneOf(ev)
			for i, si := range cp.Spawned {
				if restamped, ok := restampNodeID(si, remoteID, req.GetNodeId()); ok {
					cp.Spawned[i] = restamped
				}
			}
			ev = cp
		}
		if ev.GetDone() {
			stop()
			return client.Send(protocol.TypeMetaPromptEvent, envID, ev)
		}
		if err := client.Send(protocol.TypeMetaPromptEvent, envID, ev); err != nil {
			stop()
			return err
		}
	}
}

func (d *Daemon) runMetaPromptLocal(ctx context.Context, stop func(), stream *transport.Stream, envID string, req *protocol.RunMetaPrompt) error {
	if err := d.denyPeerSSHTarget(ctx, req.GetNodeId(), strings.TrimSpace(req.GetSessionId())); err != nil {
		stop()
		return err
	}
	d.ensureMetaPromptsMigrated()

	projectDir := d.resolveMetaPromptProjectDir(req.GetProjectDir(), req.GetSessionId(), req.GetBuiltins())
	repoRoot, _ := d.resolveMetaPromptRepoRoot(projectDir)

	var (
		mp    *metaprompt.MetaPrompt
		scope metaprompt.Scope
	)
	if len(req.GetSource()) > 0 {
		if len(req.GetSource()) > maxMetaPromptBytes {
			stop()
			return fmt.Errorf("meta prompt source is %d bytes; maximum allowed is %d bytes", len(req.GetSource()), maxMetaPromptBytes)
		}
		name := cmp.Or(strings.TrimSpace(req.GetName()), "meta-prompt")
		parsed, err := metaprompt.Parse(name, req.GetSource())
		if err != nil {
			stop()
			return err
		}
		mp = parsed
		scope = metaprompt.ScopeUser
	} else {
		name := strings.TrimSpace(req.GetName())
		resolved, err := d.resolveMetaPrompt(repoRoot, name)
		if err != nil {
			stop()
			return err
		}
		// Enforce repotrust gate BEFORE any JS execution — even when dry_run == true!
		if tf := d.checkProjectTrust(resolved); tf != nil {
			stop()
			return stream.Send(protocol.TypeMetaPromptEvent, envID, &protocol.MetaPromptEvent{
				Done:          true,
				UntrustedFile: tf,
			})
		}
		mp = resolved.mp
		scope = resolved.scope
	}

	host := d.newMetaPromptHost(req, projectDir, repoRoot, stream, envID)
	var (
		activeHost metaprompt.Host = host
		dry        *metaprompt.DryRunHost
	)
	if req.GetDryRun() {
		dry = metaprompt.NewDryRunHost(host)
		activeHost = dry
	}

	start := time.Now()
	out, runErr := mp.ExpandWith(ctx, req.GetArgs(), host.builtins, activeHost)

	// Mark stream done under sendMu BEFORE stopping the reader and sending the
	// final Done=true frame so no late mako.status call can write after Done=true.
	host.finishStream()
	stop()

	if runErr != nil {
		if tf := untrustedForError(runErr); tf != nil {
			return stream.Send(protocol.TypeMetaPromptEvent, envID, &protocol.MetaPromptEvent{
				Done:          true,
				UntrustedFile: tf,
			})
		}
		if !req.GetDryRun() && d.plugins != nil {
			d.plugins.PublishMetaPromptFailed(host.nodeID, host.sessionID, host.workDir, mp.Name, string(scope), runErr.Error())
		}
		return runErr
	}

	spawned := host.spawnedSessions()
	if !req.GetDryRun() && d.plugins != nil {
		d.plugins.PublishMetaPromptCompleted(host.nodeID, host.sessionID, host.workDir, mp.Name, string(scope), string(mp.Mode), time.Since(start).Milliseconds(), uint32(len(spawned)))
	}

	ev := &protocol.MetaPromptEvent{
		Done:    true,
		Output:  out,
		Mode:    string(mp.Mode),
		Spawned: spawned,
	}
	if dry != nil {
		trace := dry.Trace()
		if len(trace) > 0 {
			ev.Trace = make([]*protocol.MetaPromptTrace, len(trace))
			for i, te := range trace {
				ev.Trace[i] = &protocol.MetaPromptTrace{
					Method:     te.Method,
					Summary:    te.Summary,
					Stubbed:    te.Stubbed,
					DurationMs: te.DurationMs,
				}
			}
		}
	}
	return stream.Send(protocol.TypeMetaPromptEvent, envID, ev)
}
