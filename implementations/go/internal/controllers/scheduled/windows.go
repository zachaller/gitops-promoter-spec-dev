package scheduled

import (
	"fmt"
	"strings"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
)

// parser accepts exactly five fields and no descriptors, with the optional CRON_TZ= / TZ= prefix (SCS-20).
var parser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

type window struct {
	kind  string // "allow" or "exclude"
	cron  string
	dur   time.Duration
	sched *cron.SpecSchedule
}

// compile checks one window (SCS-10, first part).
func compile(kind string, w v1alpha1.ScheduleWindow, defZone string) (*window, error) {
	d, err := core.ParseDuration(w.Duration)
	if err != nil {
		return nil, fmt.Errorf("invalid %s cron %q duration: %w", kind, w.Cron, err)
	}
	if d <= 0 {
		return nil, fmt.Errorf("%s cron %q has non-positive duration %s", kind, w.Cron, core.FormatDuration(d))
	}
	s, err := parseCron(w.Cron)
	if err != nil {
		return nil, fmt.Errorf("invalid %s cron %q: %w", kind, w.Cron, err)
	}
	spec, ok := s.(*cron.SpecSchedule)
	if !ok {
		return nil, fmt.Errorf("invalid %s cron %q: unsupported schedule", kind, w.Cron)
	}
	zone := w.Timezone
	if zone == "" {
		zone = defZone
	}
	if zone == "" {
		zone = "UTC"
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return nil, fmt.Errorf("invalid timezone %q for %s cron %q: %w", zone, kind, w.Cron, err)
	}
	if spec.Location == time.Local {
		// no CRON_TZ= / TZ= prefix: the window's zone applies
		spec.Location = loc
	}
	return &window{kind: kind, cron: w.Cron, dur: d, sched: spec}, nil
}

func parseCron(spec string) (s cron.Schedule, err error) {
	defer func() {
		if r := recover(); r != nil {
			s, err = nil, fmt.Errorf("malformed expression: %v", r)
		}
	}()
	if (strings.HasPrefix(spec, "TZ=") || strings.HasPrefix(spec, "CRON_TZ=")) && !strings.Contains(spec, " ") {
		return nil, fmt.Errorf("expected exactly 5 fields after the time zone")
	}
	return parser.Parse(spec)
}

// start returns the latest fire time s with s <= now < s+dur (SCS-10, SCS-11).
func (w *window) start(now time.Time) (time.Time, bool) {
	limit := int(w.dur/time.Minute) + 1
	if limit > 525600 {
		limit = 525600
	}
	t := now.Add(-w.dur)
	var latest time.Time
	found := false
	for i := 0; i < limit; i++ {
		s := w.sched.Next(t)
		if s.IsZero() || s.After(now) {
			break
		}
		latest, found = s, true
		t = s
	}
	if !found || !now.Before(latest.Add(w.dur)) {
		return time.Time{}, false
	}
	return latest, true
}

func (w *window) nextFire(now time.Time) (time.Time, bool) {
	s := w.sched.Next(now)
	return s, !s.IsZero()
}

type candidate struct {
	t       time.Time
	allow   string
	exclude string
	isAllow bool
}

type result struct {
	phase   string
	message string
	active  *v1alpha1.ScheduleWindowState
	next    *v1alpha1.ScheduleWindowState
	// times with full precision (for the requeue of SCS-32)
	times []time.Time
}

func state(c candidate) *v1alpha1.ScheduleWindowState {
	s := &v1alpha1.ScheduleWindowState{}
	if c.isAllow {
		s.Allow = c.allow
	} else {
		s.Exclude = c.exclude
	}
	s.Transition = metavTime(c.t)
	return s
}

func earliest(cs []candidate) (candidate, bool) {
	if len(cs) == 0 {
		return candidate{}, false
	}
	best := cs[0]
	for _, c := range cs[1:] {
		if c.t.Before(best.t) {
			best = c
		}
	}
	return best, true
}

// evaluate implements SCS-10.
func evaluate(allow, exclude []v1alpha1.ScheduleWindow, zone string, now time.Time) (*result, error) {
	var ex, al []*window
	for _, w := range exclude {
		c, err := compile("exclude", w, zone)
		if err != nil {
			return nil, err
		}
		ex = append(ex, c)
	}
	for _, w := range allow {
		c, err := compile("allow", w, zone)
		if err != nil {
			return nil, err
		}
		al = append(al, c)
	}
	var cands []candidate
	// 1. exclusions
	var x *window
	var xEnd time.Time
	for _, w := range ex {
		if s, open := w.start(now); open {
			end := s.Add(w.dur)
			if x == nil || end.After(xEnd) {
				x, xEnd = w, end
			}
			continue
		}
		if nf, ok := w.nextFire(now); ok {
			cands = append(cands, candidate{t: nf, exclude: w.cron})
		}
	}
	// 2.
	if x != nil {
		st := &v1alpha1.ScheduleWindowState{Exclude: x.cron, Transition: metavTime(xEnd)}
		st2 := *st
		return &result{
			phase:   v1alpha1.PhasePending,
			message: fmt.Sprintf("Promotion blocked by exclusion window (cron: %s)", x.cron),
			active:  st, next: &st2, times: []time.Time{xEnd},
		}, nil
	}
	// 3.
	if len(al) == 0 {
		r := &result{phase: v1alpha1.PhaseSuccess, message: "Promotion allowed (no active exclusion)"}
		if c, ok := earliest(cands); ok {
			r.next = state(c)
			r.times = append(r.times, c.t)
		}
		return r, nil
	}
	// 4. allows
	var a *window
	var aEnd time.Time
	var nearest *window
	var nearestT time.Time
	for _, w := range al {
		if s, open := w.start(now); open {
			end := s.Add(w.dur)
			if a == nil || end.After(aEnd) {
				a, aEnd = w, end
			}
			cands = append(cands, candidate{t: end, allow: w.cron, isAllow: true})
			continue
		}
		if nf, ok := w.nextFire(now); ok {
			if nearest == nil || nf.Before(nearestT) {
				nearest, nearestT = w, nf
			}
		}
	}
	// 5.
	if a != nil {
		r := &result{
			phase:   v1alpha1.PhaseSuccess,
			message: fmt.Sprintf("Promotion allowed (inside window: cron %s)", a.cron),
			active:  &v1alpha1.ScheduleWindowState{Allow: a.cron, Transition: metavTime(aEnd)},
			times:   []time.Time{aEnd},
		}
		if c, ok := earliest(cands); ok {
			r.next = state(c)
			r.times = append(r.times, c.t)
		}
		return r, nil
	}
	// 6.
	r := &result{phase: v1alpha1.PhasePending, message: "Promotion blocked (outside all allow windows)"}
	if nearest != nil {
		cands = append(cands, candidate{t: nearestT, allow: nearest.cron, isAllow: true})
	}
	if c, ok := earliest(cands); ok {
		r.next = state(c)
		r.times = append(r.times, c.t)
	}
	return r, nil
}
