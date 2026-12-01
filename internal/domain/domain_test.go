package domain

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func at(h, m int) time.Time { return time.Date(2026, 12, 7, h, m, 0, 0, time.UTC) }

func iv(h1, m1, h2, m2 int) Interval { return Interval{at(h1, m1), at(h2, m2)} }

func TestIntervalOverlaps(t *testing.T) {
	tests := []struct {
		name string
		a, b Interval
		want bool
	}{
		{"identical", iv(9, 0, 10, 0), iv(9, 0, 10, 0), true},
		{"partial overlap at start", iv(9, 0, 10, 0), iv(8, 30, 9, 30), true},
		{"partial overlap at end", iv(9, 0, 10, 0), iv(9, 30, 10, 30), true},
		{"contained", iv(9, 0, 12, 0), iv(10, 0, 11, 0), true},
		{"contains", iv(10, 0, 11, 0), iv(9, 0, 12, 0), true},
		{"back to back after (half-open)", iv(9, 0, 10, 0), iv(10, 0, 11, 0), false},
		{"back to back before (half-open)", iv(10, 0, 11, 0), iv(9, 0, 10, 0), false},
		{"disjoint", iv(9, 0, 10, 0), iv(13, 0, 14, 0), false},
		{"one minute overlap", iv(9, 0, 10, 0), iv(9, 59, 11, 0), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.a.Overlaps(tt.b); got != tt.want {
				t.Errorf("Overlaps = %v, want %v", got, tt.want)
			}
			if got := tt.b.Overlaps(tt.a); got != tt.want {
				t.Errorf("Overlaps is not symmetric")
			}
		})
	}
}

func london(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Europe/London")
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func TestWithinOpeningHours(t *testing.T) {
	loc := london(t)
	d := Dealership{Location: loc, Opens: NewClockTime(8, 0), Closes: NewClockTime(18, 0)}
	local := func(mo time.Month, day, h, m int) time.Time { return time.Date(2026, mo, day, h, m, 0, 0, loc) }

	tests := []struct {
		name  string
		start time.Time
		dur   time.Duration
		want  bool
	}{
		{"starts at opening", local(12, 7, 8, 0), time.Hour, true},
		{"ends exactly at closing", local(12, 7, 17, 0), time.Hour, true},
		{"starts before opening", local(12, 7, 7, 30), time.Hour, false},
		{"runs past closing", local(12, 7, 17, 30), time.Hour, false},
		// Summer: London is UTC+1, so 07:30 UTC is 08:30 local and inside hours.
		{"BST: UTC input converted to local", time.Date(2026, 7, 6, 7, 30, 0, 0, time.UTC), time.Hour, true},
		// Winter: London is UTC+0, so 07:30 UTC is 07:30 local and before opening.
		{"GMT: same UTC time is before opening", time.Date(2026, 12, 7, 7, 30, 0, 0, time.UTC), time.Hour, false},
		// Day after the clocks go back (25 Oct 2026): opening is 08:00 GMT.
		{"after DST change", time.Date(2026, 10, 26, 8, 0, 0, 0, time.UTC), time.Hour, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			slot := Interval{tt.start, tt.start.Add(tt.dur)}
			if got := d.WithinOpeningHours(slot); got != tt.want {
				t.Errorf("WithinOpeningHours(%v) = %v, want %v", tt.start, got, tt.want)
			}
		})
	}
}

// Added after a mutation test showed that dropping the time zone conversion
// was not caught: in London the UTC date and local date always matched
// during opening hours. In Los Angeles (UTC-8) they do not.
func TestWithinOpeningHours_LocalDateDiffersFromUTCDate(t *testing.T) {
	loc, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Fatal(err)
	}
	d := Dealership{Location: loc, Opens: NewClockTime(8, 0), Closes: NewClockTime(18, 0)}

	// 17:00 local on Mon 7 Dec = 01:00 UTC on Tue 8 Dec. Inside opening hours.
	start := time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC)
	if !d.WithinOpeningHours(Interval{start, start.Add(time.Hour)}) {
		t.Error("17:00-18:00 local should be inside opening hours")
	}
	// 18:30 local on 7 Dec = 02:30 UTC on 8 Dec. Closed.
	late := time.Date(2026, 12, 8, 2, 30, 0, 0, time.UTC)
	if d.WithinOpeningHours(Interval{late, late.Add(30 * time.Minute)}) {
		t.Error("18:30 local should be outside opening hours")
	}
}

func res(name string, busy ...Interval) Resource {
	return Resource{ID: uuid.New(), Name: name, Busy: busy}
}

func tech(name string, skills []string, busy ...Interval) Technician {
	return Technician{Resource: res(name, busy...), Skills: skills}
}

