package config

import (
	"maps"
	"slices"
)

// StoreIDs returns the ids of the declared stores sorted lexically:
// the one order every walk over the stores uses, so prepare fan-out,
// teardown, events and positional `{db:<index>}` tokens agree.
func (c *Config) StoreIDs() []string {
	return slices.Sorted(maps.Keys(c.Stores))
}

// ForMain returns a copy of the config as the main worktree sees it:
// every store that sets Main is named Main. Nothing else changes, and
// the receiver's Stores map is left untouched, because resolved
// configs share it with every other reader of the cache.
func (c Config) ForMain() Config {
	stores := make(map[string]StoreConfig, len(c.Stores))
	for id, s := range c.Stores {
		if s.Main != "" {
			s.Name = s.Main
		}
		stores[id] = s
	}
	c.Stores = stores
	return c
}

// HasPerBranchStore reports whether any store is `per: branch`.
func (c *Config) HasPerBranchStore() bool {
	for _, s := range c.Stores {
		if s.Per == PerBranch {
			return true
		}
	}
	return false
}
