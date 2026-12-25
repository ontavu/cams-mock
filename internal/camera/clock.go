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

package camera

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ontavu/cams-go-utils/utils"
)

// What a change of the clock is refused with.
const (
	ErrBadTimeZone = utils.ConstError("bad time zone")
	ErrBadTime     = utils.ConstError("bad date or time")
	ErrNoNTPServer = utils.ConstError("no NTP server is defined")
)

const (
	maxZoneLen = 64 // bytes
	maxOffset  = 24 * time.Hour

	// The years a clock can be set to, in UTC: an offset from the host's is a
	// time.Duration, which spans 292 years.
	firstYear, lastYear = 1970, 2099

	// ruleYears is how far a zone is looked at to find its rules, and to check them:
	// until the days of the week fall on the same dates again. In fewer years, two
	// rules may give the same days.
	ruleYears = 28

	// noName is the name of the only zone that a file made by tzif has of its own.
	noName = "?"
)

// Clock is what SetSystemDateAndTime sets beside the time, and
// GetSystemDateAndTime reads back: ONVIF Core sections 8.3.6 and 8.3.7.
type Clock struct {
	// Zone is a time zone as POSIX writes it, IEEE 1003.1 section 8.3:
	// CET-1CEST,M3.5.0,M10.5.0/3.
	Zone string

	// DaylightSavings is whether the summer time in Zone, if any, applies.
	DaylightSavings bool

	// NTP is whether the time comes from a server. It is then that of the host.
	NTP bool
}

// clock is the state behind Clock.
type clock struct {
	offset        time.Duration // from the host's clock
	zone          zone
	daylight, ntp bool
}

// Clock is the setting of the camera's clock.
func (c *Camera) Clock() Clock {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := c.state.clock
	return Clock{Zone: k.zone.posix, DaylightSavings: k.daylight, NTP: k.ntp}
}

// At is the time that the camera's own clock shows when the host's shows host,
// in the camera's time zone.
func (c *Camera) At(host time.Time) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := c.state.clock
	location := k.zone.full
	if !k.daylight {
		location = k.zone.standard
	}
	return host.Add(k.offset).In(location)
}

// SetClock sets the camera's clock to t, from where it goes on, and its zone. A
// zero t leaves the time as it goes, and an empty Zone leaves the zone. With NTP
// the time is the host's, and t has no meaning.
func (c *Camera) SetClock(t time.Time, setting Clock) error {
	return c.update(func(s *state) ([]Change, error) {
		next := clock{offset: s.clock.offset, zone: s.clock.zone, daylight: setting.DaylightSavings, ntp: setting.NTP}
		switch setting.Zone {
		case "", next.zone.posix:
		case c.home.posix:
			next.zone = c.home
		default:
			var err error
			if next.zone, err = readZone(setting.Zone); err != nil {
				return nil, err
			}
		}
		year := t.UTC().Year()
		switch {
		case setting.NTP:
			if !s.network.NTP.configured() {
				return nil, ErrNoNTPServer
			}
			next.offset = 0
		case t.IsZero():
		case year < firstYear || year > lastYear:
			return nil, fmt.Errorf("%w: the year %d: want %d to %d", ErrBadTime, year, firstYear, lastYear)
		default:
			next.offset = time.Until(t)
		}
		s.clock = next
		return nil, nil
	})
}

// zone is a time zone, with and without its summer time.
type zone struct {
	posix          string
	summer         bool // it has a summer time in posix
	full, standard *time.Location
}