func TestPickResources(t *testing.T) {
	slot := iv(10, 0, 11, 0)

	t.Run("picks first qualified free technician and first free bay", func(t *testing.T) {
		c := Capacity{
			Technicians: []Technician{
				tech("Alice", []string{"tyres"}),                     // not qualified
				tech("Ben", []string{"general"}, iv(10, 30, 11, 30)), // busy
				tech("Chloe", []string{"general", "ev"}),             // pick
				tech("Dan", []string{"general"}),                     // also free, not first
			},
			Bays: []Resource{res("Bay 1", iv(9, 0, 10, 15)), res("Bay 2"), res("Bay 3")},
		}
		a, ok := PickResources(c, "general", slot)
		if !ok {
			t.Fatal("expected an allocation")
		}
		if a.Technician.Name != "Chloe" || a.Bay.Name != "Bay 2" {
			t.Errorf("got %s in %s, want Chloe in Bay 2", a.Technician.Name, a.Bay.Name)
		}
	})

	t.Run("back-to-back booking is allowed", func(t *testing.T) {
		c := Capacity{
			Technicians: []Technician{tech("Ben", []string{"general"}, iv(9, 0, 10, 0), iv(11, 0, 12, 0))},
			Bays:        []Resource{res("Bay 1", iv(9, 0, 10, 0))},
		}
		if _, ok := PickResources(c, "general", slot); !ok {
			t.Error("expected allocation between two adjacent bookings")
		}
	})

	t.Run("free technician but no free bay", func(t *testing.T) {
		c := Capacity{
			Technicians: []Technician{tech("Ben", []string{"general"})},
			Bays:        []Resource{res("Bay 1", iv(10, 59, 12, 0))},
		}
		if _, ok := PickResources(c, "general", slot); ok {
			t.Error("expected no allocation: bay busy for part of the slot")
		}
	})

	t.Run("free bay but only unqualified technicians", func(t *testing.T) {
		c := Capacity{
			Technicians: []Technician{tech("Alice", []string{"tyres"})},
			Bays:        []Resource{res("Bay 1")},
		}
		if _, ok := PickResources(c, "ev", slot); ok {
			t.Error("expected no allocation: nobody has the ev skill")
		}
	})

	t.Run("empty dealership", func(t *testing.T) {
		if _, ok := PickResources(Capacity{}, "general", slot); ok {
			t.Error("expected no allocation")
		}
	})
}

func TestAvailableStarts(t *testing.T) {
	d := Dealership{Location: time.UTC, Opens: NewClockTime(8, 0), Closes: NewClockTime(12, 0)}
	st := ServiceType{Duration: 90 * time.Minute, RequiredSkill: "general"}
	c := Capacity{
		Technicians: []Technician{tech("Ben", []string{"general"}, iv(9, 0, 10, 0))},
		Bays:        []Resource{res("Bay 1")},
	}

	got := AvailableStarts(d, 2026, time.December, 7, st, c, 30*time.Minute, time.Time{})
	// Ben is busy 09:00-10:00. 90-minute jobs must end by 12:00.
	// 08:00 ends 09:30 (clash), 08:30 ends 10:00 (clash), 10:00 ok, 10:30 ok, 11:00 ends 12:30 (closed).
	want := []time.Time{at(10, 0), at(10, 30)}
	if !equalTimes(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}

	t.Run("skips the past", func(t *testing.T) {
		got := AvailableStarts(d, 2026, time.December, 7, st, c, 30*time.Minute, at(10, 15))
		if !equalTimes(got, []time.Time{at(10, 30)}) {
			t.Errorf("got %v, want only 10:30", got)
		}
	})
}

func equalTimes(a, b []time.Time) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !a[i].Equal(b[i]) {
			return false
		}
	}
	return true
}

// Spring forward: on 29 Mar 2026 London jumps from 01:00 GMT to 02:00 BST.
// Opening hours that day are 08:00 to 18:00 BST, which is 07:00 to 17:00 UTC.
func TestAvailableStarts_SpringForward(t *testing.T) {
	loc := london(t)
	d := Dealership{Location: loc, Opens: NewClockTime(8, 0), Closes: NewClockTime(18, 0)}
	w := d.DayWindow(2026, time.March, 29)
	if !w.Start.Equal(time.Date(2026, 3, 29, 7, 0, 0, 0, time.UTC)) || !w.End.Equal(time.Date(2026, 3, 29, 17, 0, 0, 0, time.UTC)) {
		t.Fatalf("DayWindow = %v to %v, want 07:00 to 17:00 UTC", w.Start.UTC(), w.End.UTC())
	}
	st := ServiceType{Duration: time.Hour, RequiredSkill: "general"}
	c := Capacity{Technicians: []Technician{tech("Ben", []string{"general"})}, Bays: []Resource{res("Bay 1")}}
	got := AvailableStarts(d, 2026, time.March, 29, st, c, 30*time.Minute, time.Time{})
	// 08:00 to 17:00 local on a 30-minute grid: 19 starts.
	if len(got) != 19 || !got[0].Equal(w.Start) || !got[18].Equal(time.Date(2026, 3, 29, 16, 0, 0, 0, time.UTC)) {
		t.Errorf("got %d starts from %v to %v", len(got), got[0].UTC(), got[len(got)-1].UTC())
	}
}

func TestLocalDayFollowsTheDealershipsClock(t *testing.T) {
	d := Dealership{Location: london(t)}
	for _, tt := range []struct {
		month time.Month
		day   int
		hours float64
	}{
		{time.March, 29, 23},   // clocks go forward
		{time.October, 25, 25}, // clocks go back
		{time.December, 7, 24},
	} {
		w := d.LocalDay(2026, tt.month, tt.day)
		if got := w.End.Sub(w.Start).Hours(); got != tt.hours {
			t.Errorf("%s %d: %v hours, want %v", tt.month, tt.day, got, tt.hours)
		}
		if w.Start.In(d.Location).Hour() != 0 || w.End.In(d.Location).Hour() != 0 {
			t.Errorf("%s %d: %v to %v, want local midnight to midnight", tt.month, tt.day, w.Start, w.End)
		}
	}
}
