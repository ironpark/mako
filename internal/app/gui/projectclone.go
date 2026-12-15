package gui

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"image/color"
	"path/filepath"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/platform"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	gitops "github.com/ironpark/mako/internal/dev/gitops/gitref"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/pkg/fsutil"
)

// cloneAsk is the state of the "Clone from Git URL" dialog.
type cloneAsk struct {
	Open      *ggui.StateValue[bool]
	Node      *ggui.StateValue[string]
	URL       *ggui.StateValue[string]
	BaseDir   *ggui.StateValue[string]
	Folder    *ggui.StateValue[string]
	AuthOpen  *ggui.StateValue[bool]
	Username  *ggui.StateValue[string]
	Password  *ggui.StateValue[string]
	SaveCreds *ggui.StateValue[bool]
	Cloning   *ggui.StateValue[bool]
	Err       *ggui.StateValue[string]

	targetSpace string
	gen         uint64
	cancel      context.CancelFunc
}

func newCloneAsk() *cloneAsk {
	return &cloneAsk{
		Open:      ggui.State(false),
		Node:      ggui.State(""),
		URL:       ggui.State(""),
		BaseDir:   ggui.State(""),
		Folder:    ggui.State(""),
		AuthOpen:  ggui.State(false),
		Username:  ggui.State(""),
		Password:  ggui.State(""),
		SaveCreds: ggui.State(true),
		Cloning:   ggui.State(false),
		Err:       ggui.State(""),
	}
}

func (c *cloneAsk) clearAuth() {
	signal.Set(c.AuthOpen, false)
	signal.Set(c.Username, "")
	signal.Set(c.Password, "")
	signal.Set(c.SaveCreds, true)
}

func (c *cloneAsk) stop() {
	c.gen++
	if c.cancel != nil {
		c.cancel()
		c.cancel = nil
	}
	signal.Set(c.Cloning, false)
}

// openCloneProject opens the dialog to clone a repository by Git URL.
func (m *model) openCloneProject() {
	m.openCloneProjectIn("")
}

func (m *model) openCloneProjectIn(spaceID string) {
	cl := m.Proj.Clone
	cl.stop()
	cl.clearAuth()
	cl.targetSpace = spaceID
	node := m.sessions.selfID()
	if filtered := signal.Peek(m.Prefs).ProjectMachine; filtered != "" {
		if n, ok := nodeIn(m.sessions.peekNodes(), filtered); ok && reachable(n) {
			node = filtered
		}
	}
	signal.Set(cl.Node, node)
	signal.Set(cl.URL, "")
	signal.Set(cl.Folder, "")
	signal.Set(cl.Err, "")
	if m.onThisMachine(node) {
		if dirs := signal.Peek(m.settings.ProjectDirs); len(dirs) > 0 {
			signal.Set(cl.BaseDir, dirs[0])
		} else {
			signal.Set(cl.BaseDir, signal.Peek(m.Prefs).DefaultProject)
		}
	} else {
		signal.Set(cl.BaseDir, "")
	}
	signal.Set(cl.Open, true)
}

