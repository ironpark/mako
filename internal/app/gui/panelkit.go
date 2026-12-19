package gui

import (
	"image/color"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/uikit"
)

// Shared panel list primitives delegated to internal/app/gui/uikit so native
// panels and blockview renderers stay visually identical.

func pill(label string, c color.Color) ggui.Widget { return uikit.Pill(label, c) }

func chip(text string) ggui.Widget { return uikit.Chip(text) }

func emptyNote(glyph, text string) ggui.Widget { return uikit.EmptyNote(glyph, text) }
