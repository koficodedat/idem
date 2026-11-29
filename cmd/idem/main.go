// Command idem: same commit, same result, on any machine.
package main

import (
	"os"

	"github.com/koficodedat/idem/internal/cli"
)

func main() {
	os.Exit(cli.Execute(os.Args[1:], os.Stdout, os.Stderr))
}
