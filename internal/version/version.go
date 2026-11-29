// Package version holds the idem release version, set at build time with
// -ldflags "-X github.com/koficodedat/idem/internal/version.Version=<v>".
package version

// Version is the idem release version without a leading "v".
var Version = "0.0.0-dev"

// ActionSha is the commit of this release's GitHub actions (setup, verify), for the workflows idem init writes.
// Set at release with -ldflags; development builds point at main.
var ActionSha = "main"
