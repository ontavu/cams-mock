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
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ontavu/cams-mock/internal/scene"
)

// mixed has what the policies built in lack: activities of an hour, two that start
// together, and both sorts of window in one activity.
const mixed = `{"activities":[
	{"kind":"motion","lasts":["100ms","1h"],"when":[{"per_hour":4}]},
	{"kind":"digital-input","lasts":"1h","when":[{"every":"45m"}]},
	{"kind":"vehicle","lasts":["1s","20s"],"when":[
		{"from":"00:00","to":"07:00","every":"21s"},
		{"from":"07:00","to":"13:00","per_hour":100},
		{"from":"13:00","to":"00:00","every":"1m"}]},
	{"kind":"person","lasts":"3s","when":[{"days":["wed","thu"],"every":"1m"}]}
]}`

// beats has two activities that start by a beat, on fractions of a second, and last
// for a length that is drawn.
const beats = `{"activities":[
	{"kind":"vehicle","lasts":["2s","9s"],"when":[{"every":"1.5s"}]},
	{"kind":"animal","lasts":["100ms","5s"],"when":[{"every":"3.5s"}]}
]}`

// uneven are activities of an hour and others of 100 ms, that start by chance and by a
// beat. The long ones come often enough to be met among the others.
var uneven = []string{
	activity(`"1h"`, `{"per_hour":2}`), activity(`"1h"`, `{"every":"40m"}`),
	activity(`"100ms"`, `{"per_hour":6}`), activity(`"100ms"`, `{"every":"10m"}`),
}

