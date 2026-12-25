//go:build !darwin || ios

package gui

func watchPageSwipe(*model, *pageSwipe) func() { return func() {} }
