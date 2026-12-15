package blockview

import (
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/skin"
)

// MissingOffer describes one installable store listing for a missing plugin block.
type MissingOffer struct {
	PluginID    string
	Version     string
	Registry    string
	Fingerprint string
	Busy        func() bool
	Install     func()
}

// MissingPluginCard renders the placeholder card for a plugin block that is
// not installed on the current node, with up to three store install offers.
func MissingPluginCard(blockName string, offers []MissingOffer) ggui.Widget {
	rows := []ggui.Widget{
		icon("package").Size(22).Color(skin.ExtraMuted),
		widget.Text(T("Not installed on this node")).Size(13).Weight(ggui.WeightMedium),
		muted(widget.Text(blockName).Size(12).Font(ggui.DefaultMonoFont())),
	}
	for _, off := range offers {
		offer := off
		rows = append(rows, widget.Column(
			ggui.Reactive(func() ggui.Widget {
				if offer.Busy != nil && offer.Busy() {
					return ui.Spinner()
				}
				return ui.ButtonWith(
					widget.Row(icon("download").Size(14), widget.Text(T("Install on this node")).Size(13)).Gap(6).Align(widget.AlignCenter),
					func(ggui.UI) {
						if offer.Install != nil {
							offer.Install()
						}
					},
				).Secondary().Name(Tf("Install %s on this node", offer.PluginID))
			}),
			muted(widget.Text(Tf("%s %s from %s, key %s", offer.PluginID, offer.Version, offer.Registry, offer.Fingerprint)).Size(11.5)),
		).Gap(4).Align(widget.AlignCenter))
	}
	return widget.Box(widget.Center(widget.Column(rows...).Gap(8).Align(widget.AlignCenter))).Pad(12).Fill(skin.Surface0)
}
