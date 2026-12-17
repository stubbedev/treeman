// Package version exposes the binary's identity: its version string
// and its one-line tagline. Production builds inject the version via
// `-ldflags="-X
// github.com/stubbedev/treeman/internal/version.Version=vX.Y.Z"` at
// release time (see justfile's release-{patch,minor,major} recipes).
// Dev builds get the placeholder below.
package version

// Version is the semantic version of this binary. Replaced at link
// time by the release recipes. Dev builds keep the placeholder.
var Version = "0.0.0-dev"

// Tagline is the one-line description of treeman that the root
// command's help prints.
const Tagline = "git worktree manager: navigation, per-worktree databases, on-demand services, hooks and git workflows"
