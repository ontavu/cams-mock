// Copyright (c) 2022-2024 The authors (see the AUTHORS file)
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as
// published by the Free Software Foundation, either version 3 of the
// License, or (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <http://www.gnu.org/licenses/>.

package camera_test

import (
	"archive/zip"
	"cmp"
	"encoding/binary"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ontavu/cams-mock/internal/camera"
)

const parisZone = "CET-1CEST,M3.5.0,M10.5.0/3"

// today is when the tests of the clock take place: a bubble of synctest starts
// in 2000, when some zones had other rules.
var today = time.Date(2026, time.December, 25, 10, 0, 0, 0, time.UTC)

func atToday(t *testing.T, f func(t *testing.T)) {
	t.Helper()
	at(t, today, f)
}

// at runs f in a bubble whose clock starts at start.
func at(t *testing.T, start time.Time, f func(t *testing.T)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(start))
		f(t)
	})
}

// period is a stretch of time during which a zone keeps one offset.
type period struct {
	until  time.Time
	name   string
	offset time.Duration
	summer bool
}

// zoneOf is a zone that goes by a rule of POSIX, after some periods if any are
// given. It is read from a time zone file made here, RFC 9636 section 3: the files
// of a machine follow what governments decide, and differ from one system to
// another.
func zoneOf(t testing.TB, rule string, before ...period) *time.Location {
	t.Helper()
	// The last is in force for no time at all: the rule is, from there on.
	periods := append(slices.Clone(before), period{name: "?"})
	var times, indexes, types, names []byte
	for i, p := range periods {
		if i > 0 {
			times = binary.BigEndian.AppendUint64(times, uint64(periods[i-1].until.Unix()))
			indexes = append(indexes, byte(i))
		}
		summer := byte(0)
		if p.summer {
			summer = 1
		}
		types = binary.BigEndian.AppendUint32(types, uint32(int32(p.offset/time.Second)))
		types = append(types, summer, byte(len(names)))
		names = append(append(names, p.name...), 0)
	}
	// The block in 32 bits, which is not read, is left empty. Neither has any
	// indicator or leap second.
	file := []byte("TZif3" + strings.Repeat("\x00", 15+6*4) + "TZif3" + strings.Repeat("\x00", 15+3*4))
	for _, count := range []int{len(indexes), len(periods), len(names)} {
		file = binary.BigEndian.AppendUint32(file, uint32(count))
	}
	zone, err := time.LoadLocationFromTZData(rule, slices.Concat(file, times, indexes, types, names, []byte("\n"+rule+"\n")))
	must(t, err)
	return zone
}

func inZone(zone *time.Location) func(*camera.Spec) {
	return func(s *camera.Spec) { s.Zone = zone }
}

// wantAt checks the camera's local time at an instant of the host.
func wantAt(t testing.TB, c *camera.Camera, host time.Time, want string) {
	t.Helper()
	if got := c.At(host).Format("2006-01-02T15:04:05Z07:00"); got != want {
		t.Errorf("At(%v) = %s, want %s", host, got, want)
	}
}

func TestSetClock_Offset(t *testing.T) {
	atToday(t, func(t *testing.T) {
		c := newCamera(t)
		seen := watch(c)
		now := time.Now()
		if got := c.At(now); !got.Equal(now) || got.Location() != time.UTC {
			t.Errorf("At(%v) = %v at the start", now, got)
		}
		must(t, c.SetClock(now.Add(time.Hour), camera.Clock{}))
		if got := c.At(now); !got.Equal(now.Add(time.Hour)) {
			t.Errorf("At(%v) = %v, want an hour more", now, got)
		}
		time.Sleep(90 * time.Minute)
		if got := c.At(time.Now()); !got.Equal(now.Add(150 * time.Minute)) {
			t.Errorf("after 90 minutes, At() = %v, want %v", got, now.Add(150*time.Minute))
		}

		// No time leaves the clock as it goes.
		must(t, c.SetClock(time.Time{}, camera.Clock{Zone: "EST5"}))
		wantAt(t, c, today, "2026-12-25T06:00:00-05:00")
		// Back, and by a time in another zone.
		must(t, c.SetClock(time.Date(1970, 1, 1, 1, 0, 0, 0, time.FixedZone("", 3600)), camera.Clock{}))
		wantAt(t, c, time.Now(), "1969-12-31T19:00:00-05:00")
		must(t, c.SetClock(time.Date(2099, 12, 31, 23, 59, 59, 0, time.UTC), camera.Clock{}))
		wantAt(t, c, time.Now(), "2099-12-31T18:59:59-05:00")
		seen.want(t)
	})
}

