//go:build !darwin || ios

package gui

func watchImagePinch(*model, *imageCanvas) func() { return func() {} }
