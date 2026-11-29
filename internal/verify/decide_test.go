package verify

import (
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/github"
	"github.com/koficodedat/idem/internal/status"
)

// Ported from beta scripts/local-ci/decide.test.ts, plus the idem/1 rules.

var (
	sha   = strings.Repeat("c", 40)
	tree  = strings.Repeat("a", 40)
	other = strings.Repeat("b", 40)
	rules = Rules{Trusted: []string{"koficodedat"}, Platforms: []string{"linux/arm64", "linux/amd64"}, MinIdem: "0.1.0"}
	t0    = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
)

func ok(tr string) string {
	return status.Format(status.Attestation{OK: true, Tree: tr, Platform: "linux/arm64", Version: "0.1.0", Seconds: 90})
}

func st(id int64, state, desc, login string, at time.Time) github.Status {
	s := github.Status{ID: id, Context: status.Context, State: state, Description: desc, CreatedAt: at}
	s.Creator = &struct {
		Login string `json:"login"`
	}{login}
	return s
}

func decide(own []github.Status, opts ...func(*Input)) Verdict {
	in := Input{Sha: sha, Tree: tree, Rules: rules, Own: own}
	for _, o := range opts {
		o(&in)
	}
	return Decide(in)
}

func expect(t *testing.T, v Verdict, kind, contains string) {
	t.Helper()
	if v.Kind != kind || !strings.Contains(v.Message, contains) {
		t.Errorf("got %s %q, want %s containing %q", v.Kind, v.Message, kind, contains)
	}
}

func TestDecide(t *testing.T) {
	good := st(1, "success", ok(tree), "koficodedat", t0)
	expect(t, decide([]github.Status{good}), Pass, "attested")

	failLater := st(2, "failure", status.Format(status.Attestation{Tree: tree, Failed: []string{"audit"}}), "koficodedat", t0.Add(time.Minute))
	expect(t, decide([]github.Status{good, failLater}), Fail, "failed: audit")

	repaired := st(3, "success", ok(tree), "koficodedat", t0.Add(2*time.Minute))
	expect(t, decide([]github.Status{failLater, repaired}), Pass, "attested")

	sameTime := st(4, "failure", "idem/1 tree="+tree+" failed: e2e", "koficodedat", t0)
	expect(t, decide([]github.Status{good, sameTime}), Fail, "e2e") // same timestamp: higher id is newer

	expect(t, decide([]github.Status{st(1, "success", ok(tree), "mallory", t0)}), Fail, `"mallory"`)
	expect(t, decide([]github.Status{st(1, "success", ok(other), "koficodedat", t0)}), Fail, "tree mismatch")
	expect(t, decide([]github.Status{st(1, "success", "v1 tree="+tree+" 90s", "koficodedat", t0)}), Fail, "not idem/1")
	expect(t, decide([]github.Status{st(1, "success", "idem/1 tree="+tree+" failed: e2e", "koficodedat", t0)}), Fail, "failed")

	wrongPlatform := status.Format(status.Attestation{OK: true, Tree: tree, Platform: "linux/amd64", Version: "0.1.0"})
	armOnly := func(in *Input) { in.Rules.Platforms = []string{"linux/arm64"} }
	expect(t, decide([]github.Status{st(1, "success", wrongPlatform, "koficodedat", t0)}, armOnly), Fail, "doesn't pin")

	old := status.Format(status.Attestation{OK: true, Tree: tree, Platform: "linux/arm64", Version: "0.0.9"})
	expect(t, decide([]github.Status{st(1, "success", old, "koficodedat", t0)}), Fail, "requires at least 0.1.0")
	newer := status.Format(status.Attestation{OK: true, Tree: tree, Platform: "linux/arm64", Version: "0.10.0"})
	expect(t, decide([]github.Status{st(1, "success", newer, "koficodedat", t0)}), Pass, "attested")

	otherContext := st(1, "success", ok(tree), "koficodedat", t0)
	otherContext.Context = "beta/local-ci"
	expect(t, decide([]github.Status{otherContext}), Wait, "waiting")
	expect(t, decide(nil, func(in *Input) { in.TimedOut = true }), Fail, "no idem status for ccccccc")
	expect(t, decide([]github.Status{st(1, "pending", "", "koficodedat", t0)}), Wait, "waiting")
	expect(t, decide([]github.Status{st(1, "error", "boom", "koficodedat", t0)}), Fail, "boom")
}

func TestMainRoute(t *testing.T) {
	onMain := func(statuses []github.Status) func(*Input) {
		return func(in *Input) {
			in.IsMain = true
			if statuses != nil {
				in.MergedPR = &MergedPR{HeadSha: strings.Repeat("d", 40), Statuses: statuses}
			}
		}
	}
	expect(t, decide([]github.Status{st(1, "success", ok(tree), "koficodedat", t0)}, onMain(nil)), Pass, "attested")
	expect(t, decide(nil, onMain([]github.Status{st(1, "success", ok(tree), "koficodedat", t0)})), Pass, "via merged PR head ddddddd")
	expect(t, decide(nil, onMain([]github.Status{st(1, "success", ok(other), "koficodedat", t0)})), Fail, "wasn't up to date with main")
	expect(t, decide(nil, onMain(nil)), Wait, "waiting")
	expect(t, decide(nil, onMain(nil), func(in *Input) { in.TimedOut = true }), Fail, "no idem status")
	// A pull_request run never uses the merged-PR route.
	notMain := func(in *Input) {
		in.MergedPR = &MergedPR{HeadSha: "d", Statuses: []github.Status{st(1, "success", ok(tree), "koficodedat", t0)}}
	}
	expect(t, decide(nil, notMain), Wait, "waiting")
}