func TestSetClock_NTP(t *testing.T) {
	atToday(t, func(t *testing.T) {
		c := newCamera(t)
		hour := time.Now().Add(time.Hour)
		must(t, c.SetClock(hour, camera.Clock{}))
		before := snapshot(t, c)
		refused(t, c, before, c.SetClock(hour, camera.Clock{Zone: "EST5", NTP: true}), camera.ErrNoNTPServer)
		if got := c.At(today); !got.Equal(hour) {
			t.Errorf("At() = %v, want %v", got, hour)
		}

		must(t, c.UpdateNetwork(func(n *camera.Network) error { n.NTP.FromDHCP = true; return nil }))
		// The time has no meaning then, even one that would be refused.
		must(t, c.SetClock(time.Date(1950, 1, 1, 0, 0, 0, 0, time.UTC), camera.Clock{NTP: true}))
		if got := c.At(today); !got.Equal(today) || !c.Clock().NTP {
			t.Errorf("on NTP, At(%v) = %v, Clock() = %+v", today, got, c.Clock())
		}
		must(t, c.SetClock(time.Time{}, camera.Clock{}))
		if got := c.At(today); !got.Equal(today) || c.Clock().NTP {
			t.Errorf("off NTP, At(%v) = %v, Clock() = %+v", today, got, c.Clock())
		}

		must(t, c.UpdateNetwork(func(n *camera.Network) error {
			n.NTP = camera.NTP{Servers: []string{"ntp.lan"}}
			return nil
		}))
		must(t, c.SetClock(hour, camera.Clock{NTP: true}))
		if got := c.At(today); !got.Equal(today) {
			t.Errorf("on NTP, At(%v) = %v", today, got)
		}
	})
}

func TestSetClock_Refused(t *testing.T) {
	atToday(t, func(t *testing.T) {
		c := newCamera(t)
		must(t, c.UpdateNetwork(fillNetwork))
		must(t, c.SetClock(time.Now().Add(time.Hour), camera.Clock{Zone: parisZone, DaylightSavings: true}))
		before := snapshot(t, c)
		other := camera.Clock{Zone: "EST5EDT"}
		for _, at := range []time.Time{
			time.Unix(-1, 0),
			time.Date(1, 1, 1, 0, 0, 1, 0, time.UTC),
			time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC),
			time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC),
			// 2100 in UTC, and not yet there.
			time.Date(2099, 12, 31, 23, 0, 0, 0, time.FixedZone("", -3600)),
		} {
			refused(t, c, before, c.SetClock(at, other), camera.ErrBadTime)
		}
		for _, zone := range []string{
			"UTC", "Europe/Paris", "GMT", "Z", "0", "AB1", " UTC0", "UTC0 ", "UTC0\n", "\nUTC0", "UTC0\x00", "UTC 0",
			":UTC0", "É1", "ÉÉÉ1", "UTC0x", "UTC+", "UTC--1", "UTC1:", "UTC1:60", "UTC1:00:60", "UTC1:0", "UTC123", "UTC1.5",
			"<A>1", "<A B>1", "<UTC1", "UTC>1", "<>1", "<ABC>",
			"CET-1CEST,", "CET-1CEST,M3.5.0", "CET-1CEST,M3.5.0,", "CET-1CEST,garbage", "CET-1CEST,M3.5.0,M10.5.0/3x",
			"CET-1CEST,M13.5.0,M10.5.0", "CET-1CEST,M3.6.0,M10.5.0", "CET-1CEST,M3.0.0,M10.5.0", "CET-1CEST,M3.5.7,M10.5.0",
			"CET-1CEST,J0,J365", "CET-1CEST,J1,J366", "CET-1CEST,0,366", "CET-1CEST;M3.5.0,M10.5.0",
			"CET-1CEST,M3.5.0,M10.5.0/169", "CET-1CEST,M3.5.0,M10.5.0,M11.1.0", "CET-1,M3.5.0,M10.5.0",
			// Beyond a day, which Go accepts; the last by the hour that summer adds.
			"ABC25", "ABC-25", "ABC24:00:01", "ABC-24:30", "ABC99", "ABC0DEF25", "ABC0DEF-24:01", "ABC-24DEF", "ABC-23:30DEF",
			strings.Repeat("A", 64) + "0",
			"CET-1CEST,M3.5.0,M10.5.0/3" + strings.Repeat(" ", 1<<16),
		} {
			err := c.SetClock(time.Now(), camera.Clock{Zone: zone})
			if err == nil {
				t.Fatalf("the zone %.100q was accepted", zone)
			}
			refused(t, c, before, err, camera.ErrBadTimeZone)
			if len(err.Error()) > 300 {
				t.Errorf("an error of %d bytes", len(err.Error()))
			}
		}
	})
}

