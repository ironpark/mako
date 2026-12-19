package gui

import (
	"fmt"
	"path"
	"path/filepath"
	"strings"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// handlePluginDone applies gesture-gated window effects returned by the daemon
// in answer to a PluginAction or BlockEvent: external web links, toasts,
// clipboard text, and window intents (diff, file, forge PR/runs, create PR).
func (m *model) handlePluginDone(done *protocol.PluginDone) {
	m.handlePluginDoneIn(nil, done)
}

func (m *model) handlePluginDoneIn(sw *spaceWindowState, done *protocol.PluginDone) {
	if done == nil {
		return
	}
	openPluginLink(done.GetOpenUrl())
	m.showPluginToast(done.GetToast())
	if text := done.GetCopyText(); text != "" {
		ggui.CurrentClipboard().Write(text)
	}
	for _, o := range done.GetOpen() {
		m.dispatchPluginOpenIn(sw, o)
	}
}

// pluginIntentNode normalizes a plugin intent's node field ("", "local", or a
// node ID) into the GUI's fileRoot.Node representation.
func (m *model) pluginIntentNode(node string) string {
	if node == "" || node == protocol.LocalScopeNode {
		return m.sessions.selfID()
	}
	return node
}

// dispatchPluginOpen runs one PluginOpen window intent against the window's
// native tabs and dialogs.
func (m *model) dispatchPluginOpen(o *protocol.PluginOpen) {
	m.dispatchPluginOpenIn(nil, o)
}

func (m *model) dispatchPluginOpenIn(sw *spaceWindowState, o *protocol.PluginOpen) {
	if o == nil {
		return
	}
	node := m.pluginIntentNode(o.GetNode())
	folder := o.GetFolder()
	repo := o.GetRepo()

	switch o.GetKind() {
	case "diff":
		if repo == "" {
			repo = folder
		}
		if folder == "" {
			folder = repo
		}
		if o.GetPath() == "" || repo == "" {
			return
		}
		f := &protocol.GitFile{
			Path:    o.GetPath(),
			From:    o.GetFrom(),
			Status:  o.GetStatus(),
			Added:   o.GetAdded(),
			Removed: o.GetRemoved(),
			Binary:  o.GetBinary(),
		}
		if o.GetNumber() > 0 && o.GetCommit() != "" {
			// A pull request's change, at its head.
			m.openDiffFromIn(sw, diffTab{Root: fileRoot{Node: node, Path: folder}, Repo: repo, Commit: o.GetCommit(), Pull: o.GetNumber()}, f, o.GetPreview())
			return
		}
		m.openDiffFromIn(sw, diffTab{
			Root:       fileRoot{Node: node, Path: folder},
			Repo:       repo,
			Scope:      o.GetDiffScope(),
			Commit:     o.GetCommit(),
			Base:       o.GetBase(),
			Checkpoint: o.GetCheckpoint(),
			SessionID:  o.GetSessionId(),
		}, f, o.GetPreview())

	case "search_diff":
		if repo == "" {
			repo = folder
		}
		if folder == "" {
			folder = repo
		}
		if repo == "" {
			return
		}
		m.openDiffSearchTargetIn(sw, diffSearchTarget{
			Root:       fileRoot{Node: node, Path: folder},
			Repo:       repo,
			Scope:      o.GetDiffScope(),
			Base:       o.GetBase(),
			Commit:     o.GetCommit(),
			Checkpoint: o.GetCheckpoint(),
			SessionID:  o.GetSessionId(),
		})

	case "file":
		p := o.GetPath()
		if p == "" {
			return
		}
		if folder != "" && !filepath.IsAbs(p) && !strings.HasPrefix(p, "/") && !isWindowsAbsPath(p) {
			p = joinPath(folder, p)
		}
		name := path.Base(strings.ReplaceAll(p, "\\", "/"))
		it := fileItem{
			Key:  dirKey(node, p),
			Node: node,
			Path: p,
			Name: name,
		}
		if folder != "" {
			m.ensureDoc(it, fileRoot{Node: node, Path: folder})
		}
		switch {
		case o.GetLine() > 0:
			m.openFileAtIn(sw, it, int(o.GetLine()))
		case o.GetPreview():
			m.previewFileIn(sw, it)
		default:
			m.openFileIn(sw, it)
		}

	case "pr", "runs", "run", "create_pr":
		// The source control tab shows the forge: it opens what was asked.
		if folder == "" {
			folder = repo
		}
		what := "create_pr"
		switch o.GetKind() {
		case "pr":
			what = fmt.Sprintf("pr:%d", o.GetNumber())
		case "runs", "run":
			what = fmt.Sprintf("run:%d", o.GetNumber())
		}
		var root fileRoot
		if folder != "" {
			root = fileRoot{Node: node, Path: folder}
		}
		m.openSourceControl(root, what)

	case "repo":
		// The source control tab shows another of the project's folders,
		// or again the one it follows.
		m.showRepoFolder(fileRoot{Node: node, Path: folder})

	case "new_session":
		// A new session's dialog, filled in as the plugin asked: the user
		// starts it, or not.
		if folder == "" {
			return
		}
		open := func(start string) {
			signal.Update(m.openNew(node, folder).Form, func(f newSession) newSession {
				f.Prompt = o.GetText()
				if o.GetWorktree() {
					f.Worktree, f.Branch, f.Base, f.Start = true, o.GetBranch(), o.GetBase(), start
				}
				return f
			})
		}
		if n := o.GetNumber(); n > 0 && o.GetWorktree() {
			// A pull request's head is fetched first, for the worktree to
			// start at.
			m.fetchPullHead(fileRoot{Node: node, Path: folder}, n, open)
			return
		}
		open(o.GetCommit())

	case "draft_message":
		if o.GetText() != "" {
			m.sendToSession(o.GetText())
		}

	case "tab":
		if o.GetBlock() == "" {
			return
		}
		pt := pluginTab{
			Block:   o.GetBlock(),
			Key:     o.GetKey(),
			Title:   o.GetTitle(),
			Icon:    o.GetIcon(),
			Scope:   o.GetScope(),
			Params:  o.GetParams(),
			Preview: o.GetPreview(),
		}
		if folder != "" {
			pt.Root = fileRoot{Node: node, Path: folder}
		}
		m.openPluginTabIn(sw, pt)

	case "close_tab":
		if o.GetBlock() == "" {
			return
		}
		m.closePluginTabByKeyIn(sw, o.GetBlock(), o.GetKey())

	case "session":
		sid := o.GetKey()
		if sid == "" {
			return
		}
		if sw != nil {
			m.spaceWindowSelectSession(sw, sid)
			return
		}
		m.clearSidebarPage()
		m.settings.leaveSettings()
		m.selectSession(sid)
	}
}

func isWindowsAbsPath(p string) bool {
	return len(p) >= 3 && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) && p[1] == ':' && (p[2] == '\\' || p[2] == '/')
}
