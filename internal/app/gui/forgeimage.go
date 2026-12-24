package gui

import (
	"context"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/mako/internal/app/gui/mdview"
	"github.com/ironpark/mako/internal/plugin/registry"
)

// Forge descriptions and comments are untrusted. Use the public HTTPS
// fetcher so neither a URL nor a redirect can reach a local service.
var forgeImages = registry.NewFetcher(false)

type forgePage struct {
	pluginPage
	fetcher *registry.Fetcher
}

func (p forgePage) Image(dest string) *ggui.StateValue[mdview.Image] {
	dest, _, _ = strings.Cut(dest, "#")
	if p.m == nil || p.m.post == nil || registry.CheckURL(dest, p.fetcher.Loopback()) != nil {
		return nil
	}
	opts := p.m.svgDrawOptions()
	return p.m.cachedImage("forge\x00"+svgThemeKey(opts)+"\x00"+dest, func(done func(decodedImage, error)) {
		go func() {
			data, err := p.fetcher.Get(context.Background(), dest, webImageLimit, 20*time.Second)
			var d decodedImage
			if err == nil {
				d, err = decodeImage(data, ggui.Sz(pageImageMax, pageImageMax), isSVG(dest) || looksLikeSVG(data), opts)
				d = shrinkImage(d, ggui.Sz(pageImageMax, pageImageMax))
			}
			p.m.post(func() { done(d, err) })
		}()
	})
}

func (forgePage) ExpandInlineImages() bool { return true }