func TestSetClock_Zone(t *testing.T) {
	const winter, summer = "2026-01-15T12:00:00Z", "2026-07-15T12:00:00Z"
	for _, tc := range []struct {
		zone                    string
		winter, summer, ignored string // in summer, ignored without DaylightSavings
	}{
		{"UTC0", winter, summer, summer},
		{"UTC+0", winter, summer, summer},
		{"CET-1",
			"2026-01-15T13:00:00+01:00", "2026-07-15T13:00:00+01:00", "2026-07-15T13:00:00+01:00"},
		{parisZone, "2026-01-15T13:00:00+01:00", "2026-07-15T14:00:00+02:00", "2026-07-15T13:00:00+01:00"},
		{"CET-1CEST-2:00:00,M3.5.0/2,M10.5.0/3:00",
			"2026-01-15T13:00:00+01:00", "2026-07-15T14:00:00+02:00", "2026-07-15T13:00:00+01:00"},
		{"CET-1CEST",
			"2026-01-15T13:00:00+01:00", "2026-07-15T14:00:00+02:00", "2026-07-15T13:00:00+01:00"},
		{"CET-1CEST,J60,J300",
			"2026-01-15T13:00:00+01:00", "2026-07-15T14:00:00+02:00", "2026-07-15T13:00:00+01:00"},
		{"CET-1CEST,59,299/25",
			"2026-01-15T13:00:00+01:00", "2026-07-15T14:00:00+02:00", "2026-07-15T13:00:00+01:00"},
		{"EST5EDT,M3.2.0,M11.1.0",
			"2026-01-15T07:00:00-05:00", "2026-07-15T08:00:00-04:00", "2026-07-15T07:00:00-05:00"},
		{"<+0530>-5:30",
			"2026-01-15T17:30:00+05:30", "2026-07-15T17:30:00+05:30", "2026-07-15T17:30:00+05:30"},
		// Of Greenland, whose change falls on the evening before.
		{"<-02>2<-01>,M3.5.0/-1,M10.5.0/0",
			"2026-01-15T10:00:00-02:00", "2026-07-15T11:00:00-01:00", "2026-07-15T10:00:00-02:00"},
		// Of the southern half, where summer is in January.
		{"AEST-10AEDT,M10.1.0,M4.1.0/3",
			"2026-01-15T23:00:00+11:00", "2026-07-15T22:00:00+10:00", "2026-07-15T22:00:00+10:00"},
		{"ABC24",
			"2026-01-14T12:00:00-24:00", "2026-07-14T12:00:00-24:00", "2026-07-14T12:00:00-24:00"},
		{"ABC-24:00:00",
			"2026-01-16T12:00:00+24:00", "2026-07-16T12:00:00+24:00", "2026-07-16T12:00:00+24:00"},
		{"ABC-23DEF",
			"2026-01-16T11:00:00+23:00", "2026-07-16T12:00:00+24:00", "2026-07-16T11:00:00+23:00"},
		{strings.Repeat("A", 63) + "0", winter, summer, summer},
	} {
		t.Run(tc.zone, func(t *testing.T) {
			atToday(t, func(t *testing.T) {
				c := newCamera(t)
				january := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
				july := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)
				set := func(clock, want camera.Clock) {
					t.Helper()
					must(t, c.SetClock(time.Time{}, clock))
					if got := c.Clock(); got != want {
						t.Errorf("Clock() = %+v, want %+v", got, want)
					}
				}
				on, off := camera.Clock{Zone: tc.zone, DaylightSavings: true}, camera.Clock{Zone: tc.zone}
				set(on, on)
				wantAt(t, c, january, tc.winter)
				wantAt(t, c, july, tc.summer)
				set(camera.Clock{}, off) // the zone stays
				wantAt(t, c, july, tc.ignored)
				set(camera.Clock{DaylightSavings: true}, on)
				wantAt(t, c, july, tc.summer)
				set(off, off)
				wantAt(t, c, july, tc.ignored)
			})
		})
	}
}

