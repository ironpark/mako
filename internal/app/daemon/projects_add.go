package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/workspace"
	"github.com/ironpark/mako/pkg/fsutil"
)

// expandHome expands a leading ~, ~/, or ~\ to the user's home directory.
func expandHome(p string) string { return fsutil.ExpandHome(p) }

// agentProjectSummary describes a workspace project returned by `mako-project list`.
type agentProjectSummary struct {
	ID     string   `json:"id"`
	Name   string   `json:"name"`
	Paths  []string `json:"paths"`
	Remote string   `json:"remote,omitempty"`
	Owner  string   `json:"owner,omitempty"`
	Spaces []string `json:"spaces,omitempty"`
}

// agentProjectAddResult describes the result of `mako-project add`.
type agentProjectAddResult struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Path           string `json:"path"`
	Remote         string `json:"remote,omitempty"`
	Owner          string `json:"owner,omitempty"`
	SpaceID        string `json:"space_id,omitempty"`
	Cloned         bool   `json:"cloned,omitempty"`
	AlreadyExisted bool   `json:"already_existed,omitempty"`
}

// listWorkspaceProjects returns visible projects from the workspace CRDT (falling
// back to the local project store when the workspace holds none yet).
func (d *Daemon) listWorkspaceProjects() []agentProjectSummary {
	nodeID := d.config().NodeID
	st := d.workspace.get(false).GetState()
	projs := workspace.Projects(st)
	if len(projs) == 0 {
		scopes := d.projects.get()
		out := make([]agentProjectSummary, 0, len(scopes))
		for _, s := range scopes {
			name := s.GetName()
			if name == "" && len(s.GetPaths()) > 0 {
				name = filepath.Base(s.GetPaths()[0])
			}
			out = append(out, agentProjectSummary{
				ID:    s.GetId(),
				Name:  name,
				Paths: slices.Clone(s.GetPaths()),
			})
		}
		return out
	}

	spaceByProject := map[string][]string{}
	for _, sp := range workspace.Spaces(st) {
		label := cmp.Or(sp.GetName().GetValue(), sp.GetId())
		for _, pid := range workspace.SpaceProjects(st, sp) {
			if !slices.Contains(spaceByProject[pid], label) {
				spaceByProject[pid] = append(spaceByProject[pid], label)
			}
		}
	}

	out := make([]agentProjectSummary, 0, len(projs))
	for _, p := range projs {
		var localPaths, allPaths []string
		var remote, owner string
		for _, r := range workspace.Roots(p) {
			if remote == "" && r.GetRemote().GetValue() != "" {
				remote = r.GetRemote().GetValue()
			}
			if owner == "" && r.GetOwner().GetValue() != "" {
				owner = r.GetOwner().GetValue()
			}
			for _, key := range workspace.Members(r.GetLocations()) {
				n, path, ok := workspace.SplitLocation(key)
				if !ok || path == "" {
					continue
				}
				if !slices.Contains(allPaths, path) {
					allPaths = append(allPaths, path)
				}
				if (n == nodeID || n == "") && !slices.Contains(localPaths, path) {
					localPaths = append(localPaths, path)
				}
			}
		}
		paths := localPaths
		if len(paths) == 0 {
			paths = allPaths
		}
		name := p.GetName().GetValue()
		if name == "" && len(paths) > 0 {
			name = filepath.Base(paths[0])
		}
		if name == "" && remote != "" {
			name = filepath.Base(remote)
		}
		out = append(out, agentProjectSummary{
			ID:     p.GetId(),
			Name:   name,
			Paths:  paths,
			Remote: remote,
			Owner:  owner,
			Spaces: spaceByProject[p.GetId()],
		})
	}
	return out
}

