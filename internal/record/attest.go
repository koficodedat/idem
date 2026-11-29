package record

import (
	"fmt"
	"time"
)

// CanAttest decides whether success may be posted for a sha (design §6.4). latest is the sha's latest full
// container-mode run; pass is the trusted pass record covering its key. Pure.
func CanAttest(latest *Run, pass *Pass, now time.Time, window time.Duration) (bool, string) {
	switch {
	case latest == nil:
		return false, "no full container run of this commit; run `idem run`"
	case !latest.OK:
		return false, fmt.Sprintf("the latest full run (%s) failed%s; fix it and run `idem run`", latest.ID, failedList(latest.Failed))
	case pass == nil:
		return false, "no pass record covers this commit's tree and image; run `idem run`"
	case now.Sub(latest.At) > window:
		return false, fmt.Sprintf("the latest run's live checks are %s old (limit %s); run `idem run` for fresh ones",
			now.Sub(latest.At).Round(time.Minute), window)
	}
	return true, ""
}

func failedList(names []string) string {
	if len(names) == 0 {
		return ""
	}
	return fmt.Sprintf(" (%v)", names)
}