func TestClock_OfTheSpec(t *testing.T) {
	summer := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		zone *time.Location
		want camera.Clock
		at   string // in summer

		ignored string // the same without DaylightSavings, when it differs
	}{
		{"none", nil, camera.Clock{Zone: "UTC0"}, "2026-07-15T12:00:00Z", ""},
		{"UTC", time.UTC, camera.Clock{Zone: "UTC0"}, "2026-07-15T12:00:00Z", ""},
		{"Paris", zoneOf(t, parisZone), camera.Clock{Zone: parisZone, DaylightSavings: true},
			"2026-07-15T14:00:00+02:00", "2026-07-15T13:00:00+01:00"},
		{"New York", zoneOf(t, "EST5EDT,M3.2.0,M11.1.0"),
			camera.Clock{Zone: "EST5EDT,M3.2.0,M11.1.0", DaylightSavings: true},
			"2026-07-15T08:00:00-04:00", "2026-07-15T07:00:00-05:00"},
		// In winter there: nothing to ignore.
		{"Sydney", zoneOf(t, "AEST-10AEDT,M10.1.0,M4.1.0/3"),
			camera.Clock{Zone: "AEST-10AEDT,M10.1.0,M4.1.0/3", DaylightSavings: true},
			"2026-07-15T22:00:00+10:00", ""},
		{"Lord Howe", zoneOf(t, "<+1030>-10:30<+11>-11,M10.1.0,M4.1.0"),
			camera.Clock{Zone: "<+1030>-10:30<+11>-11,M10.1.0,M4.1.0", DaylightSavings: true},
			"2026-07-15T22:30:00+10:30", ""},
		// The law there has the time of summer as the standard one, and what POSIX calls
		// summer time is then that of winter. The files of some systems, as of Ubuntu
		// 24.04, have it the usual way.
		{"Dublin, by the law", zoneOf(t, "IST-1GMT0,M10.5.0,M3.5.0/1"),
			camera.Clock{Zone: "IST-1GMT0,M10.5.0,M3.5.0/1", DaylightSavings: true},
			"2026-07-15T13:00:00+01:00", ""},
		{"Dublin, the usual way", zoneOf(t, "GMT0IST,M3.5.0/1,M10.5.0"),
			camera.Clock{Zone: "GMT0IST,M3.5.0/1,M10.5.0", DaylightSavings: true},
			"2026-07-15T13:00:00+01:00", "2026-07-15T12:00:00Z"},
		{"a summer time of the same offset", zoneOf(t, "ABC-1DEF-1,M3.5.0,M10.5.0/3"),
			camera.Clock{Zone: "ABC-1DEF-1,M3.5.0,M10.5.0/3", DaylightSavings: true},
			"2026-07-15T13:00:00+01:00", ""},
		{"Kolkata", zoneOf(t, "IST-5:30"), camera.Clock{Zone: "IST-5:30"}, "2026-07-15T17:30:00+05:30", ""},
		{"Kathmandu", zoneOf(t, "<+0545>-5:45"), camera.Clock{Zone: "<+0545>-5:45"},
			"2026-07-15T17:45:00+05:45", ""},
		{"to the second", time.FixedZone("ABC", -(3600 + 2)), camera.Clock{Zone: "ABC1:00:02"},
			"2026-07-15T10:59:58-01:00", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			atToday(t, func(t *testing.T) {
				c := newCamera(t, inZone(tc.zone))
				if got := c.Clock(); got != tc.want {
					t.Errorf("Clock() = %+v, want %+v", got, tc.want)
				}
				wantAt(t, c, summer, tc.at)
				must(t, c.SetClock(time.Time{}, camera.Clock{}))
				wantAt(t, c, summer, cmp.Or(tc.ignored, tc.at))
				must(t, c.SetClock(time.Time{}, camera.Clock{Zone: "EST5"}))
				must(t, c.SetClock(time.Time{}, tc.want)) // what was read at the start
				wantAt(t, c, summer, tc.at)
			})
		})
	}
}

