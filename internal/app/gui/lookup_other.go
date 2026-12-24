//go:build !darwin || ios

package gui

func watchLookUp(*model, *lookUpArea) func() { return func() {} }
