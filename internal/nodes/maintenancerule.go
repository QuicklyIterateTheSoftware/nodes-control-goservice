package nodes

import (
	"cmp"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "time/tzdata" // the image need not have the time zones

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

// Whether a node is in maintenance is worked out here and nowhere else, from its windows and the time, whenever somebody asks: so a window starts and
// ends by itself, and never late. The rules are those that qits-system has for its targets (qits-3705), as those windows move here (qits-5349).
//
// Windows that overlap or follow one another without a gap are one maintenance: it lasts until the last of them ends.

// maxChain is how many windows are followed from one to the next. Then the end is where that got to: windows of whole days on every day never end.
const maxChain = 64

// windowSpan is one window as it takes place: that by hand, or one occurrence of a recurring one.
type windowSpan struct {
	from   time.Time
	until  *time.Time // nil: until somebody ends it
	reason *string
	stop   bool // the running containers
}

func (s windowSpan) holds(at time.Time) bool {
	return !at.Before(s.from) && (s.until == nil || at.Before(*s.until))
}

func stops(containers string) bool { return containers == apigen.MaintenanceContainersStop.String() }

func byHand(w store.MaintenanceWindow) windowSpan {
	return windowSpan{from: w.StartsAt, until: w.EndsAt, reason: w.Reason, stop: stops(w.Containers)}
}

// recurring is a recurring window that can be worked with.
type recurring struct {
	store.MaintenanceSchedule
	start, end time.Duration // since midnight
	zone       *time.Location
}

// recurringOf reads a row. It is false for one with a time zone that this version does not know: such a window never holds.
func recurringOf(row store.MaintenanceSchedule) (out recurring, _ bool) {
	start, ok1 := timeOfDay(row.StartTime)
	end, ok2 := timeOfDay(row.EndTime)
	zone, ok3 := timeZone(row.Zone)
	return recurring{row, start, end, zone}, ok1 && ok2 && ok3
}

// on is the occurrence that starts on a day, 0 for today in the zone at a time, or false when the day is none of its days, or
// when the clock is put forward over all of it.
func (r recurring) on(at time.Time, offset int) (out windowSpan, _ bool) {
	y, m, d := at.In(r.zone).Date()
	day := time.Date(y, m, d+offset, 12, 0, 0, 0, time.UTC)
	if !slices.Contains(r.Days, isoDay(day.Weekday())) {
		return out, false
	}
	local := func(offset int, t time.Duration) time.Time {
		y, m, d := day.Date()
		return localTime(time.Date(y, m, d+offset, 0, 0, 0, 0, time.UTC).Add(t), r.zone)
	}
	next := 0
	if r.end <= r.start {
		next = 1
	}
	from, until := local(0, r.start), local(next, r.end)
	return windowSpan{from: from, until: &until, reason: r.Reason, stop: stops(r.Containers)}, from.Before(until)
}

// localTime is when the clocks of a zone show what wall shows as a time in UTC, one of the two when they show it twice. When they are put forward
// over it, it is that moment. time.Date gives a time before or beyond it then, by the zone, and the end of a window could come before its start.
func localTime(wall time.Time, zone *time.Location) time.Time {
	h, m, s := wall.Clock()
	at := time.Date(wall.Year(), wall.Month(), wall.Day(), h, m, s, 0, zone)
	_, offset := at.Zone()
	begins, ends := at.ZoneBounds()
	switch shown := at.Unix() + int64(offset); {
	case shown < wall.Unix():
		at = ends
	case shown > wall.Unix():
		at = begins
	}
	return at.UTC()
}

// planned is the occurrence that would hold at a time if nobody ended it. One lasts a day at most.
func (r recurring) planned(at time.Time) (windowSpan, bool) {
	for _, offset := range []int{-1, 0} {
		if s, ok := r.on(at, offset); ok && s.holds(at) {
			return s, true
		}
	}
	return windowSpan{}, false
}

// at is the occurrence that holds at a time.
func (r recurring) at(at time.Time) (windowSpan, bool) {
	s, ok := r.planned(at)
	if ok && r.EndedAt != nil && !r.EndedAt.Before(s.from) && r.EndedAt.Before(*s.until) { // somebody ended this one
		s.until = r.EndedAt
		ok = s.holds(at)
	}
	return s, ok
}

// started is when the occurrence started that would hold at a time, nil when there is none.
func (r recurring) started(at time.Time) *time.Time {
	if s, ok := r.planned(at); ok {
		return &s.from
	}
	return nil
}

// ended is when somebody ended the occurrence that would hold at a time, nil when nobody did or when there is none.
func (r recurring) ended(at time.Time) *time.Time {
	if _, planned := r.planned(at); !planned {
		return nil
	}
	if _, holds := r.at(at); holds {
		return nil
	}
	return r.EndedAt
}

// next is when it starts next after a time.
func (r recurring) next(at time.Time) (out time.Time) {
	for offset := -1; offset <= 8; offset++ {
		if s, ok := r.on(at, offset); ok && s.from.After(at) {
			return s.from
		}
	}
	return out // it has no day, which no row has
}

// windows are the maintenance windows of one node.
type windows struct {
	hand      *store.MaintenanceWindow
	schedules []recurring // the oldest first
}

// holding are those that hold at a time, the one by hand first.
func (w windows) holding(at time.Time) (out []windowSpan) {
	if w.hand != nil && byHand(*w.hand).holds(at) {
		out = append(out, byHand(*w.hand))
	}
	for _, r := range w.schedules {
		if s, ok := r.at(at); ok {
			out = append(out, s)
		}
	}
	return out
}

// at is the maintenance at a time, nil for none.
func (w windows) at(at time.Time) *windowSpan {
	now := w.holding(at)
	if len(now) == 0 {
		return nil
	}
	out := windowSpan{from: slices.MinFunc(now, func(a, b windowSpan) int { return a.from.Compare(b.from) }).from, until: lastEnd(now), reason: now[0].reason,
		stop: slices.ContainsFunc(now, func(s windowSpan) bool { return s.stop })}
	for i := 0; out.until != nil && i < maxChain; i++ {
		next := w.holding(*out.until)
		if len(next) == 0 {
			break
		}
		later := lastEnd(next)
		if later != nil && !later.After(*out.until) {
			break
		}
		out.until = later
	}
	return &out
}

// next is when a window starts next after a time, nil when none will.
func (w windows) next(at time.Time) (out *time.Time) {
	earlier := func(t time.Time) {
		if t.After(at) && (out == nil || t.Before(*out)) {
			out = &t
		}
	}
	if w.hand != nil {
		earlier(w.hand.StartsAt)
	}
	for _, r := range w.schedules {
		earlier(r.next(at))
	}
	return out
}

// lastEnd is nil when one of them has no end.
func lastEnd(all []windowSpan) *time.Time {
	if slices.ContainsFunc(all, func(s windowSpan) bool { return s.until == nil }) {
		return nil
	}
	return slices.MaxFunc(all, func(a, b windowSpan) int { return a.until.Compare(*b.until) }).until
}

// firstEnd orders ends, one that nobody knows last.
func firstEnd(a, b *time.Time) int {
	switch {
	case a != nil && b != nil:
		return a.Compare(*b)
	case a != nil:
		return -1
	case b != nil:
		return 1
	}
	return 0
}

// maintenanceWords say for people that a node is in maintenance: the time alone when it ends on this day, else with its date.
func maintenanceWords(node string, until *time.Time, reason *string, now time.Time) string {
	out := "The node " + node + " is in maintenance until somebody ends that"
	if until != nil {
		form := "2006-01-02 15:04Z"
		if until.UTC().Format(time.DateOnly) == now.UTC().Format(time.DateOnly) {
			form = "15:04Z"
		}
		out = "The node " + node + " is in maintenance until " + until.UTC().Format(form)
	}
	if reason != nil {
		out += " (" + *reason + ")"
	}
	return out
}

// --- what people write ---

var (
	clockForm    = regexp.MustCompile(`^([01]?[0-9]|2[0-3]):([0-5][0-9])(?::([0-5][0-9]))?$`)
	durationForm = regexp.MustCompile(`^(?i)(?:P?(?:([0-9]{1,5})D)?(?:T|\s*)?)(?:([0-9]{1,6})H)?\s*(?:([0-9]{1,7})M)?\s*(?:([0-9]{1,8})S)?$`)
)

// timeOfDay reads HH:MM or HH:MM:SS.
func timeOfDay(s string) (time.Duration, bool) {
	m := clockForm.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, false
	}
	return amount(m[1])*time.Hour + amount(m[2])*time.Minute + amount(m[3])*time.Second, true
}

