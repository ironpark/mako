package ompview

import "github.com/ironpark/mako/internal/wire/protocol"

type Tree struct {
	Entries []TreeEntry `json:"entries"`
	LeafID  string      `json:"leafId"`
}

type TreeEntry struct {
	ID       string `json:"id"`
	Depth    int    `json:"depth"`
	Kind     string `json:"kind"`
	Preview  string `json:"preview,omitempty"`
	Label    string `json:"label,omitempty"`
	Active   bool   `json:"active,omitempty"`
	Forkable bool   `json:"forkable,omitempty"`
}

type TreeTarget struct {
	EntryID string `json:"entryId"`
}

type TreeNavigate struct {
	TreeTarget
	Summarize    bool   `json:"summarize,omitempty"`
	Instructions string `json:"instructions,omitempty"`
}

type TreeNavigation struct {
	Cancelled  bool    `json:"cancelled"`
	Aborted    bool    `json:"aborted,omitempty"`
	EditorText *string `json:"editorText,omitempty"`
}

type TreeLabel struct {
	TreeTarget
	Label string `json:"label"`
}

type TreeFork struct {
	Session *protocol.SessionInfo `json:"session"`
}
