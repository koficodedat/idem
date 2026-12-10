package cli

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/paths"
)

var errPageOff = errors.New("the run page is not running (hub.yml: page: false, or its port was taken: see the hub's log)")

// pageLink is the address of a page of the run page, for a person to open: path is "/" or "/r/<run-id>". The hub says
// where its page is in hello (empty when it did not bind one), so this never reads hub.yml, which the running hub may
// have read differently. When the hub says the page asks for a token the link carries it (?t=...), read from the state
// directory, where only the owner can read it. A status posted before the hub last started keeps the address it was
// posted with (the outbox stores it), so an old status can point at a port this hub no longer holds.
func pageLink(h api.Hello, path string) (string, error) {
	if h.PageURL == "" {
		return "", errPageOff
	}
	link := h.PageURL + path
	if !h.PageToken {
		return link, nil
	}
	dir, err := paths.StateDir()
	if err != nil {
		return "", err
	}
	b, err := os.ReadFile(paths.PageToken(dir))
	if err != nil {
		return "", fmt.Errorf("the page asks for a token, but %s cannot be read: %w", paths.PageToken(dir), err)
	}
	return link + "?t=" + strings.TrimSpace(string(b)), nil
}
