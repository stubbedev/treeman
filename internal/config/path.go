package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
)

var invocationConfigPath atomic.Pointer[string]

func ConfigureGlobalPath(path string) (func(), error) {
	if path == "" {
		path = os.Getenv("TREEMAN_CONFIG")
	}
	if path != "" {
		absolute, err := filepath.Abs(path)
		if err != nil {
			return nil, fmt.Errorf("config path %q: %w", path, err)
		}
		path = absolute
	}
	previous := invocationConfigPath.Swap(&path)
	restore := func() { invocationConfigPath.Store(previous) }
	if path != "" {
		if _, err := LoadGlobal(); err != nil {
			restore()
			return nil, err
		}
	}
	return restore, nil
}

func explicitGlobalConfigPath() string {
	if path := invocationConfigPath.Load(); path != nil {
		return *path
	}
	return os.Getenv("TREEMAN_CONFIG")
}

func defaultGlobalConfigPath() (string, bool) {
	xdg := os.Getenv("XDG_CONFIG_HOME")
	if xdg == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", false
		}
		xdg = filepath.Join(home, ".config")
	}
	return filepath.Join(xdg, "treeman", "config.yaml"), true
}

// GlobalConfigPath is the exported accessor for the user-global config
// location, honouring an explicit invocation override and otherwise
// falling back to `$XDG_CONFIG_HOME/treeman/config.yaml`. Returns
// ok=false only when the home dir can't be resolved. Used by `config
// init --global` to know where to scaffold and by the daemon's config
// reloader to watch the directory the global config actually lives in.
func GlobalConfigPath() (string, bool) {
	if path := explicitGlobalConfigPath(); path != "" {
		return path, true
	}
	return defaultGlobalConfigPath()
}
