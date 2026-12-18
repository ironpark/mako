package gui

import "strings"

// Every workspace tab belongs to one tabKind, identified by its ID prefix
// (or lack of prefix for daemon-backed sessions). All persistence, transient
// preservation, close confirmation, and tidying behavior is driven from
// tabKindProps so adding a tab kind cannot accidentally leak into session
// checks or shared workspace CRDT layouts.

const (
	docPrefix       = "file\x00"
	diffPrefix      = "diff\x00"
	launchPrefix    = "new\x00"
	pluginTabPrefix = "ptab\x00"
	webTabPrefix    = "web\x00"
)

type tabKind uint8

const (
	tabKindNone tabKind = iota
	tabKindSession
	tabKindDoc
	tabKindDiff
	tabKindLaunch
	tabKindPlugin
	tabKindWeb
)

// tabKindSpec declares the static workspace and lifecycle properties of a tabKind.
type tabKindSpec struct {
	prefix         string
	persisted      bool // written into shared workspace CRDT (WorkspaceState.Layouts)
	transient      bool // window-local tab preserved across CRDT sync merges
	session        bool // daemon-backed session tab
	confirmOnClose bool // closing may prompt (sessions & dirty docs)
	tidyable       bool // eligible for "Clean tabs" (docs still check !Dirty; sessions check idle shell)
}

var tabKindProps = [...]tabKindSpec{
	tabKindNone:    {},
	tabKindSession: {persisted: true, transient: false, session: true, confirmOnClose: true, tidyable: false},
	tabKindDoc:     {prefix: docPrefix, persisted: true, transient: false, session: false, confirmOnClose: true, tidyable: true},
	tabKindDiff:    {prefix: diffPrefix, persisted: false, transient: true, session: false, confirmOnClose: false, tidyable: true},
	tabKindLaunch:  {prefix: launchPrefix, persisted: false, transient: true, session: false, confirmOnClose: false, tidyable: true},
	tabKindPlugin:  {prefix: pluginTabPrefix, persisted: false, transient: true, session: false, confirmOnClose: false, tidyable: true},
	tabKindWeb:     {prefix: webTabPrefix, persisted: false, transient: true, session: false, confirmOnClose: false, tidyable: false},
}

// tabKindOf classifies a workspace tab ID from its prefix.
func tabKindOf(id string) tabKind {
	if id == "" {
		return tabKindNone
	}
	for k := tabKindDoc; k <= tabKindWeb; k++ {
		if strings.HasPrefix(id, tabKindProps[k].prefix) {
			return k
		}
	}
	return tabKindSession
}

// tabSpecOf returns the static property row for tab id.
func tabSpecOf(id string) tabKindSpec {
	return tabKindProps[tabKindOf(id)]
}

func isDocTab(id string) bool     { return tabKindOf(id) == tabKindDoc }
func isDiffTab(id string) bool    { return tabKindOf(id) == tabKindDiff }
func isLaunchTab(id string) bool  { return tabKindOf(id) == tabKindLaunch }
func isPluginTab(id string) bool  { return tabKindOf(id) == tabKindPlugin }
func isWebTab(id string) bool     { return tabKindOf(id) == tabKindWeb }
func isSessionTab(id string) bool { return tabSpecOf(id).session }

// keptTab reports whether a tab kind is persisted in the shared workspace CRDT.
// Browser tabs (web\x00), diffs, launchers, and plugin tabs stay strictly local
// and are never written to WorkspaceState.Layouts.
func keptTab(id string) bool { return tabSpecOf(id).persisted }