// The rules of Cairo cannot be written as this program does: the change falls at
// the end of a day. The string is then the offset of the day, and the clock
// itself stays right until a client sets another zone.
func TestClock_WithoutARule(t *testing.T) {
	cairo := zoneOf(t, "EET-2EEST,M4.5.5/0,M10.5.4/24")
	atToday(t, func(t *testing.T) {
		c := newCamera(t, inZone(cairo))
		first := camera.Clock{Zone: "EET-2"}
		if got := c.Clock(); got != first {
			t.Fatalf("Clock() = %+v, want %+v", got, first)
		}
		summer := time.Date(2027, 7, 15, 12, 0, 0, 0, time.UTC)
		const right = "2027-07-15T15:00:00+03:00"
		wantAt(t, c, summer, right)
		must(t, c.SetClock(time.Time{}, first)) // what a client read, it sends back
		wantAt(t, c, summer, right)
		must(t, c.SetClock(time.Time{}, camera.Clock{}))
		wantAt(t, c, summer, right)
		must(t, c.SetClock(time.Time{}, camera.Clock{DaylightSavings: true}))
		wantAt(t, c, summer, right)
		must(t, c.SetClock(time.Time{}, camera.Clock{Zone: "EET-2:00"}))
		wantAt(t, c, summer, "2027-07-15T14:00:00+02:00")
		must(t, c.SetClock(time.Time{}, first))
		wantAt(t, c, summer, right)
	})
}

// The clock goes by the zone of the Spec itself, which knows more than its rules
// of today: in 2005 summer began in April in New York.
func TestAt_ByTheZoneOfTheSpec(t *testing.T) {
	april := time.Date(2005, 4, 3, 7, 0, 0, 0, time.UTC)
	c := newCamera(t, inZone(zoneOf(t, "EST5EDT,M3.2.0,M11.1.0", period{april, "EST", -5 * time.Hour, false})))
	wantAt(t, c, time.Date(2005, 3, 20, 12, 0, 0, 0, time.UTC), "2005-03-20T07:00:00-05:00")
}

