// Package version holds the idem release version, set at build time with
// -ldflags "-X github.com/koficodedat/idem/internal/version.Version=<v>".
package version

// Version is the idem release version without a leading "v".
var Version = "0.0.0-dev"
