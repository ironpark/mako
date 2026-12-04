package plugin

import pluginmanifest "github.com/ironpark/mako/internal/plugin/manifest"

// APIVersion is the Host API version this build carries out; a manifest's
// api must be it.
const APIVersion = pluginmanifest.APIVersion

// ManifestName is a plugin folder's manifest.
const ManifestName = pluginmanifest.ManifestName

// maxManifest bounds a manifest's size, read before it is parsed.
const maxManifest = pluginmanifest.MaxManifest

const maxTitle = pluginmanifest.MaxTitle

// Manifest is a plugin's plugin.toml, checked.
type Manifest = pluginmanifest.Manifest
type LegacyAPIError = pluginmanifest.LegacyAPIError

// ToolDecl is an MCP tool a manifest contributes to running agents.
type ToolDecl = pluginmanifest.ToolDecl

// ToolParamDecl is one parameter of a contributed MCP tool.
type ToolParamDecl = pluginmanifest.ToolParamDecl

// Block chrome hints declared on [[contributes.block]].
const (
	BlockChromeAuto    = pluginmanifest.BlockChromeAuto
	BlockChromeToolbar = pluginmanifest.BlockChromeToolbar
)

// BlockDecl is a block a manifest contributes.
type BlockDecl = pluginmanifest.BlockDecl

// CommandDecl is a command a manifest contributes. A hidden one, of a
// bundled plugin, is run by the window alone, never listed in its palette.
type CommandDecl = pluginmanifest.CommandDecl

// SettingDecl is a setting a manifest declares. Default is a string, a
// bool or a float64, as Type takes; nil for none.
type SettingDecl = pluginmanifest.SettingDecl

// The types of setting.
const (
	SettingString  = pluginmanifest.SettingString
	SettingSecret  = pluginmanifest.SettingSecret
	SettingBoolean = pluginmanifest.SettingBoolean
	SettingNumber  = pluginmanifest.SettingNumber
	SettingSelect  = pluginmanifest.SettingSelect
)

// ParseManifest reads and checks a manifest strictly: a key it does not
// know, a value of the wrong type, or anything out of its grammar or
// bounds is refused, saying what.
func ParseManifest(data []byte) (*Manifest, error) {
	return pluginmanifest.ParseManifest(data)
}

func parseManifest(data []byte, bundled bool) (*Manifest, error) {
	if bundled {
		return pluginmanifest.ParseBundled(data)
	}
	return pluginmanifest.ParseManifest(data)
}

func checkText(what, s string, max int, required bool) error {
	return pluginmanifest.CheckText(what, s, max, required)
}