// Summer begins in Israel on the Friday before the last Sunday of March, which
// POSIX writes as a Thursday at hour 26. From 2030 to 2040 it is the fourth
// Friday each time, which is not the rule.
func TestClock_RuleByChance(t *testing.T) {
	at(t, time.Date(2030, 4, 25, 0, 0, 0, 0, time.UTC), func(t *testing.T) {
		want := camera.Clock{Zone: "IDT-3"}
		if got := newCamera(t, inZone(zoneOf(t, "IST-2IDT,M3.4.4/26,M10.5.0"))).Clock(); got != want {
			t.Errorf("Clock() = %+v, want %+v", got, want)
		}
	})
}

// A zone whose changes all fall on the days and the hours of Paris, and that is
// not on its time: now, or in a summer to come.
func TestClock_AlmostARule(t *testing.T) {
	march, october := time.Date(2027, 3, 28, 1, 0, 0, 0, time.UTC), time.Date(2027, 10, 31, 1, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		zone *time.Location
		want string
	}{
		{"another time now", zoneOf(t, parisZone, period{march, "ABC", 5 * time.Hour, false}), "ABC-5"},
		{"two hours more in summer from 2028 on", zoneOf(t, "CET-1CEST-3,M3.5.0,M10.5.0/4",
			period{march, "CET", time.Hour, false}, period{october, "CEST", 2 * time.Hour, true}), "CET-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			atToday(t, func(t *testing.T) {
				if got, want := newCamera(t, inZone(tc.zone)).Clock(), (camera.Clock{Zone: tc.want}); got != want {
					t.Errorf("Clock() = %+v, want %+v", got, want)
				}
			})
		})
	}
}

// Before Go 1.27.5, Time.ZoneBounds ends a leap year a day early, for a zone that
// goes by its rule. What it gave then is written here, since the release that runs
// the test may be a later one.
func TestNextBound(t *testing.T) {
	newYear := time.Date(2029, 1, 1, 0, 0, 0, 0, time.UTC)
	early := newYear.Add(-24 * time.Hour)
	for _, tc := range []struct {
		name          string
		at, end, want time.Time
	}{
		{"an end where it is asked", early, early, newYear},
		{"an end before", early.Add(10 * time.Hour), early, newYear},
		{"an end before, asked at the last instant", newYear.Add(-time.Nanosecond), early, newYear},
		{"a day early, but after", early.Add(-time.Nanosecond), early, early},
		{"the true end", early.Add(10 * time.Hour), newYear, newYear},
		{"no end", early, time.Time{}, time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := camera.NextBound(tc.at, tc.end); !got.Equal(tc.want) {
				t.Errorf("NextBound(%v, %v) = %v, want %v", tc.at, tc.end, got, tc.want)
			}
		})
	}

	// And what this release gives.
	for _, at := range []time.Time{early, early.Add(10 * time.Hour)} {
		_, end := at.In(zoneOf(t, parisZone)).ZoneBounds()
		if got := camera.NextBound(at, end); !got.Equal(newYear) {
			t.Errorf("NextBound(%v, %v) = %v, want %v", at, end, got, newYear)
		}
	}
}

// zones gives the time zones of the machine, from both of its databases. That of
// Go is compact: it has the rule of the years to come alone, and Time.ZoneBounds
// then stops at the end of each year, where nothing changes. That of the system
// lists every change until 2037.
func zones(t *testing.T, each func(database, name string, data []byte)) {
	t.Helper()
	root, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		t.Skipf("no Go to ask for its time zones: %v", err)
	}
	archive, err := zip.OpenReader(filepath.Join(strings.TrimSpace(string(root)), "lib", "time", "zoneinfo.zip"))
	if err != nil {
		t.Skipf("no time zones: %v", err)
	}
	defer func() {
		if err := archive.Close(); err != nil {
			t.Error(err)
		}
	}()
	system := 0
	for _, f := range archive.File {
		if f.FileInfo().IsDir() {
			continue
		}
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
		each("Go", f.Name, data)
		if data, err := os.ReadFile(filepath.Join("/usr/share/zoneinfo", f.Name)); err == nil {
			system++
			each("the system", f.Name, data)
		}
	}
	if system == 0 {
		t.Log("the system has no time zones: those of Go alone were read")
	}
}

