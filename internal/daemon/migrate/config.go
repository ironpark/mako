package migrate

import (
	"os"
	"path/filepath"
	"strings"
)

func agentConfigEntries(name string) []string {
	switch name {
	case "claude":
		return []string{
			"settings.json",
			"settings.local.json",
			".credentials.json",
			"CLAUDE.md",
			"commands",
			"agents",
			"skills",
			filepath.Join("cache", "model-catalog"),
		}
	case "codex":
		return []string{
			"config.toml",
			"auth.json",
			"AGENTS.md",
			"rules",
			"models_cache.json",
		}
	case "agy":
		return []string{"settings.json"}
	default:
		return nil
	}
}

// HasAgentConfig reports whether fromDir contains any known configuration
// files for the given agent.
func HasAgentConfig(name, fromDir string) bool {
	if fromDir == "" {
		return false
	}
	for _, rel := range agentConfigEntries(name) {
		if _, err := os.Stat(filepath.Join(fromDir, rel)); err == nil {
			return true
		}
	}
	if name == "agy" {
		if _, err := os.Stat(filepath.Join(filepath.Dir(fromDir), "config", "hooks.json")); err == nil {
			return true
		}
		entries, err := os.ReadDir(fromDir)
		if err == nil {
			for _, e := range entries {
				if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
					return true
				}
			}
		}
		return false
	}
	if len(agentConfigEntries(name)) == 0 {
		entries, err := os.ReadDir(fromDir)
		if err == nil {
			for _, e := range entries {
				if !e.IsDir() && isConfigExt(e.Name()) {
					return true
				}
			}
		}
	}
	return false
}

func isConfigExt(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	return ext == ".json" || ext == ".toml" || ext == ".yaml" || ext == ".yml" || ext == ".md"
}

func copyAgentConfig(j *journal, name, fromDir, toDir string) (bool, error) {
	if fromDir == "" || filepath.Clean(fromDir) == filepath.Clean(toDir) {
		return false, nil
	}
	copied := false
	entries := agentConfigEntries(name)
	for _, rel := range entries {
		ok, err := copyPathIfMissing(j, filepath.Join(fromDir, rel), filepath.Join(toDir, rel))
		if err != nil {
			return copied, err
		}
		if ok {
			copied = true
		}
	}
	if name == "agy" {
		if dirEntries, err := os.ReadDir(fromDir); err == nil {
			for _, e := range dirEntries {
				if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
					ok, err := copyPathIfMissing(j, filepath.Join(fromDir, e.Name()), filepath.Join(toDir, e.Name()))
					if err != nil {
						return copied, err
					}
					if ok {
						copied = true
					}
				}
			}
		}
		srcHooks := filepath.Join(filepath.Dir(fromDir), "config", "hooks.json")
		dstHooks := filepath.Join(filepath.Dir(toDir), "config", "hooks.json")
		ok, err := copyPathIfMissing(j, srcHooks, dstHooks)
		if err != nil {
			return copied, err
		}
		if ok {
			copied = true
		}
		return copied, nil
	}
	if len(entries) == 0 {
		if dirEntries, err := os.ReadDir(fromDir); err == nil {
			for _, e := range dirEntries {
				if !e.IsDir() && isConfigExt(e.Name()) {
					ok, err := copyPathIfMissing(j, filepath.Join(fromDir, e.Name()), filepath.Join(toDir, e.Name()))
					if err != nil {
						return copied, err
					}
					if ok {
						copied = true
					}
				}
			}
		}
	}
	return copied, nil
}
