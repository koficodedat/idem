package postdeploy

import (
	"maps"
	"testing"
)

func TestExpand(t *testing.T) {
	v := Vars{URL: "https://example.dev", Sha: "9a0b1c2d3e4f5a6b7c8d", PR: 12}
	cases := []struct {
		in, want string
		wantErr  bool
	}{
		{in: "{url}/x", want: "https://example.dev/x"},
		{in: "{sha}", want: "9a0b1c2d3e4f5a6b7c8d"},
		{in: "{sha7}", want: "9a0b1c2"},
		{in: "pr-{pr}", want: "pr-12"},
		{in: "{url} {sha7} {sha7}", want: "https://example.dev 9a0b1c2 9a0b1c2"},
		{in: "no braces", want: "no braces"},
		{in: "{nope}", wantErr: true},
	}
	for _, c := range cases {
		got, err := Expand(c.in, v)
		if (err != nil) != c.wantErr || got != c.want {
			t.Errorf("Expand(%q) = %q, %v; want %q, err=%v", c.in, got, err, c.want, c.wantErr)
		}
	}
}

func TestExpandPRZeroIsError(t *testing.T) {
	if _, err := Expand("{pr}", Vars{Sha: "9a0b1c2d"}); err == nil {
		t.Fatal("want an error for {pr} with PR == 0")
	}
}

func TestExpandShortSha(t *testing.T) {
	got, err := Expand("{sha7}", Vars{Sha: "abc"})
	if err != nil || got != "abc" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestExpandEnv(t *testing.T) {
	v := Vars{URL: "https://example.dev", Sha: "9a0b1c2d3e", PR: 3}
	in := map[string]string{"A": "{url}", "B": "plain"}
	got, err := ExpandEnv(in, v)
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(got, map[string]string{"A": "https://example.dev", "B": "plain"}) {
		t.Fatalf("got %v", got)
	}
	if in["A"] != "{url}" {
		t.Fatal("input map was changed")
	}
	if _, err := ExpandEnv(map[string]string{"A": "{nope}"}, v); err == nil {
		t.Fatal("want an error")
	}
}
