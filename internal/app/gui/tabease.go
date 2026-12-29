package gui

import (
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
)

// tabEaseDuration is how long a tab takes to grow into its bar or shrink
// out of it.
const tabEaseDuration = 180 * time.Millisecond

// tabEase wraps ggui/ui.TabEase while remembering each tab's tabProject
// metadata for grouped tab bars.
type tabEase struct {
	inner    *ui.TabEase
	projects map[string]tabProject
}

func newTabEase() *tabEase {
	return &tabEase{
		inner:    ui.NewTabEase().Duration(tabEaseDuration),
		projects: map[string]tabProject{},
	}
}

func (e *tabEase) ensure() {
	if e.inner == nil {
		e.inner = ui.NewTabEase().Duration(tabEaseDuration)
	}
	if e.projects == nil {
		e.projects = map[string]tabProject{}
	}
}

// tabEaseOf is a pane's tab easing for the layout currently shown, made the
// first time it is asked for.
func (m *model) tabEaseOf(pane int) *tabEase {
	return m.layout.tabEaseOf(m.ws.layoutKey, pane)
}

// clearTabEases drops every cached tabEase entry so switching layouts starts
// fresh without leaving shrinking ghost tabs or retaining stale widget trees.
func (m *model) clearTabEases() {
	m.layout.clearTabEases()
}

// rekeyTabEases moves tabEase entries from oldKey to newKey when the currently
// shown layout is rekeyed in place.
func (m *model) rekeyTabEases(oldKey, newKey string) {
	m.layout.rekeyTabEases(oldKey, newKey)
}

func (e *tabEase) replace(old, next string) {
	if e == nil || old == "" || next == "" || old == next {
		return
	}
	e.ensure()
	if p, ok := e.projects[old]; ok {
		if _, exists := e.projects[next]; !exists {
			e.projects[next] = p
		}
		delete(e.projects, old)
	}
	e.inner.Replace(old, next)
}

type tabSlot = ui.TabSlot

func (e *tabEase) plan(tabs []string, hidden, lifted map[string]bool, projects map[string]tabProject, grouped bool) []tabSlot {
	e.ensure()
	groups := make(map[string]string, len(projects))
	for id, p := range projects {
		groups[id] = p.Key
		e.projects[id] = p
	}
	slots := e.inner.Plan(tabs, hidden, lifted, groups, grouped)
	kept := make(map[string]bool, len(slots)+len(tabs))
	for _, s := range slots {
		kept[s.ID] = true
	}
	for _, id := range tabs {
		kept[id] = true
	}
	for id := range e.projects {
		if !kept[id] {
			delete(e.projects, id)
		}
	}
	return slots
}

func (e *tabEase) project(id string) tabProject {
	if e == nil || e.projects == nil {
		return tabProject{}
	}
	return e.projects[id]
}

func (e *tabEase) cell(id string, face, w ggui.Widget) ggui.Widget {
	e.ensure()
	return e.inner.Cell(id, face, w)
}

func (e *tabEase) settled(id string) bool {
	if e == nil || e.inner == nil {
		return true
	}
	return e.inner.Settled(id)
}

func (e *tabEase) isBuilt() bool {
	return e != nil && e.inner != nil && e.inner.Built()
}