// instant reads a time of 2027 as clocks show it in a zone, with or without seconds.
func instant(t testing.TB, zone *time.Location, text string) time.Time {
	t.Helper()
	text = "2027-" + text
	at, err := time.ParseInLocation("2006-01-02 15:04:05"[:len(text)], text, zone)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

// The policies built in that go by chance have, over 30 days, the rates they are
// written with, and nothing outside of their hours.
func TestBuiltin_Rates(t *testing.T) {
	t.Parallel()
	const everyDay, weekend = "sun mon tue wed thu fri sat", "sun sat"
	type rate struct {
		kind     scene.Kind
		days     string
		from, to int     // hours of the day; the end is before the start across midnight
		perHour  float64 // wanted
		within   float64 // of it, in proportion
	}
	paris := location(t, "Europe/Paris")
	from := instant(t, paris, "01-04 00:00")
	to := from.AddDate(0, 0, 30)
	for _, tc := range []struct {
		policy string
		lasts  map[scene.Kind][2]time.Duration
		rates  []rate
	}{
		{"rural-road", map[scene.Kind][2]time.Duration{
			scene.Vehicle: {3 * time.Second, 8 * time.Second},
			scene.Animal:  {5 * time.Second, 30 * time.Second},
			scene.Person:  {10 * time.Second, 40 * time.Second},
		}, []rate{
			{scene.Vehicle, everyDay, 6, 9, 20, 0.1},
			{scene.Vehicle, everyDay, 9, 21, 8, 0.1},
			{scene.Vehicle, everyDay, 21, 6, 0.5, 0.3},
			{scene.Animal, everyDay, 22, 5, 0.3, 0.4},
			{scene.Person, weekend, 10, 18, 1, 0.4},
		}},
		{"city-street", map[scene.Kind][2]time.Duration{
			scene.Vehicle: {2 * time.Second, 6 * time.Second},
			scene.Person:  {5 * time.Second, 20 * time.Second},
		}, []rate{
			{scene.Vehicle, everyDay, 7, 10, 240, 0.05},
			{scene.Vehicle, everyDay, 10, 16, 150, 0.05},
			{scene.Vehicle, everyDay, 16, 20, 280, 0.05},
			{scene.Vehicle, everyDay, 20, 0, 90, 0.05},
			{scene.Vehicle, everyDay, 0, 7, 20, 0.05},
			{scene.Person, everyDay, 7, 20, 60, 0.05},
			{scene.Person, everyDay, 20, 7, 6, 0.1},
		}},
		{"front-door", map[scene.Kind][2]time.Duration{
			scene.Person:       {10 * time.Second, time.Minute},
			scene.DigitalInput: {time.Second, time.Second},
		}, []rate{
			{scene.Person, everyDay, 8, 20, 0.5, 0.3},
			{scene.DigitalInput, everyDay, 8, 20, 0.3, 0.3},
		}},
	} {
		t.Run(tc.policy, func(t *testing.T) {
			all := builtin(t, tc.policy, paris).Starting("lab-1", from, to)
			if err := checkActivities(all, tc.lasts, from, to); err != nil {
				t.Fatal(err)
			}
			known := 0
			for _, r := range tc.rates {
				within := func(at time.Time) bool {
					at = at.In(paris)
					hour := at.Hour()
					inHours := hour >= r.from && hour < r.to
					if r.to <= r.from {
						inHours = hour >= r.from || hour < r.to
					}
					return inHours && strings.Contains(r.days, strings.ToLower(at.Format("Mon")))
				}
				hours, count := 0.0, 0.0
				for hour := from; hour.Before(to); hour = hour.Add(time.Hour) {
					if within(hour) {
						hours++
					}
				}
				var shortest, longest time.Duration
				for _, a := range all {
					if a.Kind != r.kind || !within(a.Start) {
						continue
					}
					length := a.End.Sub(a.Start)
					if count == 0 {
						shortest, longest = length, length
					}
					shortest, longest = min(shortest, length), max(longest, length)
					count++
				}
				known += int(count)
				if got := count / hours; got < r.perHour*(1-r.within) || got > r.perHour*(1+r.within) {
					t.Errorf("%s from %d to %d: %.2f an hour, want %v", r.kind, r.from, r.to, got, r.perHour)
				}
				// Drawn over the whole range, and evenly enough to come near both ends.
				bounds := tc.lasts[r.kind]
				if near := (bounds[1] - bounds[0]) / 8; shortest > bounds[0]+near || longest < bounds[1]-near {
					t.Errorf("%s from %d to %d: lasts %v to %v, want %v", r.kind, r.from, r.to, shortest, longest, bounds)
				}
			}
			if known != len(all) {
				t.Errorf("%d activities outside of the hours", len(all)-known)
			}
		})
	}
}

// The traffic of a camera is the same for ever: whoever changes it breaks what
// others wrote down of it. These were computed by another program, in another
// language, from the description of the draw.
func TestGolden(t *testing.T) {
	type golden struct {
		kind   scene.Kind
		start  string
		length int // milliseconds
		id     uint32
	}
	paris := location(t, "Europe/Paris")
	for _, tc := range []struct {
		policy   string
		from, to string // in Paris
		want     []golden
	}{
		{"rural-road", "01-09 03:00", "01-09 04:00", []golden{ // a Saturday
			{scene.Vehicle, "02:13:50.195", 6717, 0x9336b7d5},
			{scene.Animal, "02:40:28.323", 8102, 0x4323c954},
		}},
		{"rural-road", "01-09 12:00", "01-09 13:00", []golden{
			{scene.Vehicle, "11:03:26.334", 3116, 0xffc532fe},
			{scene.Vehicle, "11:05:10.771", 4522, 0xc50e0887},
			{scene.Person, "11:15:40.475", 36931, 0xd10e5994},
			{scene.Vehicle, "11:18:29.387", 5591, 0xc0dfc9d4},
			{scene.Vehicle, "11:20:41.476", 5275, 0xdbf2c12f},
			{scene.Vehicle, "11:22:48.960", 4961, 0xa5f1715b},
			{scene.Person, "11:25:23.904", 15868, 0x45aaa352},
			{scene.Vehicle, "11:25:51.787", 6062, 0x3d2f6b65},
			{scene.Vehicle, "11:28:26.766", 6950, 0x0d5094be},
			{scene.Vehicle, "11:30:30.687", 3394, 0xd53e0ec0},
			{scene.Vehicle, "11:47:49.391", 3084, 0x7adf0906},
			{scene.Vehicle, "11:53:26.780", 7558, 0xf4fde09a},
		}},
		{"steady", "01-09 12:00", "01-09 12:01", []golden{
			{scene.Vehicle, "11:00:00.000", 4000, 0x46bdb9d9},
			{scene.Vehicle, "11:00:10.000", 4000, 0xd16732eb},
			{scene.Vehicle, "11:00:20.000", 4000, 0xd9445795},
			{scene.Vehicle, "11:00:30.000", 4000, 0xa6b0c3a7},
			{scene.Vehicle, "11:00:40.000", 4000, 0x1cdf3bf5},
			{scene.Vehicle, "11:00:50.000", 4000, 0x0aa3c9bf},
		}},
		{"city-street", "01-09 01:00", "01-09 02:00", []golden{
			{scene.Vehicle, "00:02:44.638", 5784, 0x62cf96f7},
			{scene.Vehicle, "00:06:15.147", 3831, 0x334851be},
			{scene.Vehicle, "00:10:36.372", 4707, 0xb39c5586},
			{scene.Vehicle, "00:11:01.930", 4717, 0x0dcff480},
			{scene.Vehicle, "00:12:05.052", 3282, 0x667a2b5a},
			{scene.Vehicle, "00:12:57.119", 4698, 0x4d6db979},
			{scene.Vehicle, "00:13:16.535", 3380, 0xe0116181},
			{scene.Vehicle, "00:24:56.011", 3120, 0x6ebbe50b},
			{scene.Vehicle, "00:31:03.145", 5776, 0x4196629b},
			{scene.Vehicle, "00:38:56.348", 2576, 0x105313ea},
			{scene.Vehicle, "00:41:27.393", 2532, 0x47b06077},
			{scene.Vehicle, "00:45:45.422", 3977, 0x02fc23cf},
			{scene.Person, "00:47:16.587", 18106, 0x9258c532},
			{scene.Vehicle, "00:50:07.726", 4937, 0xc850f3f4},
			{scene.Vehicle, "00:50:38.004", 3140, 0x9fb34031},
		}},
		{"front-door", "01-09 09:00", "01-09 10:00", []golden{
			{scene.Person, "08:32:29.351", 37684, 0xc3c6d951},
			{scene.Person, "08:46:52.613", 18323, 0xff3f2fde},
			{scene.DigitalInput, "08:50:24.797", 1000, 0xbdf00287},
		}},
		{"mine", "01-09 12:00:00", "01-09 12:00:10", []golden{ // beats
			{scene.Vehicle, "11:00:00.000", 8643, 0x7c523c83},
			{scene.Animal, "11:00:01.000", 1654, 0x8d143ab4},
			{scene.Vehicle, "11:00:01.500", 2593, 0x8ac8ecbf},
			{scene.Vehicle, "11:00:03.000", 5496, 0xe3e4cf8f},
			{scene.Vehicle, "11:00:04.500", 7403, 0x469c657e},
			{scene.Animal, "11:00:04.500", 4730, 0xf3f1bea3},
			{scene.Vehicle, "11:00:06.000", 7601, 0x0ee3c1de},
			{scene.Vehicle, "11:00:07.500", 4159, 0xf20e0cae},
			{scene.Animal, "11:00:08.000", 4292, 0xe23dfcef},
			{scene.Vehicle, "11:00:09.000", 5472, 0x3143a0f4},
		}},
	} {
		p := parse(t, beats, paris)
		if tc.policy != "mine" {
			p = builtin(t, tc.policy, paris)
		}
		from, to := instant(t, paris, tc.from), instant(t, paris, tc.to)
		var got []golden
		for _, a := range p.Starting("lab-1", from, to) {
			got = append(got, golden{a.Kind, a.Start.Format("15:04:05.000"), int(a.End.Sub(a.Start).Milliseconds()), a.ID})
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s from %s:\n%+v\nwant\n%+v", tc.policy, tc.from, got, tc.want)
		}
	}
}

func TestStarting_Repeatable(t *testing.T) {
	paris := location(t, "Europe/Paris")
	from := instant(t, paris, "01-06 00:00")
	to := from.AddDate(0, 0, 1)
	want := builtin(t, "city-street", paris).Starting("a", from, to)
	if len(want) == 0 {
		t.Fatal("no activity in a day")
	}
	if got := builtin(t, "city-street", paris).Starting("a", from, to); !slices.Equal(got, want) {
		t.Error("another day for the same camera")
	}
	// By another way of giving the same instants.
	from, to = from.UTC(), to.In(time.FixedZone("", -7*3600))
	if got := builtin(t, "city-street", paris).Starting("a", from, to); !slices.Equal(got, want) {
		t.Error("another day for the same instants")
	}
	seen := map[time.Time]bool{}
	for _, a := range want {
		seen[a.Start] = true
	}
	common := 0
	for _, a := range builtin(t, "city-street", paris).Starting("b", from, to) {
		if seen[a.Start] {
			common++
		}
	}
	if common > len(want)/100 {
		t.Errorf("cameras a and b start %d of %d activities together", common, len(want))
	}
}

// The zone moves the hours of the windows, and not what is drawn.
func TestStarting_Zone(t *testing.T) {
	raw := func(timezone string) string {
		return `{` + timezone + `"activities":[{"kind":"vehicle","lasts":["1s","9s"],"when":[
			{"from":"08:00","to":"12:00","per_hour":60},{"from":"12:00","to":"16:00","per_hour":30}]}]}`
	}
	from := instant(t, time.UTC, "01-06 00:00")
	day := func(timezone string, zone *time.Location) []scene.Activity {
		return parse(t, raw(timezone), zone).Starting("a", from, from.AddDate(0, 0, 1))
	}
	inUTC, inKolkata := day("", nil), day("", location(t, "Asia/Kolkata"))
	if len(inUTC) == 0 || len(inKolkata) == 0 {
		t.Fatalf("%d activities by UTC, %d by the time of Kolkata", len(inUTC), len(inKolkata))
	}
	if !slices.Equal(day("", time.UTC), inUTC) {
		t.Error("no zone is not UTC")
	}
	if !slices.Equal(day(`"timezone":"Asia/Kolkata",`, location(t, "Europe/Paris")), inKolkata) {
		t.Error("the policy's timezone does not win over the one given")
	}
	// 08:00 to 16:00 is 02:30 to 10:30 of UTC there: from 08:00 to 10:30 of UTC,
	// where Kolkata has half the rate, it keeps a part of the same activities.
	both := func(all []scene.Activity) (some []scene.Activity) {
		for _, a := range all {
			if minute := a.Start.Hour()*60 + a.Start.Minute(); minute >= 8*60 && minute < 10*60+30 {
				some = append(some, a)
			}
		}
		return some
	}
	full, half := both(inUTC), both(inKolkata)
	if len(half) < len(full)/3 || len(half) > len(full)*2/3 {
		t.Errorf("%d activities at half the rate of %d", len(half), len(full))
	}
	for _, a := range half {
		if !slices.Contains(full, a) {
			t.Errorf("%+v is only there in another zone", a)
		}
	}
	if first := inKolkata[0].Start; first.Before(from.Add(150*time.Minute)) || first.After(from.Add(180*time.Minute)) {
		t.Errorf("in Kolkata, 08:00 is %v", first)
	}
}

func TestStarting_Windows(t *testing.T) {
	t.Parallel()
	kolkata := location(t, "Asia/Kolkata")
	date := func(text string) time.Time {
		at, err := time.ParseInLocation("02 15:04", text, kolkata)
		if err != nil {
			t.Fatal(err)
		}
		return at.AddDate(2027, 0, 0)
	}
	// The third of January 2027 is a Sunday.
	from, to := date("03 00:00"), date("10 00:00")
	everyDay := func(start, end string) (pieces [][2]string) {
		for day := 3; day < 10; day++ {
			pieces = append(pieces, [2]string{fmt.Sprintf("%02d %s", day, start), fmt.Sprintf("%02d %s", day, end)})
		}
		return pieces
	}
	for _, tc := range []struct {
		window string
		want   [][2]string
	}{
		{``, [][2]string{{"03 00:00", "10 00:00"}}},
		{`"from":"06:00","to":"09:00",`, everyDay("06:00", "09:00")},
		{`"from":"00:00","to":"00:01",`, everyDay("00:00", "00:01")},
		{`"from":"22:00","to":"05:00",`, append(everyDay("00:00", "05:00"), everyDay("22:00", "23:60")...)},
		{`"from":"23:00","to":"00:00",`, everyDay("23:00", "23:60")},
		{`"days":["mon","fri"],`, [][2]string{{"04 00:00", "05 00:00"}, {"08 00:00", "09 00:00"}}},
		{`"days":["sat","sun","wed","thu","tue"],`,
			[][2]string{{"03 00:00", "04 00:00"}, {"05 00:00", "08 00:00"}, {"09 00:00", "10 00:00"}}},
		{`"days":["sat"],"from":"22:00","to":"05:00",`, [][2]string{{"03 00:00", "03 05:00"}, {"09 22:00", "10 00:00"}}},
		{`"days":["sun"],"from":"22:00","to":"05:00",`, [][2]string{{"03 22:00", "04 05:00"}}},
		{`"days":["wed"],"from":"23:59","to":"23:58",`, [][2]string{{"06 23:59", "07 23:58"}}},
	} {
		var want []time.Time
		for _, piece := range tc.want {
			// 23:60 is the midnight that ends the day.
			end := date(strings.Replace(piece[1], "23:60", "23:59", 1))
			if strings.HasSuffix(piece[1], "23:60") {
				end = end.Add(time.Minute)
			}
			for at := date(piece[0]); at.Before(end); at = at.Add(time.Minute) {
				want = append(want, at.UTC())
			}
		}
		slices.SortFunc(want, time.Time.Compare)
		var got []time.Time
		for _, a := range parse(t, when(`{`+tc.window+`"every":"1m"}`), kolkata).Starting("a", from, to) {
			got = append(got, a.Start)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s holds %d minutes of the week, want %d", tc.window, len(got), len(want))
		}
		// By chance, it is the same minutes.
		covered := map[time.Time]bool{}
		for _, minute := range want {
			covered[minute] = true
		}
		byChance := parse(t, when(`{`+tc.window+`"per_hour":120}`), kolkata).Starting("a", from, to)
		for _, a := range byChance {
			if !covered[a.Start.Truncate(time.Minute)] {
				t.Errorf("%s: an activity at %v", tc.window, a.Start.In(kolkata))
				break
			}
		}
		if got := len(byChance); got < len(want) || got > len(want)*3 {
			t.Errorf("%s: %d activities in %d minutes, want 2 a minute", tc.window, got, len(want))
		}
	}
}

func TestStarting_SummerTime(t *testing.T) {
	paris := location(t, "Europe/Paris")
	const night = `{"from":"02:00","to":"03:00",`
	for _, tc := range []struct {
		day   string
		hours int // that the window lasts
		start time.Time
	}{
		{"03-27", 1, time.Date(2027, time.March, 27, 1, 0, 0, 0, time.UTC)},
		{"03-28", 0, time.Time{}},
		{"03-29", 1, time.Date(2027, time.March, 29, 0, 0, 0, 0, time.UTC)},
		{"10-30", 1, time.Date(2027, time.October, 30, 0, 0, 0, 0, time.UTC)},
		{"10-31", 2, time.Date(2027, time.October, 31, 0, 0, 0, 0, time.UTC)},
	} {
		from := instant(t, paris, tc.day+" 00:00")
		to := from.AddDate(0, 0, 1)
		end := tc.start.Add(time.Duration(tc.hours) * time.Hour)

		regular := parse(t, when(night+`"every":"1m"}`), paris).Starting("a", from, to)
		if len(regular) != 60*tc.hours {
			t.Errorf("on %s, the window lasts %d minutes, want %d hours", tc.day, len(regular), tc.hours)
		}
		random := parse(t, when(night+`"per_hour":600}`), paris).Starting("a", from, to)
		if len(random) < 540*tc.hours || len(random) > 660*tc.hours {
			t.Errorf("on %s, %d activities at 600 an hour in %d hours", tc.day, len(random), tc.hours)
		}
		for _, a := range append(regular, random...) {
			if a.Start.Before(tc.start) || !a.Start.Before(end) {
				t.Errorf("on %s, an activity at %v", tc.day, a.Start)
				break
			}
		}

		// Nothing of the day comes twice, though an hour of it may.
		ids := map[uint32]bool{}
		for _, a := range builtin(t, "city-street", paris).Starting("a", from, to) {
			if ids[a.ID] {
				t.Errorf("on %s, %+v comes twice", tc.day, a)
			}
			ids[a.ID] = true
		}
	}
}

func TestSteady(t *testing.T) {
	// Midnight is at half past six in the evening of UTC there.
	kolkata := location(t, "Asia/Kolkata")
	p := builtin(t, "steady", kolkata)
	for _, camera := range []string{"a", "b"} {
		midnight := instant(t, kolkata, "01-07 00:00")
		all := p.Starting(camera, midnight.Add(-time.Hour), midnight.Add(time.Hour))
		if len(all) != 720 {
			t.Fatalf("%d activities in two hours", len(all))
		}
		for i, a := range all {
			start := midnight.Add(time.Duration(i-360) * 10 * time.Second)
			if a.Kind != scene.Vehicle || !a.Start.Equal(start) || !a.End.Equal(start.Add(4*time.Second)) {
				t.Fatalf("activity %d is %+v, want a vehicle for 4 s from %v", i, a, start)
			}
		}
	}
}

// Those that start together come in the order of the policy.
func TestStarting_Order(t *testing.T) {
	kinds := []scene.Kind{scene.Person, scene.Animal, scene.Vehicle, scene.DigitalInput, scene.Motion}
	var activities []string
	for _, kind := range kinds {
		activities = append(activities, fmt.Sprintf(`{"kind":%q,"lasts":["1s","5s"],"when":[{"every":"30s"}]}`, kind))
	}
	p := parse(t, `{"activities":[`+strings.Join(activities, ",")+`]}`, nil)
	from := instant(t, time.UTC, "01-06 12:00")
	all := p.Starting("a", from, from.Add(time.Hour))
	if len(all) != 120*len(kinds) {
		t.Fatalf("%d activities", len(all))
	}
	for i, a := range all {
		if a.Kind != kinds[i%len(kinds)] || !a.Start.Equal(from.Add(time.Duration(i/len(kinds))*30*time.Second)) {
			t.Fatalf("activity %d is %+v", i, a)
		}
	}
}

// However a stretch of time is cut, each activity is given once.
func TestStarting_Cut(t *testing.T) {
	t.Parallel()
	paris := location(t, "Europe/Paris")
	random := rand.New(rand.NewPCG(5, 5))
	for _, p := range []*scene.Policy{
		builtin(t, "city-street", paris), builtin(t, "steady", paris), parse(t, mixed, paris),
		parse(t, when(`{"per_hour":3600}`), nil), parse(t, when(`{"every":"1.001s"}`), nil),
	} {
		for _, from := range []time.Time{
			instant(t, paris, "01-06 05:12"), instant(t, paris, "03-28 00:30"),
			time.Date(1969, time.December, 31, 21, 59, 59, 999_999_999, time.UTC), // to after 1970
			time.Date(0, time.December, 31, 22, 0, 0, 1, time.UTC),                // to after the zero of time.Time
		} {
			const span = 4 * time.Hour
			whole := p.Starting("a", from, from.Add(span))
			if len(whole) == 0 {
				t.Fatalf("nothing in the four hours from %v", from)
			}
			cuts := []time.Time{from, from.Add(span)}
			for range 20 {
				cuts = append(cuts, from.Add(time.Duration(random.Int64N(int64(span)))))
			}
			for range 10 { // on a start, and just after
				start := whole[random.IntN(len(whole))].Start
				cuts = append(cuts, start, start.Add(1))
			}
			slices.SortFunc(cuts, time.Time.Compare)
			var pieces []scene.Activity
			for i := range len(cuts) - 1 {
				pieces = append(pieces, p.Starting("a", cuts[i], cuts[i+1])...)
			}
			if !slices.Equal(pieces, whole) {
				t.Errorf("%d activities from %v, and %d in pieces", len(whole), from, len(pieces))
			}
		}
	}
}

func TestStarting_Nothing(t *testing.T) {
	p, at := parse(t, when(`{"every":"1s"}`), nil), instant(t, time.UTC, "01-06 12:30")
	for _, d := range []time.Duration{0, time.Nanosecond, time.Minute, time.Hour, 1000 * time.Hour} {
		if got := p.Starting("a", at, at.Add(-d)); len(got) != 0 {
			t.Errorf("%d activities from an instant to %v before it", len(got), d)
		}
	}
	quiet := builtin(t, "quiet", nil)
	if got := quiet.Starting("a", at, at.AddDate(1, 0, 0)); len(got) != 0 {
		t.Errorf("quiet has %d activities", len(got))
	}
	if got := quiet.Active("a", at); len(got) != 0 {
		t.Errorf("quiet has %d activities under way", len(got))
	}
	if got := quiet.Next("a", at); !got.Equal(at.Add(time.Hour)) {
		t.Errorf("quiet has something at %v", got)
	}
}

// The multiples of a beat are counted from 1970, before it as well.
func TestStarting_Before1970(t *testing.T) {
	p := parse(t, when(`{"every":"7s"}`), nil)
	for _, year := range []int{-1, 1, 1969} {
		from := time.Date(year, time.December, 31, 23, 0, 0, 1, time.UTC)
		all := p.Starting("a", from, from.Add(time.Hour))
		if len(all) < 514 || len(all) > 515 {
			t.Errorf("in %d, %d activities in an hour, one every 7 s", year, len(all))
		}
		for _, a := range all {
			if a.Start.UnixMilli()%7000 != 0 {
				t.Errorf("in %d, one starts at %v", year, a.Start)
				break
			}
		}
	}
}

// Nothing starts from the year 10000 on, and whatever is asked is answered at once.
// Here a call that does not return is the failure: it was so for the beats, whose
// milliseconds since 1970 pass over an int64 292 million years from now.
func TestFarInstants(t *testing.T) {
	const lasts = 12 * time.Second
	p := parse(t, policy(activity(`"12s"`, `{"from":"00:01","to":"23:59","per_hour":600}`,
		`{"from":"23:59","to":"00:01","every":"10s"}`)), nil)
	end := time.Date(10000, time.January, 1, 0, 0, 0, 0, time.UTC)
	for _, at := range []time.Time{
		{}, time.UnixMilli(math.MinInt64), time.Date(9999, time.December, 31, 12, 0, 0, 0, time.UTC),
		end, time.Date(300_000_000, time.January, 1, 0, 0, 0, 0, time.UTC), time.UnixMilli(math.MaxInt64),
		time.Unix(1<<55, 0), time.Unix(9_223_372_036_854_775, 0),
	} {
		least, most := 500, 700
		if !at.Before(end) {
			least, most = 0, 0
		}
		if n := len(p.Starting("a", at, at.Add(time.Hour))); n < least || n > most {
			t.Errorf("%d activities in the hour from %v, want %d to %d", n, at, least, most)
		}
		var active []scene.Activity
		next := at.Add(time.Hour)
		for _, a := range p.Starting("a", at.Add(-lasts), next) {
			if !a.Start.After(at) && a.End.After(at) {
				active = append(active, a)
			}
			for _, event := range []time.Time{a.Start, a.Crossing(), a.End} {
				if event.After(at) && event.Before(next) {
					next = event
				}
			}
		}
		if got := p.Active("a", at); !slices.Equal(got, active) {
			t.Errorf("Active(%v) = %+v, want %+v", at, got, active)
		}
		if got := p.Next("a", at); !got.Equal(next) {
			t.Errorf("Next(%v) = %v, want %v", at, got, next)
		}
	}

	// The last ones come, and end in their time.
	for _, tc := range []struct {
		every  string
		starts int           // in the last minute
		last   time.Duration // from the last start to the end
	}{
		{"10s", 6, 10 * time.Second},
		{"4.289s", 14, time.Millisecond}, // it divides the last millisecond, counted from 1970
	} {
		// The first activity has none then, and is too short to be looked for once 9999 is over.
		p := parse(t, policy(activity(`"100ms"`, `{"days":["mon"],"every":"1h"}`),
			activity(`"12s"`, `{"every":"`+tc.every+`"}`)), nil)
		all := p.Starting("a", end.Add(-time.Minute), end.Add(time.Hour))
		if len(all) != tc.starts {
			t.Errorf("every %s, the last minute of 9999 has %d activities, want %d", tc.every, len(all), tc.starts)
			continue
		}
		last := all[len(all)-1:]
		if start := end.Add(-tc.last); !last[0].Start.Equal(start) || !last[0].End.Equal(start.Add(lasts)) {
			t.Errorf("every %s, the last activity is %+v, want one from %v", tc.every, last[0], start)
		}
		at := last[0].End.Add(-1)
		if got := p.Active("a", at); !slices.Equal(got, last) {
			t.Errorf("every %s, Active(%v) = %+v, want %+v", tc.every, at, got, last)
		}
		if got := p.Next("a", at); !got.Equal(last[0].End) {
			t.Errorf("every %s, Next(%v) = %v, want %v", tc.every, at, got, last[0].End)
		}
	}
}

// around gives instants to ask about: some at random, over a span, and some where
// one of the activities starts, crosses or ends, with their neighbours.
func around(all []scene.Activity, random *rand.Rand, from time.Time, span time.Duration) []time.Time {
	var instants []time.Time
	for range 300 {
		instants = append(instants, from.Add(time.Duration(random.Int64N(int64(span)))))
	}
	for range 50 {
		a := all[random.IntN(len(all))]
		for _, at := range []time.Time{a.Start, a.Crossing(), a.End} {
			instants = append(instants, at.Add(-1), at, at.Add(1))
		}
	}
	return instants
}

// policies are those that Active and Next are compared on.
func policies(t *testing.T) map[string]*scene.Policy {
	paris := location(t, "Europe/Paris")
	return map[string]*scene.Policy{
		"city-street": builtin(t, "city-street", paris),
		"rural-road":  builtin(t, "rural-road", paris),
		"steady":      builtin(t, "steady", paris),
		"mixed":       parse(t, mixed, paris),
		"long first":  parse(t, policy(uneven...), paris),
		"short first": parse(t, policy(uneven[2], uneven[3], uneven[0], uneven[1]), paris),
	}
}

// Active and Next give what a plain search finds among all the activities around.
func TestActiveAndNext(t *testing.T) {
	t.Parallel()
	for name, p := range policies(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			const span = 5 * time.Hour
			from := instant(t, time.UTC, "01-06 04:00") // mixed changes its window at 06:00
			all := p.Starting("a", from, from.Add(span))
			if len(all) == 0 {
				t.Fatal("no activity in the span")
			}
			instants := around(all, rand.New(rand.NewPCG(1, 2)), from, span)
			// An activity ends an hour after the span at most, and Next looks an hour on.
			all = p.Starting("a", from.Add(-2*time.Hour), from.Add(span+3*time.Hour))
			begunBefore := 0 // in an hour of UTC before that of the instant
			for _, at := range instants {
				var active []scene.Activity
				next := at.Add(time.Hour)
				for _, a := range all {
					if !a.Start.After(at) && a.End.After(at) {
						active = append(active, a)
						if a.Start.Before(at.Truncate(time.Hour)) {
							begunBefore++
						}
					}
					for _, event := range []time.Time{a.Start, a.Start.Add(a.End.Sub(a.Start) / 2), a.End} {
						if event.After(at) && event.Before(next) {
							next = event
						}
					}
				}
				if got := p.Active("a", at); !slices.Equal(got, active) {
					t.Fatalf("Active(%v) = %+v, want %+v", at, got, active)
				}
				if got := p.Next("a", at); !got.Equal(next) {
					t.Fatalf("Next(%v) = %v, want %v", at, got, next)
				}
			}
			if name == "mixed" && begunBefore == 0 {
				t.Error("no activity begun in the hour before was met")
			}
		})
	}
}

