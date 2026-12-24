package daemon

import (
	"os"
	"path/filepath"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/sys/makoenv"
)

// cleanLegacyInstalls removes what earlier releases installed in the agents'
// homes and nothing uses any more. The user's own home belongs to the daemon
// of the default configuration directory, and the isolated homes to the one
// MAKO_HOME names: a daemon of any other directory, such as a test's,
// touches neither.
func (d *Daemon) cleanLegacyInstalls() {
	dir, err := d.configDir()
	if err != nil {
		return
	}
	is := func(own func() (string, error)) bool {
		want, err := own()
		return err == nil && filepath.Clean(dir) == filepath.Clean(want)
	}
	users, isolated := is(makoenv.DefaultDir), is(makoenv.Dir)
	for _, drv := range agentreg.All() {
		cleaner, ok := drv.(agent.LegacyCleaner)
		if !ok {
			continue
		}
		name := drv.Info().Name
		var homes []string
		if home, err := os.UserHomeDir(); users && err == nil {
			homes = append(homes, home)
		}
		if home, err := agentspec.IsolatedHomeDir(name); isolated && err == nil {
			homes = append(homes, home)
		}
		for _, home := range homes {
			if err := cleaner.CleanLegacy(home); err != nil {
				d.log.Warn("an earlier release's files were not removed", "agent", name, "home", home, "err", err)
			}
		}
	}
}