func cloneDestinationPath(local bool, baseDir, folderOverride, rawURL string) (dest, folderName string, err error) {
	repoName, _, _, parseErr := gitops.ParseGitURL(rawURL)
	if parseErr != nil {
		return "", "", parseErr
	}
	folderName = strings.TrimSpace(folderOverride)
	if folderName == "" {
		folderName = repoName
	} else if folderName == "." || folderName == ".." || strings.ContainsAny(folderName, `/\`) {
		return "", "", errors.New(T("Invalid folder name"))
	}
	base := strings.TrimSpace(baseDir)
	if base == "" {
		return "", folderName, errors.New(T("Choose a destination folder"))
	}
	if local {
		expanded := fsutil.ExpandHome(base)
		if !filepath.IsAbs(expanded) {
			if abs, absErr := filepath.Abs(expanded); absErr == nil {
				expanded = abs
			}
		}
		return filepath.Join(filepath.Clean(expanded), folderName), folderName, nil
	}
	return strings.TrimRight(base, "/") + "/" + folderName, folderName, nil
}

func (m *model) submitCloneProject() {
	cl := m.Proj.Clone
	if signal.Peek(cl.Cloning) {
		return
	}
	node := signal.Peek(cl.Node)
	rawURL := strings.TrimSpace(signal.Peek(cl.URL))
	baseDir := strings.TrimSpace(signal.Peek(cl.BaseDir))
	folderOverride := strings.TrimSpace(signal.Peek(cl.Folder))
	username := strings.TrimSpace(signal.Peek(cl.Username))
	password := signal.Peek(cl.Password)
	saveCreds := signal.Peek(cl.SaveCreds)
	local := m.onThisMachine(node)
	remoteID := m.remoteID(node)
	targetSpace := cl.targetSpace

	var cred *gitops.HTTPSCredential
	if gitops.IsHTTPURL(rawURL) && password != "" {
		cred = &gitops.HTTPSCredential{
			Username: username,
			Password: password,
		}
	}

	_, parsedOwner, parsedRemote, parseErr := gitops.ParseGitURL(rawURL)
	if parseErr != nil {
		signal.Set(cl.Err, T("Enter a valid Git repository URL (https://, ssh://, or git@host:owner/repo.git)."))
		return
	}
	dest, folderName, destErr := cloneDestinationPath(local, baseDir, folderOverride, rawURL)
	if destErr != nil {
		signal.Set(cl.Err, destErr.Error())
		return
	}

	cl.stop()
	signal.Set(cl.Err, "")
	signal.Set(cl.Cloning, true)
	gen := cl.gen
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	cl.cancel = cancel

	finish := func(clonedPath, owner, remote string, err error) {
		if cl.gen != gen {
			return
		}
		signal.Set(cl.Cloning, false)
		cl.cancel = nil
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return
			}
			if gitops.IsHTTPURL(rawURL) && gitops.IsHTTPSAuthError(err.Error()) {
				signal.Set(cl.AuthOpen, true)
			}
			signal.Set(cl.Err, nodeErr(err))
			return
		}
		cl.clearAuth()
		signal.Set(cl.Open, false)
		repo := discoveredRepo{
			Path:   clonedPath,
			Name:   cmp.Or(projectName(clonedPath), folderName),
			Owner:  cmp.Or(owner, parsedOwner),
			Remote: cmp.Or(remote, parsedRemote),
		}
		m.importGitReposIn(node, []discoveredRepo{repo}, targetSpace)
		// Focus the added project in the sidebar.
		defs := m.projectsNow()
		kp := keptProject{Node: node, Path: clonedPath, Owner: repo.Owner, Remote: repo.Remote}
		if pl := placeKept(defs, kp); pl.At >= 0 {
			m.setScope(scopeKey{Section: defs[pl.At].ID})
		} else {
			key := sectionKey(defs, implicitKey(node, clonedPath, repo.Remote))
			m.setScope(scopeKey{Section: key})
		}
	}

	post := m.post
	go func() {
		defer cancel()
		var clonedPath, owner, remote string
		var err error
		if m.link == nil {
			err = errors.New("daemon unavailable")
		} else {
			c, dialErr := m.link.client(ctx)
			if dialErr != nil {
				err = dialErr
			} else {
				if cred != nil {
					payload, _ := json.Marshal(gitops.HTTPSAuthRequest{
						URL:      rawURL,
						Username: cred.Username,
						Password: cred.Password,
						Save:     saveCreds,
					})
					_, err = c.GitRun(ctx, &protocol.GitRun{
						NodeId:  remoteID,
						Op:      protocol.GitOpAuth,
						Message: string(payload),
						Force:   saveCreds,
					})
				}
				if err == nil {
					res, runErr := c.GitRun(ctx, &protocol.GitRun{
						NodeId:  remoteID,
						Root:    dest,
						Op:      protocol.GitOpClone,
						Message: rawURL,
					})
					if runErr != nil {
						err = runErr
					} else {
						clonedPath = cmp.Or(strings.TrimSpace(res.GetOutput()), dest)
						owner, remote = parsedOwner, parsedRemote
					}
				}
			}
		}
		if post != nil {
			post(func() { finish(clonedPath, owner, remote, err) })
		} else {
			finish(clonedPath, owner, remote, err)
		}
	}()
}

// Dialog UI -------------------------------------------------------------------

func cloneProjectDialog(m *model) ggui.Widget {
	cl := m.Proj.Clone
	was := false
	signal.Watch(cl.Open, func(on bool) {
		if was && !on {
			cl.stop()
			cl.clearAuth()
		}
		was = on
	})
	return ggui.If(cl.Open, func() ggui.Widget {
		return surface.Present(cl.Open, ui.Dialog(T("Clone from Git URL"), skin.ScrollControls(cloneProjectForm(m))).Width(540))
	})
}

func cloneProjectForm(m *model) ggui.Widget {
	cl := m.Proj.Clone
	nodeIDs := reachableNodeIDs(m)
	local := ggui.Derived(func(read ggui.Read) bool { return read.Get(cl.Node) == m.sessions.conn().Self.GetId() })
	multiNode := ggui.Map(nodeIDs, func(ids []string) bool { return len(ids) > 1 })

	nodeBind := signal.Bind(signal.Getter(cl.Node), func(id string) {
		if id == signal.Peek(cl.Node) {
			return
		}
		signal.Set(cl.Node, id)
		signal.Set(cl.Err, "")
		if m.onThisMachine(id) {
			if dirs := signal.Peek(m.settings.ProjectDirs); len(dirs) > 0 {
				signal.Set(cl.BaseDir, dirs[0])
			} else {
				signal.Set(cl.BaseDir, signal.Peek(m.Prefs).DefaultProject)
			}
		} else {
			signal.Set(cl.BaseDir, "")
		}
	})

	browseLocal := ui.Button(T("Browse…"), func(ggui.UI) {
		browseInto(func(dir string) {
			signal.Set(cl.BaseDir, dir)
			signal.Set(cl.Err, "")
		}, func(d platform.Dialogs) (string, error) {
			return d.PickFolder(platform.FileDialog{Title: T("Save location"), Directory: signal.Peek(cl.BaseDir)})
		})
	}).Outline()

	browseRemote := ui.Button(T("Browse…"), func(turn ggui.UI) {
		m.pickFolderFor(cl.Open, turn.Peek(cl.Node), turn.Peek(cl.BaseDir), signal.Setter(cl.Err), func(dir string) {
			if dir != "" {
				signal.Set(cl.BaseDir, dir)
				signal.Set(cl.Err, "")
			}
		})
	}).Outline()

	savedLocations := ggui.Reactive(func() ggui.Widget {
		if !signal.Get(local) {
			return widget.EmptyBox()
		}
		dirs := signal.Get(m.settings.ProjectDirs)
		cur := strings.TrimSpace(signal.Get(cl.BaseDir))
		if len(dirs) == 0 {
			return widget.Row(
				muted(widget.Text(T("Tip: configure default project locations in Settings ▸ General.")).Size(11.5)),
				widget.Spacer(),
				ui.Button(T("Manage…"), func(turn ggui.UI) {
					turn.Set(cl.Open, false)
					m.openSettings("general")
				}).Ghost().Pad(2, 6).Radius(5),
			).Gap(8).Align(widget.AlignCenter)
		}
		chips := make([]ggui.Widget, 0, len(dirs)+1)
		for _, d := range dirs {
			dir := d
			active := cur == dir || (cur != "" && filepath.Clean(fsutil.ExpandHome(cur)) == filepath.Clean(fsutil.ExpandHome(dir)))
			borderCol := pick[color.Color](active, skin.BorderAccent, skin.Border)
			fgCol := pick[color.Color](active, skin.AccentBright, skin.Muted)
			chip := ui.ButtonWith(
				widget.Row(
					icon("folder").Size(12).Color(fgCol),
					widget.Text(prettyPath(dir)).Size(11.5).Color(fgCol).NoWrap(),
				).Gap(5).Align(widget.AlignCenter),
				func(turn ggui.UI) {
					turn.Set(cl.BaseDir, dir)
					turn.Set(cl.Err, "")
				},
			).Ghost().Pad(4, 8).Radius(6).Name(prettyPath(dir))
			chips = append(chips, widget.Box(chip).Border(1, borderCol).Radius(6))
		}
		chips = append(chips, ui.Button(T("Manage…"), func(turn ggui.UI) {
			turn.Set(cl.Open, false)
			m.openSettings("general")
		}).Ghost().Pad(4, 8).Radius(6))
		return widget.Wrap(chips...).Gap(6)
	})

	baseRow := widget.Row(
		widget.Expanded(ui.TextField(cl.BaseDir).Placeholder("~/Projects").Name(T("Save location")).
			OnSubmit(func(string) { m.submitCloneProject() })),
		ggui.If(local, func() ggui.Widget { return browseLocal }).Else(func() ggui.Widget { return browseRemote }),
	).Gap(8).Align(widget.AlignCenter)

	folderField := ggui.Reactive(func() ggui.Widget {
		ph := T("Derived from repository URL")
		if name, _, _, err := gitops.ParseGitURL(signal.Get(cl.URL)); err == nil && name != "" {
			ph = name
		}
		return ui.TextField(cl.Folder).Placeholder(ph).Name(T("Folder name")).
			OnSubmit(func(string) { m.submitCloneProject() })
	})

	preview := ggui.Reactive(func() ggui.Widget {
		if signal.Get(cl.Cloning) {
			return muted(widget.Text(T("Cloning repository…")).Size(12))
		}
		if errMsg := signal.Get(cl.Err); errMsg != "" {
			return widget.Text(errMsg).Size(12).Color(skin.DotDown)
		}
		dest, _, err := cloneDestinationPath(signal.Get(local), signal.Get(cl.BaseDir), signal.Get(cl.Folder), signal.Get(cl.URL))
		if err != nil {
			return widget.EmptyBox()
		}
		return widget.Row(
			icon("folder-plus").Size(13).Color(skin.ExtraMuted),
			widget.Expanded(widget.Text(Tf("Clone into %s", prettyPath(dest))).Size(12).Font(ggui.DefaultMonoFont()).Color(skin.Muted).NoWrap().Ellipsis()),
		).Gap(6).Align(widget.AlignCenter)
	})

	footer := ggui.Reactive(func() ggui.Widget {
		cloning := signal.Get(cl.Cloning)
		canSubmit := !cloning && strings.TrimSpace(signal.Get(cl.URL)) != "" && strings.TrimSpace(signal.Get(cl.BaseDir)) != ""
		label := pick(cloning, T("Cloning…"), T("Clone & Add"))
		return widget.Row(
			ui.Button(T("Cancel"), func(turn ggui.UI) { turn.Set(cl.Open, false) }).Outline(),
			ui.Button(label, signal.Action(m.submitCloneProject)).Disabled(!canSubmit),
		).Gap(8).Justify(widget.JustifyEnd)
	})

	httpsAuthSection := ggui.Reactive(func() ggui.Widget {
		if !gitops.IsHTTPURL(signal.Get(cl.URL)) {
			return widget.EmptyBox()
		}
		open := signal.Get(cl.AuthOpen)
		chev := pick(open, "chevron-down", "chevron-right")
		toggle := ui.ButtonWith(
			widget.Row(
				icon(chev).Size(12).Color(skin.Muted),
				icon("lock").Size(12).Color(skin.Muted),
				widget.Text(T("HTTPS authentication")).Size(12).Color(skin.Fg).NoWrap(),
			).Gap(6).Align(widget.AlignCenter),
			func(turn ggui.UI) { turn.Set(cl.AuthOpen, !open) },
		).Ghost().Pad(4, 6).Radius(6).Name(T("HTTPS authentication"))
		if !open {
			return widget.Row(toggle, widget.Spacer()).Align(widget.AlignCenter)
		}
		body := widget.Box(widget.Column(
			muted(widget.Text(T("Optional if Git or gh is already signed in. Leave username blank to use a personal access token.")).Size(11.5)),
			ui.Field(T("Username (optional)"), ui.TextField(cl.Username).Placeholder("x-access-token").Name(T("Username (optional)")).
				OnSubmit(func(string) { m.submitCloneProject() })),
			ui.Field(T("Password or token"), ui.TextField(cl.Password).Password().Placeholder(T("Personal access token or password")).Name(T("Password or token")).
				OnSubmit(func(string) { m.submitCloneProject() })),
			ui.Checkbox(cl.SaveCreds, T("Save in Git credential store")),
		).Gap(8).Stretch()).Pad(10, 12).Fill(skin.Surface1).Border(1, skin.Border).Radius(8)
		return widget.Column(
			widget.Row(toggle, widget.Spacer()).Align(widget.AlignCenter),
			body,
		).Gap(6).Stretch()
	})

	return widget.Column(
		muted(widget.Text(T("Clone a Git repository into a local folder and add it to the sidebar.")).Size(12)),
		ggui.If(multiNode, func() ggui.Widget {
			return ui.Field(T("Node"), ui.Select(nodeBind).BindOptions(nodeIDs).Format(func(id string) string {
				return nodeName(m.sessions.peekNodes(), id)
			}).Name(T("Node")))
		}),
		ui.Field(T("Git URL"), ui.TextField(cl.URL).Placeholder("https://github.com/owner/repo.git").Name(T("Git URL")).
			OnSubmit(func(string) { m.submitCloneProject() })),
		httpsAuthSection,
		ui.Field(T("Save location"), widget.Column(baseRow, savedLocations).Gap(6).Stretch()),
		ui.Field(T("Folder name (optional)"), folderField),
		preview,
		footer,
	).Gap(12).Stretch()
}

// projectDirQuickPicks renders clickable chips for configured ProjectDirs
// inside project dialogs (e.g. Import git projects).
func projectDirQuickPicks(m *model, local ggui.Readable[bool], current ggui.Readable[string], onPick func(string)) ggui.Widget {
	return ggui.Reactive(func() ggui.Widget {
		if !signal.Get(local) {
			return widget.EmptyBox()
		}
		dirs := signal.Get(m.settings.ProjectDirs)
		if len(dirs) == 0 {
			return widget.EmptyBox()
		}
		cur := strings.TrimSpace(signal.Get(current))
		chips := make([]ggui.Widget, 0, len(dirs))
		for _, d := range dirs {
			dir := d
			active := cur == dir || (cur != "" && filepath.Clean(fsutil.ExpandHome(cur)) == filepath.Clean(fsutil.ExpandHome(dir)))
			borderCol := pick[color.Color](active, skin.BorderAccent, skin.Border)
			fgCol := pick[color.Color](active, skin.AccentBright, skin.Muted)
			chip := ui.ButtonWith(
				widget.Row(
					icon("folder").Size(12).Color(fgCol),
					widget.Text(prettyPath(dir)).Size(11.5).Color(fgCol).NoWrap(),
				).Gap(5).Align(widget.AlignCenter),
				func(ggui.UI) { onPick(dir) },
			).Ghost().Pad(4, 8).Radius(6).Name(prettyPath(dir))
			chips = append(chips, widget.Box(chip).Border(1, borderCol).Radius(6))
		}
		return widget.Wrap(chips...).Gap(6)
	})
}
