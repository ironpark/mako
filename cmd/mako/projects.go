package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/workspace"
	"github.com/ironpark/mako/pkg/fsutil"
)

// expandHome expands a leading ~, ~/, or ~\ to the user's home directory.
func expandHome(p string) string { return fsutil.ExpandHome(p) }

// cleanLocalPath resolves symlinks and cleans a local path for project
// location deduplication.
func cleanLocalPath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if real, err := filepath.EvalSymlinks(p); err == nil {
		p = real
	}
	return filepath.Clean(p)
}

const projectsCmdUsage = `Usage:
  mako projects [list] [--json]      list workspace projects
  mako projects add <path|git-url> [-name <name>] [-dir <base-dir>] [-folder <name>] [-space <space>] [--json]
                                     add a local folder or clone a Git URL as a project
  mako projects dirs [add <path>|remove <path>|default <path>]
                                     list or configure default project storage directories
`

func projectsHelpIfRequested(args []string, stdout io.Writer) (bool, error) {
	if len(args) == 0 {
		return false, nil
	}
	switch args[0] {
	case "-h", "-help", "--help", "help":
		_, err := io.WriteString(stdout, projectsCmdUsage)
		return true, err
	case "list", "ls":
		fs := newSilentFlagSet("projects list")
		_ = fs.Bool("json", false, "output JSON")
		_, err := parseCLIFlags(fs, args[1:])
		if errors.Is(err, flag.ErrHelp) {
			_, werr := io.WriteString(stdout, projectsCmdUsage)
			return true, werr
		}
	case "add":
		fs := newSilentFlagSet("projects add")
		_ = fs.String("name", "", "")
		_ = fs.String("dir", "", "")
		_ = fs.String("folder", "", "")
		_ = fs.String("space", "", "")
		_ = fs.Bool("json", false, "")
		_, err := parseCLIFlags(fs, args[1:])
		if errors.Is(err, flag.ErrHelp) {
			_, werr := io.WriteString(stdout, projectsCmdUsage)
			return true, werr
		}
	default:
		if strings.HasPrefix(args[0], "-") {
			fs := newSilentFlagSet("projects list")
			_ = fs.Bool("json", false, "output JSON")
			_, err := parseCLIFlags(fs, args)
			if errors.Is(err, flag.ErrHelp) {
				_, werr := io.WriteString(stdout, projectsCmdUsage)
				return true, werr
			}
		}
	}
	return false, nil
}

// projectsDirs handles `mako projects dirs [add <path>|remove <path>|default <path>]`
// directly on config.json (no daemon required).
func projectsDirs(args []string) error {
	if len(args) > 0 && (args[0] == "-h" || args[0] == "-help" || args[0] == "--help" || args[0] == "help") {
		_, err := io.WriteString(os.Stdout, projectsCmdUsage)
		return err
	}
	if len(args) == 0 || (len(args) == 1 && (args[0] == "--json" || args[0] == "-json")) {
		path, err := config.Path()
		if err != nil {
			return err
		}
		doc, err := config.ReadDocument(path)
		if err != nil {
			return err
		}
		if serr := doc.SectionError("project_dirs"); serr != nil {
			return serr
		}
		dirs := config.NormalizeProjectDirs(doc.Config.ProjectDirs)
		if len(args) == 1 {
			if dirs == nil {
				dirs = []string{}
			}
			out, _ := json.MarshalIndent(dirs, "", "  ")
			fmt.Println(string(out))
			return nil
		}
		if len(dirs) == 0 {
			fmt.Println("No default project storage directories configured.")
			fmt.Println("Add one with: mako projects dirs add ~/Projects")
			return nil
		}
		for i, d := range dirs {
			if i == 0 {
				fmt.Printf("%s (default)\n", d)
			} else {
				fmt.Println(d)
			}
		}
		return nil
	}

	op := args[0]
	rest := args[1:]
	switch op {
	case "add":
		if len(rest) < 1 {
			return errors.New("projects dirs add takes one or more folder paths")
		}
		res, err := config.Edit(config.EditOptions{}, func(doc *config.Document) (config.MergeReport, error) {
			next := append(slices.Clone(doc.Config.ProjectDirs), rest...)
			doc.Config.ProjectDirs = config.NormalizeProjectDirs(next)
			doc.MarkSection("project_dirs")
			return config.MergeReport{}, nil
		})
		if err != nil {
			return err
		}
		for i, d := range res.Saved.ProjectDirs {
			if i == 0 {
				fmt.Printf("%s (default)\n", d)
			} else {
				fmt.Println(d)
			}
		}
		return nil

	case "remove", "rm":
		if len(rest) != 1 {
			return errors.New("projects dirs remove takes a folder path")
		}
		target := filepath.Clean(expandHome(strings.TrimSpace(rest[0])))
		if _, err := config.Edit(config.EditOptions{}, func(doc *config.Document) (config.MergeReport, error) {
			var kept []string
			removed := false
			for _, d := range config.NormalizeProjectDirs(doc.Config.ProjectDirs) {
				if filepath.Clean(expandHome(d)) == target || d == strings.TrimSpace(rest[0]) {
					removed = true
					continue
				}
				kept = append(kept, d)
			}
			if !removed {
				return config.MergeReport{}, notFoundErrorf("project storage directory %q not found", rest[0])
			}
			doc.Config.ProjectDirs = kept
			doc.MarkSection("project_dirs")
			return config.MergeReport{}, nil
		}); err != nil {
			return err
		}
		fmt.Printf("Removed %s\n", rest[0])
		return nil

	case "default":
		if len(rest) != 1 {
			return errors.New("projects dirs default takes a folder path")
		}
		want := strings.TrimSpace(rest[0])
		res, err := config.Edit(config.EditOptions{}, func(doc *config.Document) (config.MergeReport, error) {
			next := append([]string{want}, doc.Config.ProjectDirs...)
			doc.Config.ProjectDirs = config.NormalizeProjectDirs(next)
			doc.MarkSection("project_dirs")
			return config.MergeReport{}, nil
		})
		if err != nil {
			return err
		}
		fmt.Printf("Default project storage directory set to %s\n", res.Saved.ProjectDirs[0])
		return nil

	default:
		return fmt.Errorf("unknown projects dirs command %q (expected add, remove, or default)", op)
	}
}

