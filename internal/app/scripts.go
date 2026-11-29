package app

import (
	"fmt"
	"os"
	"path/filepath"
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
  echo "idem: not installed: brew install koficodedat/tap/idem (or git push --no-verify to skip the gates)" >&2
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

// InstallHooks writes the scripts into dir (relative to the checkout) and points core.hooksPath at it.
func (a *App) InstallHooks(dir string) ([]string, error) {
	var written []string
	full := filepath.Join(a.Repo.Dir, dir)
	if err := os.MkdirAll(full, 0o755); err != nil {
		return nil, err
	}
	for name, body := range HookScripts {
		p := filepath.Join(full, name)
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			return nil, err
		}
		if err := os.Chmod(p, 0o755); err != nil {
			return nil, err
		}
		written = append(written, filepath.Join(dir, name))
	}
	if _, err := a.Repo.Run("config", "core.hooksPath", dir); err != nil {
		return nil, fmt.Errorf("setting core.hooksPath: %w", err)
	}
	return written, nil
}
