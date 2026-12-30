package nodes

import (
	"fmt"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

func utc(t *testing.T, s string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func every(t *testing.T, days []string, start, end, zone, containers string) recurring {
	t.Helper()
	set, err := daysOf(days)
	if err != nil {
		t.Fatal(err)
	}
	r, ok := recurringOf(store.MaintenanceSchedule{Days: set, StartTime: start, EndTime: end, Zone: zone, Containers: containers})
	if !ok {
		t.Fatalf("%s to %s in %s", start, end, zone)
	}
	return r
}

func hand(t *testing.T, from, until, containers string) *store.MaintenanceWindow {
	w := &store.MaintenanceWindow{StartsAt: utc(t, from), Containers: containers}
	if until != "" {
		end := utc(t, until)
		w.EndsAt = &end
	}
	return w
}

// at says from when until when a maintenance lasts that holds at a time, and whether it stops the containers.
func at(t *testing.T, w windows, now string) string {
	t.Helper()
	s := w.at(utc(t, now))
	if s == nil {
		return "-"
	}
	until := "ended"
	if s.until != nil {
		until = s.until.Format(time.RFC3339)
	}
	word := ""
	if s.stop {
		word = " stop"
	}
	return fmt.Sprintf("%s to %s%s", s.from.Format(time.RFC3339), until, word)
}

// The cases of qits-system (its maintenance_rule_test.go), so that its windows mean the same here. 2026-12-17 is a Thursday.
func TestWhenAMaintenanceHolds(t *testing.T) {
	of := func(all ...recurring) windows { return windows{schedules: all} }
	tokyo, newYork := every(t, nil, "02:00", "04:00", "Asia/Tokyo", "keep"), every(t, nil, "02:00", "04:00", "America/New_York", "keep")
	friday := of(every(t, []string{"fri"}, "22:00", "06:00", "Europe/Berlin", "keep"))
	some := of(every(t, []string{"MON", "Wednesday"}, "09:00", "10:00", "UTC", "keep"))
	night := of(every(t, nil, "01:00", "05:00", "Europe/Berlin", "keep"))
	nightly := every(t, nil, "22:00", "02:00", "UTC", "keep")
	chained := windows{hand: hand(t, "2026-12-18T01:00:00Z", "2026-12-18T04:00:00Z", "stop"), schedules: []recurring{nightly}}
	open := windows{hand: hand(t, "2026-12-17T10:00:00Z", "", "keep"), schedules: []recurring{nightly}}
	gap := func(zone, start, end string) windows { return of(every(t, nil, start, end, zone, "keep")) }
	for _, c := range []struct {
		what      string
		of        windows
		now, want string
	}{
		{"by hand, before", windows{hand: hand(t, "2026-12-17T10:00:00Z", "2026-12-17T18:00:00Z", "stop")}, "2026-12-17T09:59:59Z", "-"},
		{"by hand, at its start", windows{hand: hand(t, "2026-12-17T10:00:00Z", "2026-12-17T18:00:00Z", "stop")}, "2026-12-17T10:00:00Z", "2026-12-17T10:00:00Z to 2026-12-17T18:00:00Z stop"},
		{"by hand, at its end", windows{hand: hand(t, "2026-12-17T10:00:00Z", "2026-12-17T18:00:00Z", "stop")}, "2026-12-17T18:00:00Z", "-"},
		{"by hand without an end", open, "2029-01-01T12:00:00Z", "2026-12-17T10:00:00Z to ended"},
		{"a zone ahead", of(tokyo, newYork), "2026-12-16T18:00:00Z", "2026-12-16T17:00:00Z to 2026-12-16T19:00:00Z"},
		{"a zone behind", of(tokyo, newYork), "2026-12-17T08:30:00Z", "2026-12-17T07:00:00Z to 2026-12-17T09:00:00Z"},
		{"neither", of(tokyo, newYork), "2026-12-17T12:00:00Z", "-"},
		{"Friday 21:59", friday, "2026-12-18T20:59:00Z", "-"},
		{"Friday 22:00", friday, "2026-12-18T21:00:00Z", "2026-12-18T21:00:00Z to 2026-12-19T05:00:00Z"},
		{"Saturday 05:59", friday, "2026-12-19T04:59:00Z", "2026-12-18T21:00:00Z to 2026-12-19T05:00:00Z"},
		{"Saturday 06:00", friday, "2026-12-19T05:00:00Z", "-"},
		{"Friday 00:00, of no Thursday", friday, "2026-12-17T23:00:00Z", "-"},
		{"Saturday 22:30", friday, "2026-12-19T21:30:00Z", "-"},
		{"one of its days", some, "2026-12-16T09:30:00Z", "2026-12-16T09:00:00Z to 2026-12-16T10:00:00Z"},
		{"none of its days", some, "2026-12-17T09:30:00Z", "-"},
		{"a whole day", of(every(t, []string{"SUN"}, "00:00", "00:00", "UTC", "keep")), "2026-12-20T12:00:00Z", "2026-12-20T00:00:00Z to 2026-12-21T00:00:00Z"},
		{"an hour less in spring", night, "2026-03-29T02:30:00Z", "2026-03-29T00:00:00Z to 2026-03-29T03:00:00Z"},
		{"an hour more in autumn", night, "2026-10-25T02:30:00Z", "2026-10-24T23:00:00Z to 2026-10-25T04:00:00Z"},
		// Over 02:00 to 03:00, which there is not: 2026-03-29 from 01:00Z in Berlin, 2026-03-08 from 07:00Z in New York.
		{"from what is left out, ahead", gap("Europe/Berlin", "02:30", "03:15"), "2026-03-29T01:10:00Z", "2026-03-29T01:00:00Z to 2026-03-29T01:15:00Z"},
		{"from what is left out, behind", gap("America/New_York", "02:30", "03:15"), "2026-03-08T07:10:00Z", "2026-03-08T07:00:00Z to 2026-03-08T07:15:00Z"},
		{"into what is left out, ahead", gap("Europe/Berlin", "01:45", "02:30"), "2026-03-29T00:50:00Z", "2026-03-29T00:45:00Z to 2026-03-29T01:00:00Z"},
		{"into what is left out, behind", gap("America/New_York", "01:45", "02:30"), "2026-03-08T06:50:00Z", "2026-03-08T06:45:00Z to 2026-03-08T07:00:00Z"},
		{"all left out", gap("America/New_York", "02:15", "02:45"), "2026-03-08T07:00:00Z", "-"},
		{"from midnight, which is left out", gap("America/Santiago", "00:00", "02:00"), "2026-09-06T04:30:00Z", "2026-09-06T04:00:00Z to 2026-09-06T05:00:00Z"},
		{"from what comes twice", gap("Europe/Berlin", "02:30", "03:30"), "2026-10-25T02:00:00Z", "2026-10-25T01:30:00Z to 2026-10-25T02:30:00Z"},
		{"into what comes twice", gap("America/New_York", "00:30", "01:30"), "2026-11-01T05:15:00Z", "2026-11-01T04:30:00Z to 2026-11-01T05:30:00Z"},
		{"into the one by hand", chained, "2026-12-18T00:00:00Z", "2026-12-17T22:00:00Z to 2026-12-18T04:00:00Z"},
		{"both", chained, "2026-12-18T01:30:00Z", "2026-12-17T22:00:00Z to 2026-12-18T04:00:00Z stop"},
		{"the rest", chained, "2026-12-18T03:00:00Z", "2026-12-18T01:00:00Z to 2026-12-18T04:00:00Z stop"},
	} {
		if got := at(t, c.of, c.now); got != c.want {
			t.Errorf("%s: %s, want %s", c.what, got, c.want)
		}
	}
	always := of(every(t, nil, "00:00", "00:00", "UTC", "keep")).at(utc(t, "2026-12-17T12:00:00Z"))
	if always.until == nil || !always.until.After(utc(t, "2027-01-01T00:00:00Z")) {
		t.Errorf("always: until %v", always.until)
	}
	for now, want := range map[string]string{"2026-12-17T09:30:00Z": "2026-12-21T09:00:00Z", "2026-12-21T09:00:00Z": "2026-12-23T09:00:00Z"} {
		if got := some.next(utc(t, now)); got == nil || !got.Equal(utc(t, want)) {
			t.Errorf("after %s it starts at %v, want %s", now, got, want)
		}
	}
	if got := gap("America/New_York", "02:15", "02:45").next(utc(t, "2026-03-07T12:00:00Z")); got == nil || !got.Equal(utc(t, "2026-03-09T06:15:00Z")) {
		t.Errorf("after the one that is left out it starts at %v", got)
	}
	if got := (windows{hand: hand(t, "2026-12-17T10:00:00Z", "", "keep")}).next(utc(t, "2026-12-17T10:00:00Z")); got != nil {
		t.Errorf("the one that holds starts next at %s", got)
	}
}

func TestWhichOccurrenceIsEnded(t *testing.T) {
	endedAt := func(r recurring, when string) windows {
		at := utc(t, when)
		r.EndedAt = &at
		return windows{schedules: []recurring{r}}
	}
	night, always := every(t, nil, "22:00", "02:00", "UTC", "keep"), every(t, nil, "00:00", "00:00", "UTC", "keep")
	for _, c := range []struct {
		what      string
		of        windows
		now, want string
	}{
		{"before it was ended", endedAt(night, "2026-12-18T01:00:00Z"), "2026-12-18T00:59:59Z", "2026-12-17T22:00:00Z to 2026-12-18T01:00:00Z"},
		{"at that moment, on the next day", endedAt(night, "2026-12-18T01:00:00Z"), "2026-12-18T01:00:00Z", "-"},
		{"later in its hours", endedAt(night, "2026-12-17T23:00:00Z"), "2026-12-18T01:59:00Z", "-"},
		{"at its very start", endedAt(night, "2026-12-17T22:00:00Z"), "2026-12-17T22:00:00Z", "-"},
		{"the next one", endedAt(night, "2026-12-17T23:00:00Z"), "2026-12-18T22:00:00Z", "2026-12-18T22:00:00Z to 2026-12-19T02:00:00Z"},
		{"the rest of a whole day", endedAt(always, "2026-12-17T12:00:00Z"), "2026-12-17T23:59:59Z", "-"},
	} {
		if got := at(t, c.of, c.now); got != c.want {
			t.Errorf("%s: %s, want %s", c.what, got, c.want)
		}
	}
	if s := endedAt(always, "2026-12-17T12:00:00Z").at(utc(t, "2026-12-18T00:00:00Z")); s == nil || !s.from.Equal(utc(t, "2026-12-18T00:00:00Z")) {
		t.Errorf("the next whole day: %+v", s)
	}
}

func TestWhatPeopleWriteOfAMaintenance(t *testing.T) {
	from := utc(t, "2026-12-17T10:00:00Z")
	for in, want := range map[string]string{"2h": "2026-12-17T12:00:00Z", "90m": "2026-12-17T11:30:00Z", "1d": "2026-12-18T10:00:00Z", "1h30m": "2026-12-17T11:30:00Z",
		"PT2H": "2026-12-17T12:00:00Z", "P1DT1H": "2026-12-18T11:00:00Z", "45s": "2026-12-17T10:00:45Z", "2026-12-31T22:00:00Z": "2026-12-31T22:00:00Z",
		"2026-12-31T22:00+01:00": "2026-12-31T21:00:00Z", " 2H ": "2026-12-17T12:00:00Z"} {
		if got, err := timeOrDuration("until", in, from); err != nil || !got.Equal(utc(t, want)) {
			t.Errorf("%q: %s %v, want %s", in, got, err, want)
		}
	}
	for _, in := range []string{"", "0m", "-1h", "soon", "2026-12-31", "2026-12-31T22:00:00", "PT", "P", "2", "2h2h"} {
		if got, err := timeOrDuration("until", in, from); err == nil {
			t.Errorf("%q: %s", in, got)
		}
	}
	for in, want := range map[string]string{"22:00": "22:00", "9:00": "09:00", "06:00:00": "06:00", "06:00:30": "06:00:30"} {
		if got, ok := timeOfDay(in); !ok || clockWords(got) != want {
			t.Errorf("%q: %s %t, want %s", in, clockWords(got), ok, want)
		}
	}
	for _, in := range []string{"24:00", "22", "22:60", "noon", ""} {
		if _, ok := timeOfDay(in); ok {
			t.Errorf("%q is a time of the day", in)
		}
	}
	for _, in := range []string{"", "Local", "Mars/Olympus", "../etc/passwd"} {
		if _, ok := timeZone(in); ok {
			t.Errorf("%q is a time zone", in)
		}
	}
	reason, today, tomorrow := "kernel", utc(t, "2026-12-17T18:00:00Z"), utc(t, "2026-12-18T06:00:00Z")
	for want, got := range map[string]string{
		"The node alpha is in maintenance until 18:00Z (kernel)":    maintenanceWords("alpha", &today, &reason, from),
		"The node alpha is in maintenance until 2026-12-18 06:00Z":  maintenanceWords("alpha", &tomorrow, nil, from),
		"The node alpha is in maintenance until somebody ends that": maintenanceWords("alpha", nil, nil, from),
	} {
		if got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}