func clockWords(t time.Duration) string {
	at := time.Time{}.Add(t)
	if t%time.Minute == 0 {
		return at.Format("15:04")
	}
	return at.Format(time.TimeOnly)
}

func amount(digits string) time.Duration {
	n, _ := strconv.Atoi(cmp.Or(digits, "0")) // the forms have digits only
	return time.Duration(n)
}

// timeOrDuration reads a time with its offset, or a duration, which counts from another time.
func timeOrDuration(field, s string, from time.Time) (none time.Time, _ error) {
	text := strings.ToUpper(strings.TrimSpace(s))
	for _, form := range []string{time.RFC3339Nano, "2006-01-02T15:04Z07:00"} {
		if at, err := time.Parse(form, text); err == nil {
			return at.UTC().Truncate(time.Microsecond), nil
		}
	}
	took, ok := durationOf(text)
	if !ok {
		return none, Invalid("%s is a time such as 2026-12-31T22:00:00Z, or a duration such as 30m, 2h, 1d, 1h30m or PT2H, and not %.40q", field, s)
	}
	if took <= 0 {
		return none, Invalid("%s is a duration of nothing", field)
	}
	return from.Add(took), nil
}

// durationOf reads a duration such as 30m, 2h, 1d, 1h30m or PT2H, in any case.
func durationOf(s string) (time.Duration, bool) {
	m := durationForm.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil || m[1]+m[2]+m[3]+m[4] == "" {
		return 0, false
	}
	return amount(m[1])*24*time.Hour + amount(m[2])*time.Hour + amount(m[3])*time.Minute + amount(m[4])*time.Second, true
}

