package imageinputs

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"

	"gopkg.in/yaml.v3"
)

type lockDep struct {
	Version string `yaml:"version"`
}

// lockImporter decodes only the dependency groups; other importer fields (publishDirectory, linkDirectory, …)
// are left alone, whatever their type.
type lockImporter struct {
	Dependencies               map[string]lockDep `yaml:"dependencies"`
	DevDependencies            map[string]lockDep `yaml:"devDependencies"`
	OptionalDependencies       map[string]lockDep `yaml:"optionalDependencies"`
	PackageManagerDependencies map[string]lockDep `yaml:"packageManagerDependencies"`
}

type lockDoc struct {
	Importers map[string]lockImporter `yaml:"importers"`
}

// RootVersion returns the version the root importer (".") resolves for a package, across every YAML document
// of a pnpm lockfile (pnpm 11+ puts the package-manager environment in a first document). The peer suffix
// ("1.2.3(peer@4)") is dropped.
func RootVersion(lockfile []byte, name string) (string, error) {
	dec := yaml.NewDecoder(bytes.NewReader(lockfile))
	found := ""
	for {
		var doc lockDoc
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("%s: %w", Lockfile, err)
		}
		root := doc.Importers["."]
		for _, group := range []map[string]lockDep{root.Dependencies, root.DevDependencies, root.OptionalDependencies, root.PackageManagerDependencies} {
			dep, ok := group[name]
			if !ok {
				continue
			}
			v, _, _ := strings.Cut(dep.Version, "(")
			if found != "" && found != v {
				return "", fmt.Errorf("%s: %s resolves to both %s and %s at the root", Lockfile, name, found, v)
			}
			found = v
		}
	}
	if found == "" {
		return "", fmt.Errorf("image.inputs.lockfile-packages: %s is not a root dependency in %s", name, Lockfile)
	}
	return found, nil
}
