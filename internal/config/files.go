package config

import (
	"slices"
	"strings"
)

// PatchRule is one file to patch, with its path attached. It is the
// sorted projection PatchRules returns for patchers, filters and hooks
// that walk the files with a non-empty set.
type PatchRule struct {
	File   string
	Mode   FileMode
	Format string
	Set    map[string]string
}

// LinkPaths returns the `files:` keys to symlink from the main worktree,
// sorted lexically.
func (c *Config) LinkPaths() []string {
	return c.pathsWithMode(FileLink)
}

// CopyPaths returns the `files:` keys to copy from the main worktree,
// including copy-then-patch rules, sorted lexically.
func (c *Config) CopyPaths() []string {
	return c.pathsWithMode(FileCopy)
}

func (c *Config) pathsWithMode(mode FileMode) []string {
	var out []string
	for path, rule := range c.Files {
		if rule.Mode == mode {
			out = append(out, path)
		}
	}
	slices.Sort(out)
	return out
}

// PatchRules returns every `files:` entry with a non-empty `set:` as a
// patch rule, sorted lexically by path.
func (c *Config) PatchRules() []PatchRule {
	var out []PatchRule
	for path, rule := range c.Files {
		if len(rule.Set) == 0 {
			continue
		}
		out = append(out, PatchRule{
			File:   path,
			Mode:   rule.Mode,
			Format: rule.Format,
			Set:    rule.Set,
		})
	}
	slices.SortFunc(out, func(a, b PatchRule) int { return strings.Compare(a.File, b.File) })
	return out
}

// HasGlobMeta reports whether `p` carries any glob meta-character we
// support — including `{` (brace alternation) and the second `*` of a
// `**` recursive segment. Kept in sync with the doublestar matcher
// used to expand it, so a pattern is never treated as a literal path
// when doublestar would have expanded it.
func HasGlobMeta(p string) bool {
	return strings.ContainsAny(p, "*?[{")
}
