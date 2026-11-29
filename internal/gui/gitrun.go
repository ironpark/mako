package gui

import "time"

// gitOpTimeout bounds a git operation as the window waits on it: the
// daemon's own bound and a little more.
const gitOpTimeout = 150 * time.Second