var week = []apigen.Weekday{apigen.WeekdayMonday, apigen.WeekdayTuesday, apigen.WeekdayWednesday, apigen.WeekdayThursday, apigen.WeekdayFriday,
	apigen.WeekdaySaturday, apigen.WeekdaySunday}

// isoDay is 1 for Monday to 7 for Sunday.
func isoDay(d time.Weekday) int16 { return int16((d+6)%7) + 1 }

// daysOf reads days of the week, whole or their first three letters, in any case. None are all.
func daysOf(names []string) (out []int16, _ error) {
	for _, name := range names {
		at := slices.IndexFunc(week, func(d apigen.Weekday) bool {
			return strings.EqualFold(name, d.String()) || strings.EqualFold(name, d.String()[:3])
		})
		if at < 0 {
			return nil, Invalid("%.20q is no day of the week: MON to SUN, or the whole name", name)
		}
		out = append(out, int16(at+1))
	}
	if out == nil {
		return []int16{1, 2, 3, 4, 5, 6, 7}, nil
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

var zones sync.Map

// timeZone is a zone of the IANA database.
func timeZone(name string) (*time.Location, bool) {
	if known, ok := zones.Load(name); ok {
		return known.(*time.Location), true
	}
	zone, err := time.LoadLocation(name)
	if err != nil || name == "" || name == "Local" {
		return nil, false
	}
	zones.Store(name, zone)
	return zone, true
}
