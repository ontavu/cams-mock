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

package scene

import (
	"fmt"
	"hash/fnv"
	"math"
	"math/rand/v2"
	"slices"
	"time"
)

// endOfTime is the year 10000, the first that neither RFC 3339 nor our messages can
// write: nothing starts from then on. Long after it, a count of milliseconds since
// 1970 no longer fits an int64, and drawing would go on for ever.
var endOfTime = time.Date(10000, time.January, 1, 0, 0, 0, 0, time.UTC)

// Starting gives the activities that start at from or later, and before to, in the
// order they start. Those that start together come in the order of the policy. A to
// after endOfTime is taken as endOfTime.
//
// Nothing is kept from one call to the next: every hour that the two instants touch
// is drawn again, so the cost grows with the hours. Callers ask for a few.
func (p *Policy) Starting(camera string, from, to time.Time) []Activity {
	return p.draw(camera, func(pattern) time.Time { return from }, to)
}

// draw is Starting, with a from for each pattern.
func (p *Policy) draw(camera string, from func(pattern) time.Time, to time.Time) []Activity {
	if to.After(endOfTime) {
		to = endOfTime
	}
	d := drawing{policy: p, camera: camera, to: to}
	for n, pat := range p.patterns {
		d.from = from(pat)
		if !d.from.Before(to) {
			continue
		}
		if pat.peak > 0 {
			for hour := d.from.UTC().Truncate(time.Hour); hour.Before(to); hour = hour.Add(time.Hour) {
				d.hour(n, hour)
			}
		}
		for _, w := range pat.windows {
			if w.every > 0 {
				d.beats(n, w)
			}
		}
	}
	// Stable, so that those of one instant stay in the order above, whatever from
	// and to are.
	slices.SortStableFunc(d.found, func(a, b Activity) int { return a.Start.Compare(b.Start) })
	return d.found
}

// Active gives the activities under way at an instant, in the order of Starting.
// The end of an activity is no part of it. It looks back by the longest that each
// pattern lasts, see lookBack.
func (p *Policy) Active(camera string, at time.Time) []Activity {
	begun := p.draw(camera, lookBack(at), at.Add(time.Nanosecond))
	return slices.DeleteFunc(begun, func(a Activity) bool { return !a.End.After(at) })
}

// lookBack gives, for each pattern, the instant from which to look for what may not
// be over at another: the longest that this very pattern lasts before it. By the
// longest of the whole policy, one activity of an hour would have every beat of a
// second drawn over that hour, for activities long over.
func lookBack(at time.Time) func(pattern) time.Time {
	return func(pat pattern) time.Time { return at.Add(-pat.longest) }
}

// Next gives the next instant at which an activity starts, is halfway or ends,
// whatever its kind. It is always later than after, by an hour at most: when there
// is nothing until then, the caller asks again. Only at the last second that a
// time.Time can hold, which no clock shows, does it give after itself. It looks back
// as Active does, for what is under way has its crossing or its end to come.
func (p *Policy) Next(camera string, after time.Time) time.Time {
	after = after.UTC() // without its monotonic reading either
	var next time.Time
	// A minute first: a busy policy has the answer in it, for less than an hour costs.
	for _, ahead := range [...]time.Duration{time.Minute, time.Hour} {
		limit := after.Add(ahead)
		next = limit
		for _, a := range p.draw(camera, lookBack(after), limit) {
			for _, at := range [...]time.Time{a.Start, a.Crossing(), a.End} {
				if at.After(after) && at.Before(next) {
					next = at
				}
			}
		}
		if next.Before(limit) {
			break
		}
	}
	return next
}

// drawing is one call to draw: what is asked, and what is found.
type drawing struct {
	policy   *Policy
	camera   string
	from, to time.Time // from is that of the pattern being drawn
	found    []Activity
}

// hour draws the activities of a pattern, the n-th of the policy, that start at
// random in an hour of UTC. They come at the highest rate of the pattern, and each
// is kept with a chance that brings them down to the rate of its own instant.
func (d *drawing) hour(n int, hour time.Time) {
	const hourMillis = float64(time.Hour / time.Millisecond)
	pat := d.policy.patterns[n]
	src := d.source(n, hour.Unix())
	for at := 0.0; ; { // hours
		at += -math.Log(1-unit(src)) / pat.peak
		// Cut to the millisecond: events show no more, and the last bits of a
		// logarithm are not the same on every processor. What is cut decides of the
		// end, so that no rounding puts an activity in the next hour.
		millis := math.Floor(at * hourMillis)
		if millis >= hourMillis {
			return
		}
		start := hour.Add(time.Duration(millis) * time.Millisecond)
		if !start.Before(d.to) {
			return // and so are those that follow
		}
		// Always drawn, so that neither the zone nor from moves what follows.
		keep, length, id := unit(src), unit(src), uint32(src.Uint64())
		if !start.Before(d.from) && keep*pat.peak < pat.rateAt(start.In(d.policy.zone)) {
			d.found = append(d.found, pat.activity(start, length, id))
		}
	}
}

// beats draws the activities of a pattern, the n-th of the policy, that start by a
// beat in one of its windows. They do so at the multiples of it since 1970, hence
// all the cameras of a policy together.
func (d *drawing) beats(n int, w window) {
	every := w.every.Milliseconds()
	first := d.from.Add(time.Millisecond - 1).UnixMilli() // the first that is not before from
	first += (every - first%every) % every                // up to a multiple, before 1970 too
	for start := time.UnixMilli(first).UTC(); start.Before(d.to); start = start.Add(w.every) {
		if w.covers(minuteOfWeek(start.In(d.policy.zone))) {
			src := d.source(n, start.UnixMilli())
			length, id := unit(src), uint32(src.Uint64())
			d.found = append(d.found, d.policy.patterns[n].activity(start, length, id))
		}
	}
}

// source gives the numbers that are drawn for a pattern, the n-th of the policy,
// from an instant on.
func (d *drawing) source(n int, instant int64) *rand.PCG {
	h := fnv.New64a()
	fmt.Fprintf(h, "%s\x00%s\x00%d\x00%d", d.policy.name, d.camera, n, instant) // a hash never fails
	return rand.NewPCG(h.Sum64(), uint64(n))
}

// unit draws a number from 0 to 1, 1 excluded. It is made from Uint64 alone, whose
// sequence Go fixes for a PCG.
func unit(src *rand.PCG) float64 { return float64(src.Uint64()>>11) / (1 << 53) }

// rateAt is how many activities an hour come at random, at a local time.
func (pat pattern) rateAt(local time.Time) float64 {
	minute := minuteOfWeek(local)
	for _, w := range pat.windows {
		if w.covers(minute) {
			return w.rate
		}
	}
	return 0
}

// activity makes one, whose length is a number from 0 to 1 between the bounds.
func (pat pattern) activity(start time.Time, length float64, id uint32) Activity {
	lasts := pat.shortest + time.Duration(length*float64(pat.longest-pat.shortest))
	return Activity{Kind: pat.kind, ID: id, Start: start, End: start.Add(lasts.Truncate(time.Millisecond))}
}
