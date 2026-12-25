package spec

import (
	"encoding/base64"
	"strings"
)

// MaxAvatarPicture bounds an encoded Avatar.Picture. A configuration is read,
// merged and synced whole, so the pictures in it stay small.
const MaxAvatarPicture = 64 << 10

// Avatar is what an agent's or a profile's sessions are shown with: a bot in
// a colour, or a picture. The zero Avatar is none of its own: a profile then
// takes its agent's, and an agent what the front-end draws for it.
type Avatar struct {
	// Bot is the ID of a built-in bot; "" leaves the shape to the front-end.
	Bot string `json:"bot,omitempty"`
	// Color is the bot's body colour as #rrggbb; "" is the bot's own.
	Color string `json:"color,omitempty"`
	// Picture is a small PNG or JPEG in standard base64, shown in place of
	// a bot.
	Picture string `json:"picture,omitempty"`
}

// IsZero reports whether v is none of its own.
func (v Avatar) IsZero() bool { return v == Avatar{} }

// Normalized is v with what cannot be shown dropped: a colour that is not
// #rrggbb, a picture that is too large or not base64, and the bot behind a
// picture. A bot it does not know is kept, as a newer mako may have it.
func (v Avatar) Normalized() Avatar {
	if pic := strings.TrimSpace(v.Picture); pic != "" && len(pic) <= MaxAvatarPicture {
		if _, err := base64.StdEncoding.DecodeString(pic); err == nil {
			return Avatar{Picture: pic}
		}
	}
	out := Avatar{Bot: strings.ToLower(strings.TrimSpace(v.Bot))}
	if c := strings.ToLower(strings.TrimSpace(v.Color)); isHexColor(c) {
		out.Color = c
	}
	return out
}

// isHexColor reports whether s is a colour as #rrggbb, in lower case.
func isHexColor(s string) bool {
	return len(s) == 7 && s[0] == '#' && strings.Trim(s[1:], "0123456789abcdef") == ""
}

// EffectiveAvatar is what p's sessions are shown with: p's own avatar when it
// has one, else a's.
func (p Profile) EffectiveAvatar(a Agent) Avatar {
	if own := p.Avatar.Normalized(); !own.IsZero() {
		return own
	}
	return a.Avatar.Normalized()
}