// An activity that lasts an hour does not have the beats of another drawn over that
// hour: each is looked for over the time that it may last itself. The allocations tell,
// where a clock would depend on the machine.
func TestActiveAndNext_LookBack(t *testing.T) {
	p := parse(t, `{"activities":[
		{"kind":"digital-input","lasts":"1h","when":[{"every":"1h"}]},
		{"kind":"motion","lasts":"1s","when":[{"every":"1.001s"}]}
	]}`, nil)
	at := time.Date(2027, time.January, 6, 12, 59, 59, 0, time.UTC)
	if got := p.Active("a", at); len(got) != 2 {
		t.Fatalf("%+v are under way, want one of each", got)
	}
	// Some 20 for Active, and 350 for Next, which draws the coming minute; 18,000 with
	// the beats of the hour before.
	const most = 2000
	if got := testing.AllocsPerRun(10, func() { p.Active("a", at) }); got > most {
		t.Errorf("Active makes %v allocations, want at most %d", got, most)
	}
	if got := testing.AllocsPerRun(10, func() { p.Next("a", at) }); got > most {
		t.Errorf("Next makes %v allocations, want at most %d", got, most)
	}
}

// Whoever sleeps until Next, all day long, misses no start, crossing or end.
func TestNext_Walk(t *testing.T) {
	t.Parallel()
	for name, p := range policies(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			from := instant(t, time.UTC, "01-06 00:00")
			to := from.AddDate(0, 0, 1)
			if name == "mixed" { // it is long to draw: the hours around a change of window
				from, to = instant(t, time.UTC, "01-06 05:00"), instant(t, time.UTC, "01-06 07:00")
			}
			met := map[time.Time]bool{}
			for at := from; at.Before(to); {
				next := p.Next("a", at)
				if !next.After(at) || next.After(at.Add(time.Hour)) {
					t.Fatalf("Next(%v) = %v", at, next)
				}
				met[next] = true
				at = next
			}
			all := p.Starting("a", from.Add(1), to.Add(-time.Hour))
			if len(all) == 0 {
				t.Fatal("no activity")
			}
			for _, a := range all {
				if !met[a.Start] || !met[a.Crossing()] || !met[a.End] {
					t.Fatalf("%+v was missed", a)
				}
			}
		})
	}
}