// addProjectFromCLI clones (when target is a git URL) or validates (when target
// is a local folder) and registers the project into the daemon's workspace CRDT.
// A new project goes to the space spaceRef names, else to the one that caller,
// the session adding it, is placed in.
func (d *Daemon) addProjectFromCLI(ctx context.Context, caller *protocol.SessionInfo, target, name, baseDir, folder, spaceRef string) (agentProjectAddResult, error) {
	callerCwd := caller.GetProject()
	target = strings.TrimSpace(target)
	if target == "" {
		return agentProjectAddResult{}, errors.New("a local folder path or git URL is required")
	}

	var absPath, owner, remote string
	var cloned bool

	if gitops.IsGitURL(target) {
		repoName, _, _, err := gitops.ParseGitURL(target)
		if err != nil {
			return agentProjectAddResult{}, err
		}
		folderName := strings.TrimSpace(folder)
		if folderName == "" {
			folderName = repoName
		} else if folderName == "." || folderName == ".." || strings.ContainsAny(folderName, `/\`) {
			return agentProjectAddResult{}, fmt.Errorf("invalid folder name %q", folderName)
		}

		parent := strings.TrimSpace(baseDir)
		if parent == "" {
			dirs := d.projectStorageDirs()
			if len(dirs) == 0 {
				return agentProjectAddResult{}, errors.New("no default project storage directory is configured; pass --dir <directory> or add one in Settings ▸ General (or `mako projects dirs add <path>`)")
			}
			parent = dirs[0]
		}
		parent = expandHome(parent)
		if !filepath.IsAbs(parent) {
			if callerCwd != "" {
				parent = filepath.Join(callerCwd, parent)
			} else if abs, err := filepath.Abs(parent); err == nil {
				parent = abs
			}
		}
		parent = filepath.Clean(parent)
		dest := filepath.Join(parent, folderName)

		cloneCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		res, err := gitops.CloneWithInfo(cloneCtx, target, dest)
		if err != nil {
			return agentProjectAddResult{}, err
		}
		absPath, owner, remote = res.Path, res.Owner, res.Remote
		cloned = !res.AlreadyExisted
	} else {
		p := expandHome(target)
		if !filepath.IsAbs(p) {
			if callerCwd != "" {
				p = filepath.Join(callerCwd, p)
			} else if abs, err := filepath.Abs(p); err == nil {
				p = abs
			}
		}
		p = filepath.Clean(p)
		fi, err := os.Stat(p)
		if err != nil {
			return agentProjectAddResult{}, err
		}
		if !fi.IsDir() {
			return agentProjectAddResult{}, fmt.Errorf("%s is not a directory", p)
		}
		absPath = cleanPath(p)
		_, _, owner, remote = gitops.Head(absPath)
	}

	res, err := d.registerWorkspaceProject(absPath, strings.TrimSpace(name), owner, remote, strings.TrimSpace(spaceRef), caller)
	if err != nil {
		return agentProjectAddResult{}, err
	}
	res.Cloned = cloned
	return res, nil
}

// registerWorkspaceProject adds (nodeID, absPath) to the daemon's workspace CRDT
// and triggers workspaceChanged so GUI windows, peers, and plugins update live.
// caller is the session adding it, nil for none.
func (d *Daemon) registerWorkspaceProject(absPath, customName, owner, remote, spaceRef string, caller *protocol.SessionInfo) (agentProjectAddResult, error) {
	st := d.workspace.get(false).GetState()
	var addedIn string
	if caller != nil && spaceRef == "" {
		// A session nothing places is only listed in the default space: a
		// project it adds goes where its owner's do, as any unplaced one.
		if id, _, why := d.spaceForSession(st, caller); why != workspace.ByDefault {
			addedIn = id
		}
	}
	plan, err := workspace.PlanProjectAdd(st, workspace.ProjectAddOptions{
		NodeID:               d.config().NodeID,
		Path:                 absPath,
		CustomName:           customName,
		Owner:                owner,
		Remote:               remote,
		SpaceRef:             spaceRef,
		AddedIn:              addedIn,
		AllowEmptyLegacyNode: true,
		CleanPath:            cleanPath,
	})
	if err != nil {
		return agentProjectAddResult{}, err
	}
	if plan.Delta != nil {
		changed, err := d.workspace.edit(plan.Delta)
		if err != nil {
			return agentProjectAddResult{}, err
		}
		if changed {
			d.workspaceChanged()
		}
	}
	return agentProjectAddResult{
		ID:             plan.ProjectID,
		Name:           plan.DisplayName,
		Path:           absPath,
		Remote:         remote,
		Owner:          owner,
		SpaceID:        plan.SpaceID,
		AlreadyExisted: plan.AlreadyExisted,
	}, nil
}
