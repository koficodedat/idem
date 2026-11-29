package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// HookScripts are the git hooks idem installs (committed under .githooks/). Plain POSIX sh. They keep git working
// when idem is missing: pre-push refuses with the install command (pushing untested code is what the gate
// prevents; --no-verify stays the explicit escape), reference-transaction exits 0 silently. Variables git exports
// to hooks that point at a repository are unset, so idem always acts on the checkout it runs in.
var HookScripts = map[string]string{
	"pre-push": `#!/bin/sh
# idem: run the gates before a push leaves this machine. https://github.com/koficodedat/idem
unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_COMMON_DIR GIT_OBJECT_DIRECTORY GIT_PREFIX
if ! command -v idem >/dev/null 2>&1; then
  echo "idem: not installed: brew install koficodedat/tap/idem (git push --no-verify skips the gates: only with the repo owner's OK)" >&2
  exit 2
fi
exec idem hook pre-push "$@"
`,
	"reference-transaction": `#!/bin/sh
# idem: post the idem status once a pushed commit reaches the remote. Never fails git.
[ "$1" = committed ] || exit 0
input=$(cat)
case "$input" in *" refs/remotes/"*) ;; *) exit 0 ;; esac
command -v idem >/dev/null 2>&1 || exit 0
# Start idem only for a remote ref that moved to a commit this machine has run (fetches stay fast).
common=$(git rev-parse --path-format=absolute --git-common-dir 2>/dev/null) || exit 0
want=no
while read -r _old new ref; do
  case "$ref" in refs/remotes/*) [ -d "$common/idem/runs/$new" ] && want=yes ;; esac
done <<IDEM_REFS
$input
IDEM_REFS
[ "$want" = yes ] || exit 0
unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_COMMON_DIR GIT_OBJECT_DIRECTORY GIT_PREFIX
printf '%s\n' "$input" | idem hook reference-transaction committed >&2 || true
exit 0
`,
}

// hookMark identifies a hook idem wrote; others are the developer's and never overwritten without force.
const hookMark = "# idem: "

// ErrCustomHook: a hook with that name exists and isn't idem's.
var ErrCustomHook = errors.New("a hook idem didn't write already exists")

// InstallHooks writes the scripts into dir (relative to the checkout) and points core.hooksPath at it. Existing
// idem hooks are replaced; another hook is refused unless force (then the developer merges it by hand).
func (a *App) InstallHooks(dir string, force bool) ([]string, error) {
	if dir == "" || filepath.IsAbs(dir) || strings.HasPrefix(filepath.Clean(dir), "..") {
		return nil, fmt.Errorf("hooks directory %q must be relative to the checkout and inside it", dir)
	}
	var written []string
	root, err := os.OpenRoot(a.Repo.Dir) // writes stay inside the checkout, whatever symlinks it holds
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err := root.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	for name := range HookScripts { // check both before writing either
		b, err := root.ReadFile(filepath.Join(dir, name))
		if err == nil && !strings.Contains(string(b), hookMark) && !force {
			return nil, fmt.Errorf("%w: %s (merge it with idem's or pass --force)", ErrCustomHook, filepath.Join(dir, name))
		}
	}
	for name, body := range HookScripts {
		p := filepath.Join(dir, name)
		if err := root.WriteFile(p, []byte(body), 0o755); err != nil {
			return nil, err
		}
		if err := root.Chmod(p, 0o755); err != nil {
			return nil, err
		}
		written = append(written, p)
	}
	if _, err := a.Repo.Run("config", "core.hooksPath", dir); err != nil {
		return nil, fmt.Errorf("setting core.hooksPath: %w", err)
	}
	return written, nil
}