// What is given is in UTC and free of the monotonic clock, whatever is asked with.
func TestTimes(t *testing.T) {
	zone := location(t, "Asia/Kolkata")
	// The clock gives the monotonic reading, and nothing of the present date.
	now := time.Now()
	now = now.Add(instant(t, zone, "01-06 12:00").Sub(now))
	if !strings.Contains(now.String(), " m=") {
		t.Fatalf("%v has no monotonic reading", now)
	}
	p := parse(t, `{"activities":[{"kind":"vehicle","lasts":"1m","when":[{"per_hour":600}]},
		{"kind":"person","lasts":"4s","when":[{"every":"10s"}]}]}`, zone)
	times := []time.Time{p.Next("a", now), builtin(t, "quiet", nil).Next("a", now)}
	starting, active := p.Starting("a", now, now.Add(time.Minute)), p.Active("a", now)
	if len(starting) < 7 || len(active) < 2 {
		t.Fatalf("%d activities start in a minute, %d are under way", len(starting), len(active))
	}
	for _, a := range append(starting, active...) {
		times = append(times, a.Start, a.End, a.Crossing())
	}
	for _, at := range times {
		if at.Location() != time.UTC || strings.Contains(at.String(), " m=") {
			t.Errorf("a time is %v", at)
		}
	}
}

// One policy serves all the cameras of a process at once.
func TestPolicy_Shared(t *testing.T) {
	const cameras = 32
	p, from := parse(t, mixed, location(t, "Europe/Paris")), instant(t, time.UTC, "01-06 06:00")
	type seen struct {
		starting, active []scene.Activity
		next             time.Time
		kinds            []scene.Kind
	}
	look := func(i int) seen {
		camera := fmt.Sprintf("lab-%d", i)
		return seen{p.Starting(camera, from, from.Add(time.Hour)), p.Active(camera, from), p.Next(camera, from), p.Kinds()}
	}
	var together [cameras]seen
	var wg sync.WaitGroup
	for i := range cameras {
		wg.Go(func() { together[i] = look(i) })
	}
	wg.Wait()
	for i, got := range together {
		want := look(i)
		if len(got.starting) == 0 {
			t.Errorf("camera %d sees nothing in an hour", i)
		}
		if !slices.Equal(got.starting, want.starting) || !slices.Equal(got.active, want.active) ||
			!got.next.Equal(want.next) || !slices.Equal(got.kinds, want.kinds) {
			t.Errorf("camera %d sees something else when all look at once", i)
		}
	}
}
