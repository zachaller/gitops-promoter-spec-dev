package scheduled

import (
	"testing"
	"time"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
)

func w(c, d string) v1alpha1.ScheduleWindow { return v1alpha1.ScheduleWindow{Cron: c, Duration: d} }

func TestExamples(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 30, 0, time.UTC) // Saturday
	r, err := evaluate([]v1alpha1.ScheduleWindow{w("* * * * *", "24h")}, nil, "", now)
	if err != nil || r.phase != "success" || r.active.Allow != "* * * * *" || !r.active.Transition.Time.Equal(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("1: %+v %v %v", r, err, r.active)
	}
	r, _ = evaluate(nil, []v1alpha1.ScheduleWindow{w("0 0 29 2 *", "1h")}, "", now)
	if r.phase != "success" || r.message != "Promotion allowed (no active exclusion)" || r.next.Exclude != "0 0 29 2 *" || r.next.Transition.Year() != 2028 {
		t.Fatalf("2: %+v %+v", r, r.next)
	}
	r, _ = evaluate([]v1alpha1.ScheduleWindow{w("* * * * *", "24h")}, []v1alpha1.ScheduleWindow{w("* * * * *", "1h")}, "", now)
	if r.phase != "pending" || r.active.Exclude != "* * * * *" {
		t.Fatalf("3: %+v", r)
	}
	r, _ = evaluate([]v1alpha1.ScheduleWindow{w("0 9 * * 1-5", "8h")}, nil, "", now)
	if r.phase != "pending" || r.message != "Promotion blocked (outside all allow windows)" || r.next.Allow != "0 9 * * 1-5" || !r.next.Transition.Time.Equal(time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("4: %+v %+v", r, r.next)
	}
	for _, c := range []string{"0 0 * * 7", "@daily", "* * * *", "*/0 * * * *", "5-1 * * * *", "CRON_TZ=Nope/X * * * * *"} {
		if _, err := evaluate([]v1alpha1.ScheduleWindow{w(c, "1h")}, nil, "", now); err == nil {
			t.Fatalf("expected error for %q", c)
		} else {
			t.Log(err)
		}
	}
	_, err = evaluate([]v1alpha1.ScheduleWindow{w("* * * * *", "0s")}, nil, "", now)
	t.Log(err)
	_, err = evaluate([]v1alpha1.ScheduleWindow{{Cron: "* * * * *", Duration: "1h", Timezone: "Bad/Zone"}}, nil, "", now)
	t.Log(err)
	// DST fall back: 30 1 * * * fires twice in New York on 2026-11-01
	ny, _ := time.LoadLocation("America/New_York")
	c, _ := compile("allow", w("30 1 * * *", "1m"), "America/New_York")
	t1 := c.sched.Next(time.Date(2026, 10, 31, 12, 0, 0, 0, ny))
	t2 := c.sched.Next(t1)
	t.Log(t1, t2)
	if t2.Sub(t1) != time.Hour {
		t.Fatalf("fall back")
	}
}