// zonePattern is the form of a zone in IEEE 1003.1 section 8.3: a name and an
// offset, then what there is of summer time, its name, its offset and its two
// rules. The numbers are checked by the time package, which reads them. The hour
// of a rule may have a sign, as in the edition of 2024 and in the IANA database.
var zonePattern = func() *regexp.Regexp {
	const (
		name   = `(?:[A-Za-z]{3,}|<[A-Za-z0-9+-]{3,}>)`
		clock  = `[0-9]{1,2}(?::[0-9]{2}){0,2}`
		offset = `[+-]?` + clock
		hour   = `[+-]?[0-9]{1,3}(?::[0-9]{2}){0,2}`
		rule   = `,(?:J?[0-9]{1,3}|M[0-9]{1,2}\.[0-9]\.[0-9])(?:/` + hour + `)?`
	)
	return regexp.MustCompile(`^(` + name + offset + `)(?:(` + name + `)(` + offset + `)?(?:` + rule + rule + `)?)?$`)
}()

// readZone reads a zone that a client wrote.
func readZone(posix string) (zone, error) {
	bad := fmt.Errorf("%w: %s: want one of POSIX, as CET-1CEST,M3.5.0,M10.5.0/3, at most a day from UTC",
		ErrBadTimeZone, quote(posix))
	if len(posix) > maxZoneLen {
		return zone{}, bad
	}
	parts := zonePattern.FindStringSubmatch(posix)
	if parts == nil {
		return zone{}, bad
	}
	standardPart, summerName, summerOffset := parts[1], parts[2], parts[3]
	z := zone{posix: posix, summer: summerName != "", full: loadZone(posix), standard: loadZone(standardPart)}
	if z.full == nil || z.standard == nil {
		return zone{}, bad
	}
	// Go takes offsets of up to a week.
	offset := offsetOf(z.standard)
	if offset.Abs() > maxOffset {
		return zone{}, bad
	}
	if z.summer {
		// An hour more, unless it says otherwise.
		if offset += time.Hour; summerOffset != "" {
			offset = offsetOf(loadZone(summerName + summerOffset))
		}
		if offset.Abs() > maxOffset {
			return zone{}, bad
		}
	}
	return z, nil
}

// offsetOf is the offset of a zone that has a single one.
func offsetOf(fixed *time.Location) time.Duration {
	_, seconds := time.Unix(0, 0).In(fixed).Zone()
	return time.Duration(seconds) * time.Second
}

// loadZone has the time package read a zone of POSIX, which it does for the end
// of a time zone file. It gives nil when the time package cannot: the zone of the
// file itself is then left in force.
func loadZone(posix string) *time.Location {
	location, err := time.LoadLocationFromTZData(posix, tzif(posix))
	if err != nil {
		return nil
	}
	if name, _ := time.Unix(0, 0).In(location).Zone(); name == noName {
		return nil
	}
	return location
}

// tzif is a time zone file, RFC 9636 section 3, whose footer is posix and which
// has nothing else to say: no transition, and one zone, which it has to have.
func tzif(posix string) []byte {
	block := slices.Concat(
		[]byte("TZif3"), make([]byte, 15), // version 3, as the format asks for hours beyond a day
		make([]byte, 4*4), // no indicator, leap second nor transition
		[]byte{0, 0, 0, 1, 0, 0, 0, byte(len(noName) + 1)}, // one zone, and the size of its name
		make([]byte, 6), // the zone: no offset, not summer time, its name the first
		[]byte(noName), []byte{0},
	)
	return slices.Concat(block, block, []byte("\n"+posix+"\n")) // once in 32 bits, once in 64
}

// homeZone is the zone of a Spec. It goes by location itself, and by the rules
// that posixOf found in it only without summer time.
func homeZone(location *time.Location, now time.Time) (zone, error) {
	home, err := readZone(posixOf(location, now))
	if err != nil {
		return zone{}, err
	}
	home.full = location
	if !home.summer {
		home.standard = location
	}
	return home, nil
}