// edges are the instants, in the years after start, where the time of zone may
// change, each with the second before.
func edges(zone *time.Location, start time.Time, years int) []time.Time {
	var all []time.Time
	for t := start.In(zone); ; {
		_, end := t.ZoneBounds()
		end = camera.NextBound(t, end)
		if end.IsZero() || end.After(start.AddDate(years, 0, 0)) {
			return all
		}
		all = append(all, end.Add(-time.Second), end)
		t = end
	}
}

// Every zone of the world is written with its rules, but for a few whose changes
// fall on hour 24 or before midnight: these are written with their offset.
func TestClock_EveryZone(t *testing.T) {
	const (
		years = 5
		few   = 20 // 12 of the 598 zones of Go 1.27.5
	)
	all := map[string][]*time.Location{}
	zones(t, func(database, name string, data []byte) {
		zone, err := time.LoadLocationFromTZData(name, data)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		all[database] = append(all[database], zone)
	})
	for database, zones := range all {
		check := func(t *testing.T) {
			start := time.Now()
			var without []string
			for _, zone := range zones {
				clock := newCamera(t, inZone(zone)).Clock()
				other := newCamera(t)
				must(t, other.SetClock(time.Time{}, clock))
				differs := func(at time.Time) bool {
					_, want := at.In(zone).Zone()
					_, got := other.At(at).Zone()
					return got != want
				}
				if differs(start) {
					t.Errorf("%v, of %s: %q gives another time on %v", zone, database, clock.Zone, start)
				}
				all := append(edges(zone, start, years), edges(other.At(start).Location(), start, years)...)
				i := slices.IndexFunc(all, differs)
				if i < 0 {
					continue
				}
				if clock.DaylightSavings || strings.Contains(clock.Zone, ",") {
					t.Errorf("%v, of %s: %q gives another time at %v", zone, database, clock.Zone, all[i])
				}
				without = append(without, zone.String())
			}
			if len(without) > few {
				t.Errorf("%d zones of %s are written without their rules: %v", len(without), database, without)
			}
			t.Logf("on %v, %d zones of %s, %d without their rules: %v", start, len(zones), database, len(without), without)
		}
		// In winter, in summer, and in another year.
		at(t, today, check)
		at(t, today.AddDate(0, 7, 0), check)
		at(t, today.AddDate(3, 4, 0), check)
	}
}

// Whatever a client sends as a zone, no time is more than a day from UTC.
func FuzzZone(f *testing.F) {
	for _, zone := range []string{
		"UTC0", parisZone, "CET-1CEST", "EST5EDT,M3.2.0,M11.1.0", "<+0530>-5:30", "<-02>2<-01>,M3.5.0/-1,M10.5.0/0",
		"ABC0DEF,J1/-167,J365/167", "ABC0DEF,0,365", "ABC0DEF,M1.1.0,M1.1.0", "ABC-24DEF",
		"ABC25", "UTC0\n", "?0", "<???>0", "",
	} {
		f.Add(zone, today.Unix(), true)
		f.Add(zone, int64(math.MinInt64), false)
	}
	c := newCamera(f)
	f.Fuzz(func(t *testing.T, zone string, seconds int64, daylight bool) {
		clock := camera.Clock{Zone: zone, DaylightSavings: daylight}
		if err := c.SetClock(time.Time{}, clock); err != nil {
			return
		}
		if got := c.Clock(); zone != "" && got != clock {
			t.Fatalf("Clock() = %+v, want %+v", got, clock)
		}
		at := time.Unix(seconds, 0)
		got := c.At(at)
		if name, offset := got.Zone(); offset < -24*3600 || offset > 24*3600 || name == "?" {
			t.Fatalf("with %q, At(%v) = %v", zone, at, got)
		}
		if !got.Equal(at) {
			t.Fatalf("with %q, At(%v) = %v, another instant", zone, at, got)
		}
	})
}
