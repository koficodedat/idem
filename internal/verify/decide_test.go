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

// The newest idem status, by state, who posted it and whether the wait is over.
func TestDecideStatesByPosterAndTime(t *testing.T) {
	queued := status.FormatQueued(tree, 2, "6m")
	running := status.FormatRunning(tree, 5, 8, "e2e", "2m10s", "4m")
	for _, c := range []struct {
		name, state, desc, login string
		want, contains           string
	}{
		// A pending from the trusted login that names this tree fails at once, with or without time left.
		{"trusted queued", "pending", queued, "koficodedat", Fail, "queued #2 · ~6m"},
		{"trusted running", "pending", running, "koficodedat", Fail, "running 5/8"},
		// Anything else is ignored as before: wait, and fail with "no idem status" only when the time is up.
		{"untrusted queued", "pending", queued, "mallory", Wait, "waiting"},
		{"trusted pending for another tree", "pending", status.FormatQueued(other, 1, ""), "koficodedat", Wait, "waiting"},
		{"trusted pending, not an idem line", "pending", "queued", "koficodedat", Wait, "waiting"},
		{"trusted pending, no text", "pending", "", "koficodedat", Wait, "waiting"},
		{"trusted pending, a success line", "pending", ok(tree), "koficodedat", Fail, "Waiting for the local idem run"},
		// error fails with its description from the trusted login; it always failed, whoever posted it.
		{"trusted not tested", "error", status.FormatNotTested(tree, "disk full"), "koficodedat", Fail, "not tested: disk full"},
		{"trusted superseded", "error", status.FormatSuperseded(tree, "9a8b7c6"), "koficodedat", Fail, "superseded by 9a8b7c6"},
		{"trusted cancelled", "error", status.FormatCancelled(tree), "koficodedat", Fail, "cancelled: by the owner"},
		{"untrusted not tested", "error", status.FormatNotTested(tree, "disk full"), "mallory", Fail, "the local run failed: "},
	} {
		for _, timedOut := range []bool{false, true} {
			v := decide([]github.Status{st(1, c.state, c.desc, c.login, t0)}, func(in *Input) { in.TimedOut = timedOut })
			want, contains := c.want, c.contains
			if want == Wait && timedOut {
				want, contains = Fail, "no idem status for ccccccc"
			}
			if v.Kind != want || !strings.Contains(v.Message, contains) {
				t.Errorf("%s, timed out %v: got %s %q, want %s containing %q", c.name, timedOut, v.Kind, v.Message, want, contains)
			}
		}
	}
}

func TestPendingMessageSaysWhatHappensNext(t *testing.T) {
	v := decide([]github.Status{st(1, "pending", status.FormatQueued(tree, 2, "6m"), "koficodedat", t0)})
	for _, want := range []string{"Waiting for the local idem run", "queued #2 · ~6m", "not a failure", "reruns it by itself when it posts a pass"} {
		if !strings.Contains(v.Message, want) {
			t.Errorf("message %q lacks %q", v.Message, want)
		}
	}
}

// A newer status of any kind replaces a pending; a pending replaces an older pass, since it is the newest.
func TestPendingOrderAgainstOtherStatuses(t *testing.T) {
	good := st(1, "success", ok(tree), "koficodedat", t0)
	pend := st(2, "pending", status.FormatRunning(tree, 1, 2, "", "", ""), "koficodedat", t0.Add(time.Minute))
	repaired := st(3, "success", ok(tree), "koficodedat", t0.Add(2*time.Minute))
	expect(t, decide([]github.Status{good, pend}), Fail, "Waiting for the local idem run")
	expect(t, decide([]github.Status{good, pend, repaired}), Pass, "attested")
	failed := st(4, "failure", status.Format(status.Attestation{Tree: tree, Failed: []string{"audit"}}), "koficodedat", t0.Add(3*time.Minute))
	expect(t, decide([]github.Status{pend, failed}), Fail, "failed: audit")
	// A pending in another context is not ours.
	foreign := pend
	foreign.Context = "idem/alpha"
	expect(t, decide([]github.Status{foreign}), Wait, "waiting")
}

// GitHub logins are case-insensitive: IDEM_TRUSTED may be typed in another case than the API returns.
func TestTrustedLoginIgnoresCase(t *testing.T) {
	expect(t, decide([]github.Status{st(1, "success", ok(tree), "KofiCodeDat", t0)}), Pass, "attested")
	expect(t, decide([]github.Status{st(1, "pending", status.FormatQueued(tree, 1, ""), "KOFICODEDAT", t0)}), Fail, "Waiting for the local idem run")
	expect(t, decide([]github.Status{st(1, "error", status.FormatCancelled(tree), "KOFICODEDAT", t0)}), Fail, "idem did not test this commit")
}

// Only the newest status from a trusted login counts: an account that is not trusted cannot hide a pass, or fake
// a result, by posting a newer one.
func TestNewestTrustedStatusDecides(t *testing.T) {
	good := st(1, "success", ok(tree), "koficodedat", t0)
	failFrom := func(login string, id int64) github.Status {
		return st(id, "failure", status.Format(status.Attestation{Tree: tree, Failed: []string{"audit"}}), login, t0.Add(time.Duration(id)*time.Minute))
	}
	expect(t, decide([]github.Status{good, failFrom("mallory", 2)}), Pass, "attested")
	expect(t, decide([]github.Status{good, st(3, "success", ok(other), "mallory", t0.Add(3*time.Minute))}), Pass, "attested")
	expect(t, decide([]github.Status{good, st(4, "pending", status.FormatQueued(tree, 1, ""), "mallory", t0.Add(4*time.Minute))}), Pass, "attested")
	// A newer status from a trusted login still supersedes.
	expect(t, decide([]github.Status{good, failFrom("koficodedat", 5), failFrom("mallory", 6)}), Fail, "failed: audit")
	// With no trusted status at all, the newest one is judged as before.
	expect(t, decide([]github.Status{failFrom("mallory", 7)}), Fail, "the local run failed")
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
	// A trusted pending on main's own commit does not hide the merged PR head's pass, and fails at once without one.
	pend := st(5, "pending", status.FormatQueued(tree, 1, ""), "koficodedat", t0)
	expect(t, decide([]github.Status{pend}, onMain([]github.Status{st(1, "success", ok(tree), "koficodedat", t0)})), Pass, "via merged PR head ddddddd")
	// MergedPR is nil while unknown: wait for the link, then fail with the pending.
	expect(t, decide([]github.Status{pend}, onMain(nil)), Wait, "waiting")
	expect(t, decide([]github.Status{pend}, onMain(nil), func(in *Input) { in.TimedOut = true }), Fail, "Waiting for the local idem run")
	expect(t, decide([]github.Status{pend}, onMain([]github.Status{st(1, "success", ok(other), "koficodedat", t0)})), Fail, "wasn't up to date with main")
	// A pull_request run never uses the merged-PR route.
	notMain := func(in *Input) {
		in.MergedPR = &MergedPR{HeadSha: "d", Statuses: []github.Status{st(1, "success", ok(tree), "koficodedat", t0)}}
	}
	expect(t, decide(nil, notMain), Wait, "waiting")
}
