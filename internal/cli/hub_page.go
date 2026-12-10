package cli

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/koficodedat/idem/internal/hub/config"
	"github.com/koficodedat/idem/internal/hub/paths"
)

var errPageOff = errors.New("the run page is off (hub.yml: page: false)")

// pageLink is the address of a page of the run page, for a person to open: path is "/" or "/r/<run-id>". With
// hub.yml's page-token it carries the token from the state directory (?t=...), which only the owner can read. It
// reads hub.yml and the token file, not the hub, so it answers when the hub is down.
func pageLink(path string) (string, error) {
	cfg, err := config.LoadDefault()
	if err != nil {
		return "", err
	}
	if !cfg.Page {
		return "", errPageOff
	}
	link := fmt.Sprintf("http://127.0.0.1:%d%s", cfg.PagePort, path)
	if !cfg.PageToken {
		return link, nil
	}
	dir, err := paths.StateDir()
	if err != nil {
		return "", err
	}
	b, err := os.ReadFile(paths.PageToken(dir))
	if err != nil {
		return "", fmt.Errorf("hub.yml asks for a page token, but %s cannot be read (is the hub running with it?): %w", paths.PageToken(dir), err)
	}
	return link + "?t=" + strings.TrimSpace(string(b)), nil
}
