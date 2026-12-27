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

package scene_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"
	_ "time/tzdata" // for a machine without zones

	"github.com/ontavu/cams-mock/internal/config"
	"github.com/ontavu/cams-mock/internal/scene"
)

const (
	kindRule     = `want vehicle, person, animal, motion or digital-input`
	lastsRule    = `want a duration as "3s", or two as ["3s", "8s"]`
	lengthRule   = `want a duration as "3s", from 100ms to 1h0m0s, in whole milliseconds`
	everyRule    = `want a duration as "3s", from 1s to 1h0m0s, in whole milliseconds`
	hourRule     = `want "HH:MM", 00:00 to 23:59; a window until midnight ends at 00:00`
	dayRule      = `want mon, tue, wed, thu, fri, sat or sun`
	zoneRule     = `want a zone of the IANA database, as UTC or Europe/Paris`
	policyRule   = `want an object with activities and timezone`
	activityRule = `want an object with kind, lasts and when`
	windowRule   = `want an object with days, from, to, and per_hour or every`
)

// location is a zone whose rules are the same in every database, for the dates of
// the tests.
func location(t testing.TB, name string) *time.Location {
	t.Helper()
	zone, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return zone
}

// parse reads a policy named "mine".
func parse(t testing.TB, raw string, zone *time.Location) *scene.Policy {
	t.Helper()
	p, err := scene.Parse("mine", json.RawMessage(raw), zone)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func builtin(t testing.TB, name string, zone *time.Location) *scene.Policy {
	t.Helper()
	p, ok := scene.Builtin(name, zone)
	if !ok {
		t.Fatalf("no policy %q", name)
	}
	return p
}

// when is a policy of one activity with these windows.
func when(windows ...string) string { return policy(activity(`"1s"`, windows...)) }

// lasting is a policy of one activity, every two minutes.
func lasting(lasts string) string { return policy(activity(lasts, `{"every":"2m"}`)) }

// activity is one of a policy, with its lasts and its windows.
func activity(lasts string, windows ...string) string {
	return `{"kind":"vehicle","lasts":` + lasts + `,"when":[` + strings.Join(windows, ",") + `]}`
}

// policy is one with these activities.
func policy(activities ...string) string {
	return `{"activities":[` + strings.Join(activities, ",") + `]}`
}

// minutes gives windows of a minute, one after the other from noon.
func minutes(n int) []string {
	var all []string
	for i := range n {
		start := time.Date(2027, time.January, 6, 12, i, 0, 0, time.UTC)
		all = append(all, fmt.Sprintf(`{"from":%q,"to":%q,"every":"1m"}`,
			start.Format("15:04"), start.Add(time.Minute).Format("15:04")))
	}
	return all
}

// repeated is a policy of n activities that are the same.
func repeated(n int, activity string) string { return policy(slices.Repeat([]string{activity}, n)...) }

// refusal is a policy that is refused, and what is said of it after its name.
type refusal struct{ raw, says string }

func refusals() []refusal {
	const first = "activity 1, vehicle: "
	const window = first + "window 1: "
	all := []refusal{
		{`{`, `unexpected EOF: ` + policyRule},
		{`[]`, `[]: ` + policyRule},
		{`"quiet"`, `"quiet": ` + policyRule},
		{`{"activities":[]} {}`, `something follows its JSON value`},
		{`{"activities":[]}]`, `something follows its JSON value`},
		{`{"activities":[],"colour":"red"}`, `json: unknown field "colour": ` + policyRule},
		{`{}`, `no activities: want a list, [] when nothing happens`},
		{`null`, `null: ` + policyRule},
		{`{"activities":null}`, `no activities: want a list, [] when nothing happens`},
		{`{"activities":{}}`, `activities {}: want a list`},
		{`{"timezone":3,"activities":[]}`, `timezone 3: want a string`},
		{`{"timezone":"","activities":[]}`, `timezone "": ` + zoneRule},
		{`{"timezone":"Local","activities":[]}`, `timezone "Local": ` + zoneRule},
		{`{"timezone":"Mars","activities":[]}`, `timezone "Mars": ` + zoneRule + `: unknown time zone Mars`},
		{repeated(33, activity(`"1s"`, `{"every":"1h"}`)), `33 activities: want at most 32`},

		{`{"activities":[null]}`, `activity 1: null: ` + activityRule},
		{policy(activity(`"1s"`, `{"every":"1h"}`), `null`), `activity 2: null: ` + activityRule},
		{policy(activity(`"1s"`, `{"every":"1h"}`), `3`), `activity 2: 3: ` + activityRule},
		{`{"activities":[{"kind":"animal","colour":"red"}]}`,
			`activity 1, animal: json: unknown field "colour": ` + activityRule},
		{`{"activities":[{"colour":"red","kind":"animal"}]}`,
			`activity 1, animal: json: unknown field "colour": ` + activityRule},
		{`{"activities":[{"colour":"red"}]}`, `activity 1: json: unknown field "colour": ` + activityRule},
		{`{"activities":[{}]}`, `activity 1: no kind: ` + kindRule},
		{`{"activities":[{"kind":null}]}`, `activity 1: no kind: ` + kindRule},
		{`{"activities":[{"kind":"car"}]}`, `activity 1: kind "car": ` + kindRule},
		{`{"activities":[{"kind":"Vehicle"}]}`, `activity 1: kind "Vehicle": ` + kindRule},
		{`{"activities":[{"kind":3}]}`, `activity 1: kind 3: ` + kindRule},
		{`{"activities":[{"kind":"person","when":[{"per_hour":1}]}]}`, `activity 1, person: no lasts: ` + lastsRule},
		{`{"activities":[{"kind":"person","lasts":null}]}`, `activity 1, person: no lasts: ` + lastsRule},
		{`{"activities":[{"kind":"motion","lasts":"1s"}]}`, `activity 1, motion: no window: want one at least in when`},
		{`{"activities":[{"kind":"motion","lasts":"1s","when":null}]}`, `activity 1, motion: no window: want one at least in when`},
		{when(), first + `no window: want one at least in when`},
		{when(minutes(65)...), first + `65 windows: want at most 64`},
		{when(slices.Repeat([]string{`{"every":"never"}`}, 65)...), first + `65 windows: want at most 64`},
		{`{"activities":[{"kind":"digital-input","lasts":"1s","when":{"per_hour":1}}]}`,
			`activity 1, digital-input: when {"per_hour":1}: want a list`},

		{lasting(`["3s"]`), first + `lasts ["3s"]: ` + lastsRule},
		{lasting(`[]`), first + `lasts []: ` + lastsRule},
		{lasting("[\"3s\",\n \"4s\", \"5s\"]"), first + `lasts ["3s", "4s", "5s"]: ` + lastsRule},
		{lasting(`["3s", null, "8s"]`), first + `lasts ["3s", null, "8s"]: ` + lastsRule},
		{lasting(`[null]`), first + `lasts [null]: ` + lastsRule},
		{lasting(`[null,"3s"]`), first + `lasts null: ` + lengthRule},
		{lasting(`["3s",null]`), first + `lasts null: ` + lengthRule},
		{lasting(`["8s","3s"]`), first + `lasts ["8s","3s"]: want the lower bound first`},
		{lasting(`["99ms","3s"]`), first + `lasts "99ms": ` + lengthRule},
		{lasting(`["3s","1h1ms"]`), first + `lasts "1h1ms": ` + lengthRule},
		{lasting(`["3s",8]`), first + `lasts 8: ` + lengthRule},
	}
	for _, value := range []string{`"99ms"`, `"1h1ms"`, `"100.5ms"`, `"-3s"`, `"3"`, `""`, `3`, `{}`, `true`} {
		all = append(all, refusal{lasting(value), first + `lasts ` + value + `: ` + lengthRule})
	}

	all = append(all,
		refusal{when(`"always"`), window + `"always": ` + windowRule},
		refusal{when(`null`), window + `null: ` + windowRule},
		refusal{when(`{"days":["mon"],"every":"1m"}`, `null`), first + `window 2: null: ` + windowRule},
		refusal{when(`{"every":"1s","colour":"red"}`), window + `json: unknown field "colour": ` + windowRule},
		refusal{when(`{"every":"10s","per_hour":3}`), window + `per_hour and every: want one of them`},
		refusal{when(`{}`), window + `neither per_hour nor every: want one of them`},
		refusal{when(`{"every":null,"per_hour":null}`), window + `neither per_hour nor every: want one of them`},
		refusal{`{"activities":[{"kind":"person","lasts":"1s","when":[{"per_hour":1}]},{"kind":"vehicle","lasts":"1s","when":[` +
			`{"to":"01:00","from":"00:00","per_hour":3600},{"from":"02:00","to":"03:00","per_hour":0.1},` +
			`{"from":"04:00","to":"05:00","per_hour":4000}]}]}`,
			`activity 2, vehicle: window 3: per_hour 4000: want over 0, up to 3600`},
		refusal{when(`{"days":["mon"],"every":"1m"}`, `{"per_hour":-1}`), first + `window 2: per_hour -1: want over 0, up to 3600`},
		refusal{when(`{"from":"06:00","per_hour":1}`), window + `from without to: want both, or neither for all day`},
		refusal{when(`{"from":null,"to":"06:00","per_hour":1}`), window + `to without from: want both, or neither for all day`},
		refusal{when(`{"from":"06:00","to":"06:00","per_hour":1}`),
			window + `from and to are both "06:00": leave them out for all day`},
		refusal{when(`{"days":"mon","per_hour":1}`), window + `days "mon": want a list`},
		refusal{when(`{"days":[],"per_hour":1}`), window + `days []: want one at least, or no days for every day`},
		refusal{when(`{"days":[null],"per_hour":1}`), window + `days: null: ` + dayRule},
		refusal{when(`{"days":["mon","tue","mon"],"per_hour":1}`), window + `days: "mon" is given twice`},
	)
	for _, value := range []string{`3600.001`, `-0.5`, `1e400`, `-1e400`} {
		all = append(all, refusal{when(`{"per_hour":` + value + `}`), window + `per_hour ` + value + `: want over 0, up to 3600`})
	}
	for _, value := range []string{`"20"`, `[20]`, `true`} {
		all = append(all, refusal{when(`{"per_hour":` + value + `}`), window + `per_hour ` + value + `: want a number`})
	}
	for _, value := range []string{`0`, `0.0`, `-0`, `1e-400`} {
		all = append(all, refusal{when(`{"per_hour":` + value + `}`),
			window + `per_hour ` + value + `: leave the window out for nothing to happen in it`})
	}
	for _, value := range []string{`"999ms"`, `"1h1s"`, `"1.0005s"`, `"-10s"`, `"often"`, `10`} {
		all = append(all, refusal{when(`{"every":` + value + `}`), window + `every ` + value + `: ` + everyRule})
	}
	for _, value := range []string{
		`"24:00"`, `"6:00"`, `"06:0"`, `"06:60"`, `"0600"`, `"06:00:00"`, `" 6:00"`, `"6:000"`, `""`, `6`,
	} {
		all = append(all,
			refusal{when(`{"from":` + value + `,"to":"07:00","per_hour":1}`), window + `from ` + value + `: ` + hourRule},
			refusal{when(`{"from":"07:00","to":` + value + `,"per_hour":1}`), window + `to ` + value + `: ` + hourRule})
	}
	for _, value := range []string{`"Mon"`, `"monday"`, `""`, `1`, `["mon"]`, `null`} {
		all = append(all, refusal{when(`{"days":["sun",` + value + `],"per_hour":1}`), window + `days: ` + value + `: ` + dayRule})
	}
	for _, pair := range overlaps {
		if pair.at != "" {
			all = append(all, refusal{when(pair.a, pair.b), first + `window 2: it overlaps window 1, both hold ` + pair.at})
		}
	}
	for _, whole := range wholes {
		if whole.says != "" {
			all = append(all, refusal(whole))
		}
	}
	return all
}

func TestParse_Refused(t *testing.T) {
	for _, tc := range refusals() {
		t.Run(tc.raw[:min(len(tc.raw), 100)], func(t *testing.T) {
			p, err := scene.Parse("mine", json.RawMessage(tc.raw), nil)
			if !errors.Is(err, scene.ErrBadPolicy) {
				t.Fatalf("error %v, want %q", err, scene.ErrBadPolicy)
			}
			if p != nil {
				t.Error("a policy with an error")
			}
			if want := `bad event policy "mine": ` + tc.says; err.Error() != want {
				t.Errorf("it says  %s\nand not %s", err, want)
			}
		})
	}
}

// A value may be of any length, and what an error quotes of it may not.
func TestParse_ShortErrors(t *testing.T) {
	long := strings.Repeat("x", 100_000)
	for _, raw := range []string{
		`"` + long + `"`, lasting(`"` + long + `"`), lasting(`["1s","` + long + `","1s"]`),
		when(`{"per_hour":1` + strings.Repeat("0", 100_000) + `}`), when(`{"days":["` + long + `"],"per_hour":1}`),
	} {
		_, err := scene.Parse(long, json.RawMessage(raw), nil)
		if !errors.Is(err, scene.ErrBadPolicy) || len(err.Error()) > 400 {
			t.Errorf("%.40s: %.1000v", raw, err)
		}
	}
}

func TestParse_NameTaken(t *testing.T) {
	for _, name := range scene.Builtins() {
		p, err := scene.Parse(name, json.RawMessage(`{"activities":[]}`), nil)
		want := `bad event policy "` + name + `": a policy built in has this name: want another`
		if p != nil || !errors.Is(err, scene.ErrBadPolicy) || err.Error() != want {
			t.Errorf("Parse(%q) = %v, %v, want %q", name, p, err, want)
		}
	}
}

// The name separates policies in the draw, and shows in messages and logs.
func TestParse_BadName(t *testing.T) {
	const quiet = `{"activities":[]}`
	for name, quoted := range map[string]string{
		"": `""`, "\x00": `"\x00"`, "a\x00b": `"a\x00b"`, "mine\n": `"mine\n"`, "\x7f": `"\x7f"`, "a\u0085": `"a\u0085"`,
	} {
		p, err := scene.Parse(name, json.RawMessage(quiet), nil)
		want := `bad event policy ` + quoted + `: want a name, with no control character in it`
		if p != nil || !errors.Is(err, scene.ErrBadPolicy) || err.Error() != want {
			t.Errorf("Parse(%q) = %v, %v, want %s", name, p, err, want)
		}
	}
	for _, name := range []string{"m", " ", "my street", "Entrée", "通り", "a/b\"c"} {
		if _, err := scene.Parse(name, json.RawMessage(quiet), nil); err != nil {
			t.Error(err)
		}
	}
}

const (
	tooMany = ` activities an hour, adding up the busiest window of each activity: want at most 3600`
	tooLong = ` activities under way at once, counting each at its busiest window and its longest lasts:` +
		` want at most 32, with fewer an hour or shorter ones`
)

// wholes are policies that are within the limits of the whole, or at them, and some
// that pass them by little, with what is said then.
var wholes = []struct{ raw, says string }{
	{policy(activity(`"1s"`, `{"per_hour":3600}`)), ``},
	{policy(activity(`"1s"`, `{"per_hour":1800}`), activity(`"1s"`, `{"per_hour":1800}`)), ``},
	{policy(activity(`"1s"`, `{"per_hour":1800}`), activity(`"1s"`, `{"per_hour":1800.001}`)), `3600.001` + tooMany},
	{policy(activity(`"1s"`, `{"every":"2s"}`), activity(`"1s"`, `{"every":"2s"}`)), ``},
	{policy(activity(`"1s"`, `{"every":"2s"}`), activity(`"1s"`, `{"every":"1.999s"}`)), `3600.90045` + tooMany},
	{policy(activity(`"1s"`, `{"every":"2s"}`), activity(`"1s"`, `{"per_hour":1800}`)), ``},
	{policy(activity(`"1s"`, `{"every":"2s"}`), activity(`"1s"`, `{"per_hour":1801}`)), `3601` + tooMany},
	{repeated(2, activity(`"1s"`, `{"per_hour":3600}`)), `7200` + tooMany},
	{repeated(32, activity(`"1h"`, `{"every":"1s"}`)), `115200` + tooMany},
	// The busiest window of an activity counts, of either sort, and no other.
	{policy(activity(`"1s"`, `{"days":["mon"],"per_hour":3000}`, `{"days":["tue"],"per_hour":2000}`, `{"days":["wed"],"every":"2s"}`),
		activity(`"1s"`, `{"days":["mon"],"every":"10s"}`, `{"days":["tue"],"every":"6s"}`, `{"days":["wed"],"per_hour":500}`)), ``},
	{policy(activity(`"1s"`, `{"days":["mon"],"per_hour":3000}`, `{"days":["tue"],"every":"2s"}`),
		activity(`"1s"`, `{"days":["mon"],"per_hour":10}`, `{"days":["tue"],"every":"5s"}`)), `3720` + tooMany},
	// It does not matter that they are busy at different hours.
	{policy(activity(`"1s"`, `{"from":"06:00","to":"07:00","per_hour":2000}`),
		activity(`"1s"`, `{"from":"18:00","to":"19:00","per_hour":2000}`)), `4000` + tooMany},

	{policy(activity(`"32s"`, `{"per_hour":3600}`)), ``},
	{policy(activity(`"32.001s"`, `{"per_hour":3600}`)), `32.001` + tooLong},
	{policy(activity(`"32s"`, `{"every":"1s"}`)), ``},
	{policy(activity(`"33s"`, `{"every":"1s"}`)), `33` + tooLong},
	{policy(activity(`"1h"`, `{"per_hour":32}`)), ``},
	{policy(activity(`"1h"`, `{"per_hour":32.5}`)), `32.5` + tooLong},
	{policy(activity(`"1h"`, `{"per_hour":16}`), activity(`"160s"`, `{"every":"10s"}`)), ``},
	{policy(activity(`"1h"`, `{"per_hour":16}`), activity(`"161s"`, `{"every":"10s"}`)), `32.1` + tooLong},
	{policy(activity(`["1s","320s"]`, `{"every":"10s"}`)), ``},
	{policy(activity(`["1s","321s"]`, `{"every":"10s"}`)), `32.1` + tooLong},
	{policy(activity(`["10s","1h"]`, `{"per_hour":60}`)), `60` + tooLong}, // though some 30 are, most of the time

	// Met exactly, though the sum of the floats is a little over: 13 every 13 s are
	// 3600 an hour, and one every 7 s for 224 s is 32 at once.
	{repeated(13, activity(`"1s"`, `{"every":"13s"}`)), ``},
	{policy(activity(`"224s"`, `{"every":"7s"}`)), ``},

	// What is wrong with one activity comes first.
	{policy(activity(`"1h"`, `{"every":"1s"}`), activity(`"1h"`, `{"every":"1s"}`), activity(`"2h"`, `{"every":"1s"}`)),
		`activity 3, vehicle: lasts "2h": ` + lengthRule},
}

func TestParse_Whole(t *testing.T) {
	for _, tc := range wholes {
		if tc.says != "" {
			continue // one of the refusals
		}
		if _, err := scene.Parse("mine", json.RawMessage(tc.raw), nil); err != nil {
			t.Errorf("%.300s: %v", tc.raw, err)
		}
	}
}

// overlaps are pairs of windows, with the first minute that both hold, if any.
var overlaps = []struct{ a, b, at string }{
	{`{"per_hour":1}`, `{"per_hour":2}`, "sun 00:00"},
	{`{"per_hour":1}`, `{"days":["tue"],"from":"12:34","to":"12:35","every":"1m"}`, "tue 12:34"},
	{`{"from":"06:00","to":"09:00","per_hour":1}`, `{"from":"08:59","to":"10:00","per_hour":1}`, "sun 08:59"},
	{`{"from":"06:00","to":"09:00","per_hour":1}`, `{"from":"09:00","to":"06:00","per_hour":1}`, ""},
	{`{"from":"06:00","to":"09:01","per_hour":1}`, `{"from":"09:00","to":"06:00","per_hour":1}`, "sun 09:00"},
	{`{"from":"06:00","to":"09:00","per_hour":1}`, `{"from":"09:00","to":"06:01","per_hour":1}`, "sun 06:00"},
	{`{"days":["mon"],"per_hour":1}`, `{"days":["tue"],"per_hour":1}`, ""},
	{`{"days":["mon","wed"],"per_hour":1}`, `{"days":["tue","wed"],"per_hour":1}`, "wed 00:00"},
	// Across midnight, a window goes on into the next day.
	{`{"days":["sat"],"from":"22:00","to":"05:00","per_hour":1}`,
		`{"days":["sun"],"from":"04:00","to":"06:00","per_hour":1}`, "sun 04:00"},
	{`{"days":["sat"],"from":"22:00","to":"05:00","per_hour":1}`,
		`{"days":["sun"],"from":"05:00","to":"06:00","per_hour":1}`, ""},
	{`{"days":["sat"],"from":"22:00","to":"05:00","per_hour":1}`,
		`{"days":["sat"],"from":"04:00","to":"06:00","per_hour":1}`, ""},
	{`{"days":["sat"],"from":"22:00","to":"00:00","per_hour":1}`, `{"days":["sun"],"per_hour":1}`, ""},
	{`{"days":["sat"],"from":"22:00","to":"00:01","per_hour":1}`, `{"days":["sun"],"per_hour":1}`, "sun 00:00"},
	// The week ends for some on Saturday, for others on Sunday: neither matters.
	{`{"days":["sun"],"from":"22:00","to":"05:00","per_hour":1}`,
		`{"days":["mon"],"from":"00:00","to":"06:00","per_hour":1}`, "mon 00:00"},
	{`{"days":["sun"],"from":"22:00","to":"05:00","per_hour":1}`,
		`{"days":["mon"],"from":"05:00","to":"06:00","per_hour":1}`, ""},
}

func TestParse_Overlap(t *testing.T) {
	for _, tc := range overlaps {
		for _, raw := range []string{when(tc.a, tc.b), when(tc.b, tc.a)} {
			_, err := scene.Parse("mine", json.RawMessage(raw), nil)
			if tc.at == "" && err != nil {
				t.Errorf("%s: %v", raw, err)
			}
			if tc.at != "" && (err == nil || !strings.HasSuffix(err.Error(), "both hold "+tc.at)) {
				t.Errorf("%s: %v, want an overlap at %s", raw, err, tc.at)
			}
		}
	}
	// The places are those of the list.
	_, err := scene.Parse("mine", json.RawMessage(when(`{"days":["mon"],"every":"1m"}`, `{"days":["tue"],"every":"1m"}`,
		`{"days":["fri"],"every":"1m"}`, `{"days":["thu"],"from":"23:00","to":"01:00","every":"1m"}`)), nil)
	want := `bad event policy "mine": activity 1, vehicle: window 4: it overlaps window 3, both hold fri 00:00`
	if err == nil || err.Error() != want {
		t.Errorf("error %v, want %s", err, want)
	}
	// Two activities have nothing to do with each other.
	parse(t, `{"activities":[{"kind":"person","lasts":"1s","when":[{"per_hour":1}]},
		{"kind":"person","lasts":"1s","when":[{"per_hour":1}]}]}`, nil)
}

// The limits of what is accepted, by what starts in an hour.
func TestParse_Limits(t *testing.T) {
	noon := time.Date(2027, time.January, 6, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		raw    string
		starts int
		length time.Duration
	}{
		{`{"activities":[]}`, 0, 0},
		{` { "timezone" : "UTC", "activities" : [ ] } `, 0, 0},
		{when(`{"every":"1s"}`), 3600, time.Second},
		{when(`{"every":"1.001s"}`), 3597, time.Second},
		{when(`{"every":"1h"}`), 1, time.Second},
		{lasting(`"100ms"`), 30, 100 * time.Millisecond},
		{lasting(`"1h"`), 30, time.Hour},
		{lasting(`["1.5s","1.5s"]`), 30, 1500 * time.Millisecond},
		{lasting(`["100ms","100ms"]`), 30, 100 * time.Millisecond},
		{lasting(`["1h","60m"]`), 30, time.Hour},
		{repeated(32, activity(`"1s"`, `{"every":"1h"}`)), 32, time.Second},
		{when(minutes(64)...), 60, time.Second},
		{when(`{"from":"11:59","to":"12:01","every":"1s"}`), 60, time.Second},
		{when(`{"from":"12:59","to":"00:00","every":"1s"}`), 60, time.Second},
		{when(`{"from":"23:59","to":"12:01","every":"1s"}`), 60, time.Second},
		// Both sorts of window in one activity.
		{when(`{"from":"12:00","to":"12:30","every":"1m"}`, `{"from":"13:00","to":"14:00","per_hour":3600}`), 30, time.Second},
	} {
		got := parse(t, tc.raw, nil).Starting("a", noon, noon.Add(time.Hour))
		if len(got) != tc.starts {
			t.Errorf("%.100s: %d activities, want %d", tc.raw, len(got), tc.starts)
		}
		for _, a := range got {
			if length := a.End.Sub(a.Start); length != tc.length {
				t.Errorf("%.100s: one lasts %v, want %v", tc.raw, length, tc.length)
				break
			}
		}
	}
	for rate, bounds := range map[string][2]int{"3600": {3400, 3800}, "36e2": {3400, 3800}, "0.001": {0, 1}} {
		got := len(parse(t, when(`{"per_hour":`+rate+`}`), nil).Starting("a", noon, noon.Add(time.Hour)))
		if got < bounds[0] || got > bounds[1] {
			t.Errorf("at %s an hour, %d activities, want %v", rate, got, bounds)
		}
	}
}

// A field that is null is as if absent, for the draw too.
func TestParse_Null(t *testing.T) {
	const plain = `{"activities":[
		{"kind":"animal","lasts":["1s","2s"],"when":[{"days":["wed"],"per_hour":60},{"days":["thu"],"every":"1m"}]},
		{"kind":"person","lasts":"1s","when":[{"every":"1h"}]}]}`
	const nulls = `{"timezone":null,"activities":[
		{"kind":"animal","lasts":["1s","2s"],"when":[
			{"days":["wed"],"from":null,"to":null,"every":null,"per_hour":60},
			{"days":["thu"],"per_hour":null,"every":"1m"}]},
		{"kind":"person","lasts":"1s","when":[{"days":null,"every":"1h"}]}]}`
	from := time.Date(2027, time.January, 6, 0, 0, 0, 0, time.UTC)
	want := parse(t, plain, nil).Starting("a", from, from.AddDate(0, 0, 3))
	if len(want) < 1440 {
		t.Fatalf("%d activities", len(want))
	}
	if got := parse(t, nulls, nil).Starting("a", from, from.AddDate(0, 0, 3)); !slices.Equal(got, want) {
		t.Errorf("with nulls, %d other activities, want %d", len(got), len(want))
	}
}

func TestKinds(t *testing.T) {
	p := parse(t, `{"activities":[`+
		`{"kind":"motion","lasts":"1s","when":[{"per_hour":1}]},{"kind":"digital-input","lasts":"1s","when":[{"per_hour":1}]},`+
		`{"kind":"person","lasts":"1s","when":[{"per_hour":1}]},{"kind":"motion","lasts":"2s","when":[{"per_hour":1}]},`+
		`{"kind":"animal","lasts":"1s","when":[{"per_hour":1}]},{"kind":"vehicle","lasts":"1s","when":[{"per_hour":1}]}]}`, nil)
	want := []scene.Kind{scene.Motion, scene.DigitalInput, scene.Person, scene.Animal, scene.Vehicle}
	got := p.Kinds()
	if !slices.Equal(got, want) {
		t.Fatalf("Kinds() = %q, want %q", got, want)
	}
	got[0] = "other"
	if got := p.Kinds(); !slices.Equal(got, want) {
		t.Errorf("Kinds() = %q once the slice it gave is written to, want %q", got, want)
	}
	if got := builtin(t, "quiet", nil).Kinds(); len(got) != 0 {
		t.Errorf("quiet has %q", got)
	}
}

func TestBuiltins(t *testing.T) {
	want := []string{"city-street", "front-door", "quiet", "rural-road", "steady"}
	if got := scene.Builtins(); !slices.Equal(got, want) {
		t.Errorf("Builtins() = %q, want %q", got, want)
	}
	for _, name := range []string{"", "Quiet", "mine"} {
		if p, ok := scene.Builtin(name, nil); p != nil || ok {
			t.Errorf("Builtin(%q) = %v, %t", name, p, ok)
		}
	}
}

// builtinFile is builtin.json, read as the file of --config, which it is written as.
func builtinFile(t testing.TB) map[string]json.RawMessage {
	t.Helper()
	cfg, err := config.Load(config.Options{
		Cameras: []string{"a"}, File: "builtin.json", Interface: "lo", Timezone: "UTC", InsecureNoAuth: true,
		HTTPPort: 8081, RTSPPort: 8554, RTPPort: 8000,
	}, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	return cfg.Policies
}

// A user copies a policy built in, and gives it another name.
func TestBuiltins_Copied(t *testing.T) {
	policies := builtinFile(t)
	if len(policies) != len(scene.Builtins()) {
		t.Errorf("%d policies in the file, want %d", len(policies), len(scene.Builtins()))
	}
	for name, raw := range policies {
		p, err := scene.Parse("my-"+name, raw, nil)
		if err != nil {
			t.Error(err)
			continue
		}
		if got, want := p.Kinds(), builtin(t, name, nil).Kinds(); !slices.Equal(got, want) {
			t.Errorf("a copy of %s has %q, want %q", name, got, want)
		}
	}
}

// The policies built in are those of the design, number by number: the draw over a
// month cannot tell 90 activities an hour from 95.
func TestBuiltins_Written(t *testing.T) {
	type windowSpec struct {
		Days     []string
		From, To string
		PerHour  float64 `json:"per_hour"`
		Every    string
	}
	type activitySpec struct {
		Kind  scene.Kind
		Lasts any // a string, or a list of two
		When  []windowSpec
	}
	type policySpec struct {
		Timezone   string
		Activities []activitySpec
	}
	written := builtinFile(t)
	hours := func(from, to string, perHour float64) windowSpec {
		return windowSpec{From: from, To: to, PerHour: perHour}
	}
	for name, want := range map[string]policySpec{
		"quiet": {},
		"rural-road": {Activities: []activitySpec{
			{scene.Vehicle, []any{"3s", "8s"}, []windowSpec{
				hours("06:00", "09:00", 20), hours("09:00", "21:00", 8), hours("21:00", "06:00", 0.5)}},
			{scene.Animal, []any{"5s", "30s"}, []windowSpec{hours("22:00", "05:00", 0.3)}},
			{scene.Person, []any{"10s", "40s"}, []windowSpec{{Days: []string{"sat", "sun"}, From: "10:00", To: "18:00", PerHour: 1}}},
		}},
		"city-street": {Activities: []activitySpec{
			{scene.Vehicle, []any{"2s", "6s"}, []windowSpec{
				hours("07:00", "10:00", 240), hours("10:00", "16:00", 150), hours("16:00", "20:00", 280),
				hours("20:00", "00:00", 90), hours("00:00", "07:00", 20)}},
			{scene.Person, []any{"5s", "20s"}, []windowSpec{hours("07:00", "20:00", 60), hours("20:00", "07:00", 6)}},
		}},
		"front-door": {Activities: []activitySpec{
			{scene.Person, []any{"10s", "60s"}, []windowSpec{hours("08:00", "20:00", 0.5)}},
			{scene.DigitalInput, "1s", []windowSpec{hours("08:00", "20:00", 0.3)}},
		}},
		"steady": {Activities: []activitySpec{{scene.Vehicle, "4s", []windowSpec{{Every: "10s"}}}}},
	} {
		var got policySpec
		if err := json.Unmarshal(written[name], &got); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got, want := fmt.Sprintf("%+v", got), fmt.Sprintf("%+v", want); got != want {
			t.Errorf("%s is written\n%s\nwant\n%s", name, got, want)
		}
	}
}

// lastsOf gives the bounds of what the activities of each kind last, read from a
// policy that was accepted.
func lastsOf(t *testing.T, raw []byte) map[scene.Kind][2]time.Duration {
	t.Helper()
	var policy struct {
		Activities []struct {
			Kind  scene.Kind
			Lasts any
		}
	}
	if err := json.Unmarshal(raw, &policy); err != nil {
		t.Fatal(err)
	}
	bounds := map[scene.Kind][2]time.Duration{}
	for _, a := range policy.Activities {
		values, isPair := a.Lasts.([]any)
		if !isPair {
			values = []any{a.Lasts}
		}
		for _, value := range values {
			d, err := time.ParseDuration(fmt.Sprint(value))
			if err != nil {
				t.Fatal(err)
			}
			b, seen := bounds[a.Kind]
			if !seen {
				b = [2]time.Duration{d, d}
			}
			bounds[a.Kind] = [2]time.Duration{min(b[0], d), max(b[1], d)}
		}
	}
	return bounds
}

// checkActivities checks what is true of any activities between two instants.
func checkActivities(all []scene.Activity, lasts map[scene.Kind][2]time.Duration, from, to time.Time) error {
	for i, a := range all {
		bounds, known := lasts[a.Kind]
		length := a.End.Sub(a.Start)
		switch {
		case !known || length < bounds[0] || length > bounds[1]:
			return fmt.Errorf("%+v lasts %v, want %v", a, length, bounds)
		case a.Start.Before(from) || !a.Start.Before(to):
			return fmt.Errorf("%+v does not start between %v and %v", a, from, to)
		case i > 0 && a.Start.Before(all[i-1].Start):
			return fmt.Errorf("%+v comes after %+v", a, all[i-1])
		case a.Start.Nanosecond()%1e6 != 0 || a.End.Nanosecond()%1e6 != 0:
			return fmt.Errorf("%+v is not cut to the millisecond", a)
		case a.Start.Location() != time.UTC || a.End.Location() != time.UTC:
			return fmt.Errorf("%+v is not in UTC", a)
		}
	}
	return nil
}

func FuzzParse(f *testing.F) {
	for _, raw := range builtinFile(f) {
		f.Add([]byte(raw), "lab-1", int64(1_800_000_000_000))
		f.Add([]byte(raw), "", int64(-1))
	}
	for _, tc := range refusals() {
		f.Add([]byte(tc.raw), "lab-1", int64(0))
	}
	f.Add([]byte(when(`{"per_hour":3600}`)), "a", int64(-62_135_596_800_000))
	f.Add([]byte(lasting(`["100ms","1h"]`)), "a", int64(1))
	for _, millis := range []int64{math.MinInt64, math.MaxInt64, math.MaxInt64 / 2, 253_402_300_800_000 - 1} { // the last in 9999
		f.Add([]byte(mixed), "a", millis)
	}
	f.Add([]byte(``), "", int64(0))
	f.Fuzz(func(t *testing.T, raw []byte, camera string, millis int64) {
		p, err := scene.Parse("mine", raw, nil)
		if err != nil {
			if p != nil || !errors.Is(err, scene.ErrBadPolicy) {
				t.Fatalf("Parse() = %v, %v", p, err)
			}
			return
		}
		lasts := lastsOf(t, raw)
		// Not in the first hour that UnixMilli can tell: Next looks back by an hour at
		// most, where the beats have no count of milliseconds to go by.
		from := time.UnixMilli(max(millis, math.MinInt64+time.Hour.Milliseconds())).UTC()
		to := from.Add(90 * time.Minute)
		starting := p.Starting(camera, from, to)
		if err := checkActivities(starting, lasts, from, to); err != nil {
			t.Fatal(err)
		}
		if err := checkActivities(p.Active(camera, to), lasts, to.Add(-time.Hour), to.Add(1)); err != nil {
			t.Fatal(err)
		}
		next := p.Next(camera, from)
		if !next.After(from) || next.After(from.Add(time.Hour)) {
			t.Fatalf("Next(%v) = %v", from, next)
		}
		for _, a := range starting {
			if a.Start.After(from) && a.Start.Before(next) {
				t.Fatalf("Next(%v) = %v, and %+v starts before", from, next, a)
			}
		}
	})
}