// posixOf writes a zone as POSIX does, from its changes in the years after now.
// When these follow no rule that it can write, it writes the offset of now alone.
func posixOf(location *time.Location, now time.Time) string {
	now = now.In(location)
	name, offset := posixName(now)
	fixed := name + posixTime(-offset)
	changes := changesAfter(now)
	var summer, winter []time.Time
	for _, t := range changes {
		if t.IsDST() {
			summer = append(summer, t)
		} else {
			winter = append(winter, t)
		}
	}
	if len(summer) == 0 || len(winter) == 0 {
		return fixed
	}
	name, standard := posixName(winter[0])
	summerName, daylight := posixName(summer[0])
	posix := name + posixTime(-standard) + summerName
	if daylight != standard+int(time.Hour/time.Second) { // the default
		posix += posixTime(-daylight)
	}
	posix += "," + rule(summer, standard) + "," + rule(winter, daylight)
	// The rules were guessed from a few of the changes: they have to give them all.
	written := loadZone(posix)
	if written == nil || !sameTime(now, now.In(written)) ||
		!slices.EqualFunc(changes, changesAfter(now.In(written)), sameTime) {
		return fixed
	}
	return posix
}

// sameTime tells whether two times are one instant, and show it alike.
func sameTime(a, b time.Time) bool {
	_, x := a.Zone()
	_, y := b.Zone()
	return a.Equal(b) && x == y
}

// changesAfter are the instants after now where the zone of now changes its
// offset, or goes to or from summer time. Time.ZoneBounds has others: it stops at
// the end of each year too, where the rule of the years to come is all it has.
func changesAfter(now time.Time) []time.Time {
	var changes []time.Time
	last := now.AddDate(ruleYears, 0, 0)
	for t := now; ; {
		_, end := t.ZoneBounds()
		next := nextBound(t, end)
		if next.IsZero() || next.After(last) {
			return changes
		}
		_, before := t.Zone()
		if _, after := next.Zone(); after != before || next.IsDST() != t.IsDST() {
			changes = append(changes, next)
		}
		t = next
	}
}

// nextBound is the end of the zone in force at t, from the end that
// Time.ZoneBounds gives, zero when there is none. Before Go 1.27.5, that counts 365
// days in every year of a zone that goes by its rule: on the last day of a leap
// year the end is not after t, and the true one, that of the year, is 24 hours
// later. Whoever walks from one end to the next would stay there for ever.
//
// It has no use left once go.mod asks for Go 1.27.5 or later.
func nextBound(t, end time.Time) time.Time {
	if end.IsZero() || end.After(t) {
		return end
	}
	return end.Add(24 * time.Hour)
}

// rule writes the day of the year and the hour at which all of changes fall, in
// the time that was in force until then, before, in seconds from UTC. It takes
// them to be on one day of the week, in one week of a month: the caller checks.
// The fifth week is the last to POSIX, and one that always is the last is the
// fifth in some of the ruleYears.
func rule(changes []time.Time, before int) string {
	var t time.Time
	week := 0
	for _, change := range changes {
		t = change.UTC().Add(time.Duration(before) * time.Second)
		week = max(week, (t.Day()-1)/7+1)
	}
	text := fmt.Sprintf("M%d.%d.%d", t.Month(), week, t.Weekday())
	if hour := posixTime(t.Hour()*3600 + t.Minute()*60 + t.Second()); hour != "2" { // the default
		text += "/" + hour
	}
	return text
}

// posixName is the name of the zone in force at t, in brackets unless it is of
// letters alone, and its offset in seconds east of UTC, where POSIX counts them
// west.
func posixName(t time.Time) (name string, offset int) {
	name, offset = t.Zone()
	if strings.ContainsAny(name, "+-0123456789") {
		name = "<" + name + ">"
	}
	return name, offset
}

// posixTime writes seconds as hours, with minutes and seconds if there are any.
func posixTime(seconds int) string {
	sign := ""
	if seconds < 0 {
		sign, seconds = "-", -seconds
	}
	text := fmt.Sprintf("%s%d:%02d:%02d", sign, seconds/3600, seconds/60%60, seconds%60)
	return strings.TrimSuffix(strings.TrimSuffix(text, ":00"), ":00")
}
