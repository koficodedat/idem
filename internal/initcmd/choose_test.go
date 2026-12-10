package initcmd

import (
	"errors"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
)

// fake finds its profile by a root file, like the real ones.
type fake struct{ name, marker string }

func (f fake) Name() string { return f.name }
func (f fake) Detect(root fs.FS) (Match, error) {
	m := Match{Markers: []string{f.marker}}
	if _, err := fs.Stat(root, f.marker); err == nil {
		m.Found, m.Evidence = true, m.Markers
	}
	return m, nil
}
func (fake) Plan(fs.FS, Context) (*Plan, error)              { return nil, errors.New("not used") }
func (fake) CheckDockerfile(fs.FS, []byte) ([]string, error) { return nil, nil }

type broken struct{ fake }

func (broken) Detect(fs.FS) (Match, error) { return Match{}, errors.New("go.mod is unreadable") }

var (
	fakeA    = fake{"alpha", "alpha.lock"}
	fakeB    = fake{"beta", "beta.mod"}
	fakeList = []Profile{fakeA, fakeB, generic{}}
)

func tree(files ...string) fs.FS {
	m := fstest.MapFS{}
	for _, f := range files {
		m[f] = &fstest.MapFile{}
	}
	return m
}

func TestChooseOneMatchIsUsedWithItsReason(t *testing.T) {
	p, why, err := Choose(fakeList, tree("beta.mod", "README.md"), "", nil)
	if err != nil || p.Name() != "beta" || why != "found beta.mod" {
		t.Errorf("got %v, %q, %v", p, why, err)
	}
}

func TestChooseNoMatchIsGeneric(t *testing.T) {
	p, why, err := Choose(fakeList, tree("README.md"), "", nil)
	if err != nil || p.Name() != "generic" || !strings.Contains(why, "no known language") {
		t.Errorf("got %v, %q, %v", p, why, err)
	}
}

func TestChooseSeveralMatchesAsksOnATerminal(t *testing.T) {
	var offered []Candidate
	ask := func(c []Candidate) (Profile, error) { offered = c; return c[1].Profile, nil }
	p, why, err := Choose(fakeList, tree("alpha.lock", "beta.mod"), "", ask)
	if err != nil || p.Name() != "beta" {
		t.Fatalf("got %v, %v", p, err)
	}
	if len(offered) != 2 || offered[0].Profile.Name() != "alpha" || offered[1].Evidence[0] != "beta.mod" {
		t.Errorf("offered %+v, want both in registry order with their evidence", offered)
	}
	if !strings.Contains(why, "alpha.lock") || !strings.Contains(why, "beta.mod") {
		t.Errorf("reason %q", why)
	}
}

func TestChooseSeveralMatchesRefusesWithoutATerminal(t *testing.T) {
	_, _, err := Choose(fakeList, tree("alpha.lock", "beta.mod"), "", nil)
	if err == nil {
		t.Fatal("guessed among several matches")
	}
	for _, want := range []string{"alpha.lock", "beta.mod", "`idem init --profile alpha`", "`idem init --profile beta`"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
}

func TestChooseAskErrorIsReturned(t *testing.T) {
	want := errors.New("no profile chosen")
	_, _, err := Choose(fakeList, tree("alpha.lock", "beta.mod"), "", func([]Candidate) (Profile, error) { return nil, want })
	if !errors.Is(err, want) {
		t.Errorf("err %v", err)
	}
}

func TestChooseProfileFlagSkipsDetection(t *testing.T) {
	// Both markers are there and nothing asks: --profile decides.
	p, why, err := Choose(fakeList, tree("alpha.lock", "beta.mod"), "alpha", nil)
	if err != nil || p.Name() != "alpha" || why != "--profile" {
		t.Errorf("got %v, %q, %v", p, why, err)
	}
}

func TestChooseProfileFlagStillNeedsItsMarker(t *testing.T) {
	_, _, err := Choose(fakeList, tree("README.md"), "alpha", nil)
	if err == nil || !strings.Contains(err.Error(), "--profile alpha") || !strings.Contains(err.Error(), "alpha.lock") {
		t.Errorf("err %v", err)
	}
	// generic always works.
	if p, _, err := Choose(fakeList, tree("alpha.lock"), "generic", nil); err != nil || p.Name() != "generic" {
		t.Errorf("--profile generic: %v, %v", p, err)
	}
}

func TestChooseUnknownProfileNamesTheKnownOnes(t *testing.T) {
	_, _, err := Choose(fakeList, tree(), "nosuch", nil)
	if err == nil || !strings.Contains(err.Error(), `"nosuch"`) || !strings.Contains(err.Error(), "alpha, beta, generic") {
		t.Errorf("err %v", err)
	}
}

// A marker that is there but unusable is an error, never a quiet fall back to generic.
func TestChooseDetectErrorIsNotDemotedToGeneric(t *testing.T) {
	_, _, err := Choose([]Profile{broken{fakeA}, generic{}}, tree(), "", nil)
	if err == nil || !strings.Contains(err.Error(), "unreadable") {
		t.Errorf("err %v", err)
	}
}

func TestRealProfilesDetectTheirMarkers(t *testing.T) {
	p, why, err := Choose(Profiles, tree("pnpm-lock.yaml", "package.json"), "", nil)
	if err != nil || p.Name() != "pnpm" || why != "found pnpm-lock.yaml" {
		t.Errorf("pnpm repo: %v, %q, %v", p, why, err)
	}
	if p, _, err := Choose(Profiles, tree("main.c"), "", nil); err != nil || p.Name() != "generic" {
		t.Errorf("unknown repo: %v, %v", p, err)
	}
	if _, _, err := Choose(Profiles, tree("main.c"), "pnpm", nil); err == nil || !strings.Contains(err.Error(), "pnpm-lock.yaml") {
		t.Errorf("--profile pnpm without a lockfile: %v", err)
	}
}
