//go:build !darwin || ios

package gui

import (
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"
)

func watchLookUps(*model) func() { return func() {} }

// lookUpWords is area as it is: only macOS looks words up.
func lookUpWords(_ *model, area *widget.SelectionAreaWidget) ggui.Widget { return area }