func projectsCmd(ctx context.Context, c *client.Client, cfg *config.Config, nodeID string, args []string) error {
	if len(args) == 0 {
		return listProjectsCmd(ctx, c, nil)
	}
	switch args[0] {
	case "-h", "-help", "--help", "help":
		_, err := io.WriteString(os.Stdout, projectsCmdUsage)
		return err
	case "list", "ls":
		return listProjectsCmd(ctx, c, args[1:])
	case "add":
		return addProjectCmd(ctx, c, cfg, nodeID, args[1:])
	case "dirs":
		return projectsDirs(args[1:])
	default:
		if strings.HasPrefix(args[0], "-") {
			return listProjectsCmd(ctx, c, args)
		}
		return usageErrorf("unknown projects command %q (expected list, add, or dirs)", args[0])
	}
}

func listProjectsCmd(ctx context.Context, c *client.Client, args []string) error {
	fs := newSilentFlagSet("projects list")
	asJSON := fs.Bool("json", false, "output JSON")
	pos, err := parseCLIFlags(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, werr := io.WriteString(os.Stdout, projectsCmdUsage)
			return werr
		}
		return err
	}
	if len(pos) > 0 {
		return usageErrorf("projects list takes no positional arguments (got %q)", pos[0])
	}
	ws, err := c.Workspace(ctx)
	if err != nil {
		return err
	}
	st := ws.GetState()
	selfID := c.Node().GetId()

	type item struct {
		ID     string   `json:"id"`
		Name   string   `json:"name"`
		Paths  []string `json:"paths"`
		Remote string   `json:"remote,omitempty"`
		Owner  string   `json:"owner,omitempty"`
	}
	projs := workspace.Projects(st)
	items := make([]item, 0, len(projs))
	for _, p := range projs {
		var localPaths, allPaths []string
		var remote, owner string
		for _, r := range workspace.Roots(p) {
			if remote == "" {
				remote = r.GetRemote().GetValue()
			}
			if owner == "" {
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
				if (n == selfID || n == "") && !slices.Contains(localPaths, path) {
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
		items = append(items, item{
			ID:     p.GetId(),
			Name:   name,
			Paths:  paths,
			Remote: remote,
			Owner:  owner,
		})
	}
	if *asJSON {
		out, _ := json.MarshalIndent(items, "", "  ")
		fmt.Println(string(out))
		return nil
	}
	if len(items) == 0 {
		fmt.Println("No projects registered.")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tNAME\tPATHS\tREMOTE")
	for _, it := range items {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", it.ID, it.Name, strings.Join(it.Paths, ", "), it.Remote)
	}
	return w.Flush()
}

func addProjectCmd(ctx context.Context, c *client.Client, cfg *config.Config, nodeID string, args []string) error {
	fs := flag.NewFlagSet("projects add", flag.ContinueOnError)
	configureSubcommandFlagSet(fs, args, os.Stderr)
	name := fs.String("name", "", "optional project display name")
	baseDir := fs.String("dir", "", "base directory to clone into (for git URLs; defaults to first configured project_dirs)")
	folder := fs.String("folder", "", "optional subfolder name when cloning a git URL")
	space := fs.String("space", "", "optional target space ID or name")
	asJSON := fs.Bool("json", false, "output JSON")
	pos, err := parseInterleaved(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, werr := io.WriteString(os.Stdout, projectsCmdUsage)
			return werr
		}
		return err
	}
	if len(pos) != 1 {
		return errors.New("projects add takes a local folder path or git URL")
	}
	target := strings.TrimSpace(pos[0])
	if target == "" {
		return errors.New("projects add takes a local folder path or git URL")
	}

	targetNodeID := c.Node().GetId()
	remoteNode := ""
	if nodeID != "" {
		resolved, err := findNode(ctx, c, nodeID)
		if err != nil {
			return err
		}
		targetNodeID = resolved
		if resolved != c.Node().GetId() {
			remoteNode = resolved
		}
	}

	var absPath, owner, remote string
	var cloned bool

	if gitops.IsGitURL(target) {
		repoName, parsedOwner, parsedRemote, err := gitops.ParseGitURL(target)
		if err != nil {
			return err
		}
		folderName := strings.TrimSpace(*folder)
		if folderName == "" {
			folderName = repoName
		} else if folderName == "." || folderName == ".." || strings.ContainsAny(folderName, `/\`) {
			return fmt.Errorf("invalid folder name %q", folderName)
		}

		parent := strings.TrimSpace(*baseDir)
		if parent == "" {
			if remoteNode != "" {
				return errors.New("when cloning on a remote node, pass -dir <directory>")
			}
			dirs := config.NormalizeProjectDirs(cfg.ProjectDirs)
			if len(dirs) == 0 {
				return errors.New("no default project storage directory configured; pass -dir <directory> or run `mako projects dirs add <path>`")
			}
			parent = dirs[0]
		}
		if remoteNode == "" {
			parent = expandHome(parent)
			if abs, err := filepath.Abs(parent); err == nil {
				parent = abs
			}
			parent = filepath.Clean(parent)
		}
		dest := filepath.Join(parent, folderName)
		if remoteNode != "" {
			dest = strings.TrimRight(parent, "/") + "/" + folderName
		}

		cloneCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		res, err := c.GitRun(cloneCtx, &protocol.GitRun{
			NodeId:  remoteNode,
			Root:    dest,
			Op:      protocol.GitOpClone,
			Message: target,
		})
		if err != nil {
			return err
		}
		absPath = cmp.Or(strings.TrimSpace(res.GetOutput()), dest)
		owner, remote = parsedOwner, parsedRemote
		if remoteNode == "" {
			_, _, hOwner, hRemote := gitops.Head(absPath)
			owner = cmp.Or(hOwner, owner)
			remote = cmp.Or(hRemote, remote)
		}
		cloned = true
	} else {
		p := target
		if remoteNode == "" {
			p = expandHome(target)
			abs, err := filepath.Abs(p)
			if err != nil {
				return err
			}
			fi, err := os.Stat(abs)
			if err != nil {
				return err
			}
			if !fi.IsDir() {
				return fmt.Errorf("%s is not a directory", abs)
			}
			if real, err := filepath.EvalSymlinks(abs); err == nil {
				abs = real
			}
			absPath = filepath.Clean(abs)
			_, _, owner, remote = gitops.Head(absPath)
		} else {
			absPath = p
		}
	}

	ws, err := c.Workspace(ctx)
	if err != nil {
		return err
	}

	var cleanFn func(string) string
	if remoteNode == "" {
		cleanFn = cleanLocalPath
	}
	plan, err := workspace.PlanProjectAdd(ws.GetState(), workspace.ProjectAddOptions{
		NodeID:               targetNodeID,
		Path:                 absPath,
		CustomName:           strings.TrimSpace(*name),
		Owner:                owner,
		Remote:               remote,
		SpaceRef:             strings.TrimSpace(*space),
		AllowEmptyLegacyNode: remoteNode == "",
		CleanPath:            cleanFn,
	})
	if err != nil {
		return err
	}
	if plan.Delta != nil {
		if _, err := c.SetWorkspace(ctx, &protocol.Workspace{State: plan.Delta}); err != nil {
			return err
		}
	}

	if *asJSON {
		out, _ := json.MarshalIndent(struct {
			ID             string `json:"id"`
			Name           string `json:"name"`
			Path           string `json:"path"`
			Remote         string `json:"remote,omitempty"`
			Owner          string `json:"owner,omitempty"`
			SpaceID        string `json:"space_id,omitempty"`
			Cloned         bool   `json:"cloned,omitempty"`
			AlreadyExisted bool   `json:"already_existed,omitempty"`
		}{
			ID:             plan.ProjectID,
			Name:           plan.DisplayName,
			Path:           absPath,
			Remote:         remote,
			Owner:          owner,
			SpaceID:        plan.SpaceID,
			Cloned:         cloned,
			AlreadyExisted: plan.AlreadyExisted,
		}, "", "  ")
		fmt.Println(string(out))
		return nil
	}
	action := "Added"
	if cloned {
		action = "Cloned and added"
	} else if plan.AlreadyExisted {
		action = "Already registered"
	}
	fmt.Printf("%s project %s (%s) at %s\n", action, plan.DisplayName, plan.ProjectID, absPath)
	return nil
}
