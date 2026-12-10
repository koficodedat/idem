package imageinputs

import (
	"os"
	"testing"

	"github.com/koficodedat/idem/internal/config"
)

// These hashes were produced by the code before `idem init` got language profiles, on the trees in
// testdata/golden. An image is rebuilt when its inputs hash changes, so a change here rebuilds the gate image of
// every repo that uses these input kinds. Never update a value to make a test pass; find what changed the hash.
func TestGoldenHashes(t *testing.T) {
	for _, tc := range []struct {
		dir  string
		in   config.Inputs
		want string
	}{
		{"pnpm-playwright", config.Inputs{
			Files:            []string{".idem/Dockerfile", ".nvmrc"},
			PackageJSON:      []string{"packageManager"},
			LockfilePackages: []string{"@playwright/test"},
		}, "sha256:4d7641e013b77fa3ac3460a5e0e6e10ae220bf3fd65ea4f186baa967c57cf3f6"},
		{"pnpm-plain", config.Inputs{
			Files:       []string{".idem/Dockerfile", ".nvmrc"},
			PackageJSON: []string{"packageManager"},
		}, "sha256:66d1fd95c762e9154d1879297a61da3c91d639b3ae1a01d96825255b80c0f1dd"},
		{"package-json-fields", config.Inputs{
			Files:       []string{".nvmrc"},
			PackageJSON: []string{"version", "pnpm", "packageManager", "nothing", "text", "list", "flag", "engines", "big"},
		}, "sha256:9adba2fc79ab05d3faf0982c50713a4a7f897ea022af4c28e1fcab27bf9fa070"},
		{"multidoc-peer", config.Inputs{
			Files:            []string{".nvmrc"},
			LockfilePackages: []string{"pnpm", "vite", "@playwright/test", "solid-js", "fsevents"},
		}, "sha256:f871122211d4827878e1236b42a1dfd9a71d02f12e503d2442acece57d36ab1f"},
	} {
		t.Run(tc.dir, func(t *testing.T) {
			got, err := Hash(os.DirFS("testdata/golden/"+tc.dir), tc.in)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("hash = %s, want %s", got, tc.want)
			}
		})
	}
}
