//go:build !darwin || ios

package gui

import "errors"

// nativeImageCopy is whether writeNativeImage can copy.
const nativeImageCopy = false

func writeNativeImage([]byte) error { return errors.ErrUnsupported }
