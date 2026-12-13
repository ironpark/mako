package gui

import (
	"maps"

	"github.com/ironpark/ggui"
)

// filesState is the Files tab's; see files.go. Its fields are the UI
// goroutine's.
type filesState struct {
	// The folders read, by dirKey; those open; the row chosen; and the
	// file shown. The image dialog is independent of the Files preview.
	Dirs    *ggui.StateValue[map[string]dirListing]
	Open    *ggui.StateValue[map[string]bool]
	Sel     *ggui.StateValue[string]
	Preview *ggui.StateValue[filePreview]
	Viewer  *ggui.StateValue[*imageCanvas]
	// A file operation asked of the user; Note shows a failure under the
	// Files header once its dialog has closed.
	Ops  fileOps
	Note *ggui.StateValue[string]
	// Clip is the file or folder copied or cut for Paste, in the Files tab
	// or a node's file browser; Path is "" for none.
	Clip *ggui.StateValue[pathDrag]
	// browsing counts the file browser windows open on each node, whose
	// folders pruneDirs keeps.
	browsing map[string]int
	// Trees counts the views showing what changed in a work tree, by
	// dirKey, which the window has the tree's node follow.
	Trees *ggui.StateValue[map[string]int]
	// watches are the nodes followed, by node ID; UI goroutine only.
	watches map[string]*nodeWatch
}

func newFilesState() *filesState {
	return &filesState{
		Dirs:     ggui.State(map[string]dirListing{}).WithEqual(deepEqual),
		Open:     ggui.State(map[string]bool{}).WithEqual(maps.Equal),
		Sel:      ggui.State(""),
		Preview:  ggui.State(filePreview{}).WithEqual(filePreview.same),
		Viewer:   ggui.State((*imageCanvas)(nil)),
		Ops:      newFileOps(),
		Note:     ggui.State(""),
		Clip:     ggui.State(pathDrag{}),
		browsing: map[string]int{},
		Trees:    ggui.State(map[string]int{}).WithEqual(maps.Equal),
		watches:  map[string]*nodeWatch{},
	}
}
