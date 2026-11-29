package imageinputs

import (
	"os"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/koficodedat/idem/internal/config"
)

func lockfile(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/pnpm-lock.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func tree(t *testing.T) fstest.MapFS {
	return fstest.MapFS{
		".idem/Dockerfile": {Data: []byte("FROM node:24\n")},
		".nvmrc":           {Data: []byte("24.19.0\n")},
		"package.json":     {Data: []byte(`{"name":"x","packageManager":"pnpm@12.18.0","scripts":{"a":"b"}}`)},
		Lockfile:           {Data: lockfile(t)},
	}
}

var inputs = config.Inputs{
	Files:            []string{".idem/Dockerfile", ".nvmrc"},
	PackageJSON:      []string{"packageManager"},
	LockfilePackages: []string{"@playwright/test"},
}

func mustHash(t *testing.T, fsys fstest.MapFS, in config.Inputs) string {
	t.Helper()
	h, err := Hash(fsys, in)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(h, "sha256:") || len(h) != 71 {
		t.Fatalf("bad hash %q", h)
	}
	return h
}

func TestHashStableAndSensitive(t *testing.T) {
	base := mustHash(t, tree(t), inputs)
	if again := mustHash(t, tree(t), inputs); again != base {
		t.Fatal("same inputs, different hash")
	}

	changed := tree(t)
	changed[".nvmrc"] = &fstest.MapFile{Data: []byte("24.20.0\n")}
	if mustHash(t, changed, inputs) == base {
		t.Error(".nvmrc change did not change the hash")
	}

	pm := tree(t)
	pm["package.json"] = &fstest.MapFile{Data: []byte(`{"name":"x","packageManager":"pnpm@12.19.0"}`)}
	if mustHash(t, pm, inputs) == base {
		t.Error("packageManager change did not change the hash")
	}

	reformatted := tree(t)
	reformatted["package.json"] = &fstest.MapFile{Data: []byte("{\n  \"packageManager\": \"pnpm@12.18.0\",\n  \"name\": \"y\",\n  \"scripts\": {}\n}\n")}
	if mustHash(t, reformatted, inputs) != base {
		t.Error("unrelated package.json change or formatting changed the hash")
	}

	unrelated := tree(t)
	unrelated[Lockfile] = &fstest.MapFile{Data: []byte(strings.Replace(string(lockfile(t)), "version: 8.3.8", "version: 8.4.0", 1))}
	if mustHash(t, unrelated, inputs) != base {
		t.Error("an unrelated lockfile package changed the hash")
	}

	pw := tree(t)
	pw[Lockfile] = &fstest.MapFile{Data: []byte(strings.Replace(string(lockfile(t)), "version: 1.65.1", "version: 1.66.0", 1))}
	if mustHash(t, pw, inputs) == base {
		t.Error("a Playwright bump did not change the hash")
	}

	reordered := inputs
	reordered.Files = []string{".nvmrc", ".idem/Dockerfile"}
	if mustHash(t, tree(t), reordered) != base {
		t.Error("input order changed the hash")
	}
}

func TestHashErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		fsys fstest.MapFS
		in   config.Inputs
		want string
	}{
		"missing file":         {tree(t), config.Inputs{Files: []string{"nope"}}, "nope"},
		"missing field":        {tree(t), config.Inputs{PackageJSON: []string{"engines"}}, `no "engines"`},
		"not a root dep":       {tree(t), config.Inputs{LockfilePackages: []string{"left-pad"}}, "not a root dependency"},
		"no inputs":            {tree(t), config.Inputs{}, "no inputs declared"},
		"no lockfile":          {fstest.MapFS{}, config.Inputs{LockfilePackages: []string{"x"}}, Lockfile},
		"invalid package.json": {fstest.MapFS{"package.json": {Data: []byte("{")}}, config.Inputs{PackageJSON: []string{"x"}}, "package.json"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Hash(tc.fsys, tc.in)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestRootVersion(t *testing.T) {
	for name, want := range map[string]string{"@playwright/test": "1.65.1", "vite": "8.3.8", "pnpm": "12.18.0", "solid-js": "1.9.19"} {
		got, err := RootVersion(lockfile(t), name)
		if err != nil || got != want {
			t.Errorf("RootVersion(%s) = %q, %v; want %q", name, got, err, want)
		}
	}
}

func TestHashKeepsLargeNumbersExact(t *testing.T) {
	in := config.Inputs{PackageJSON: []string{"build"}}
	a := mustHash(t, fstest.MapFS{"package.json": {Data: []byte(`{"build":9007199254740992}`)}}, in)
	b := mustHash(t, fstest.MapFS{"package.json": {Data: []byte(`{"build":9007199254740993}`)}}, in)
	if a == b {
		t.Error("two different large numbers hashed the same")
	}
}

func TestSymlinkedInputRefusedOnDisk(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(dir+"/.node-version", []byte("24\n"), 0o644)
	os.Symlink(".node-version", dir+"/.nvmrc")
	if _, err := Hash(os.DirFS(dir), config.Inputs{Files: []string{".nvmrc"}}); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Errorf("err = %v", err)
	}
}
