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

// Package uuid makes and reads the UUIDs of RFC 9562.
package scene

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"
)

const (
	minutesOfDay  = 24 * 60
	minutesOfWeek = 7 * minutesOfDay

	maxRate            = 3600 // activities an hour
	minEvery, maxEvery = time.Second, time.Hour
)

// dayNames has the name of a day, as a policy writes it, at its time.Weekday.
var dayNames = [7]string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}

// window is a part of the week, and how often an activity comes in it: at random
// with a rate, or by a beat.
type window struct {
	days   [7]bool // it starts on, by time.Weekday
	start  int     // minute of the day
	length int     // minutes, up to a day: it may end on the next one
	rate   float64 // an hour; 0 with a beat
	every  time.Duration
}

// minuteOfWeek is the minute that clocks show at t, counted from Sunday 00:00.
func minuteOfWeek(t time.Time) int {
	hour, minute, _ := t.Clock()
	return int(t.Weekday())*minutesOfDay + hour*60 + minute
}

// covers tells whether a minute of the week is in the window.
func (w window) covers(minute int) bool {
	// With days that begin when the window does, it is never cut by midnight.
	minute = (minute - w.start + minutesOfWeek) % minutesOfWeek
	return w.days[minute/minutesOfDay] && minute%minutesOfDay < w.length
}

// week has, for each of its minutes, the place of the window that covers it, or 0.
type week [minutesOfWeek]int

// add refuses a window that covers a minute which another does.
func (taken *week) add(w window, place int) error {
	for minute, other := range taken {
		if !w.covers(minute) {
			continue
		}
		if other != 0 {
			return fmt.Errorf("it overlaps window %d, both hold %s %02d:%02d",
				other, dayNames[minute/minutesOfDay], minute%minutesOfDay/60, minute%60)
		}
		taken[minute] = place
	}
	return nil
}

func readWindow(raw json.RawMessage) (window, error) {
	var spec struct {
		Days    json.RawMessage `json:"days"`
		From    json.RawMessage `json:"from"`
		To      json.RawMessage `json:"to"`
		PerHour json.RawMessage `json:"per_hour"`
		Every   json.RawMessage `json:"every"`
	}
	if err := readObject(raw, &spec, "days, from, to, and per_hour or every"); err != nil {
		return window{}, err
	}
	var w window
	var err error
	if w.days, err = readDays(spec.Days); err != nil {
		return window{}, err
	}
	if w.start, w.length, err = readHours(spec.From, spec.To); err != nil {
		return window{}, err
	}
	switch byRate, byBeat := given(spec.PerHour), given(spec.Every); {
	case byRate && byBeat:
		return window{}, errors.New("per_hour and every: want one of them")
	case byRate:
		w.rate, err = readRate(spec.PerHour)
	case byBeat:
		w.every, err = readDuration("every", spec.Every, minEvery, maxEvery)
	default:
		return window{}, errors.New("neither per_hour nor every: want one of them")
	}
	return w, err
}

// readDays reads the days that a window starts on: every day, when not given.
func readDays(raw json.RawMessage) (days [7]bool, err error) {
	if !given(raw) {
		return [7]bool{true, true, true, true, true, true, true}, nil
	}
	list, ok := readList(raw)
	if !ok {
		return days, fmt.Errorf("days %s: want a list", show(raw))
	}
	if len(list) == 0 {
		return days, fmt.Errorf("days %s: want one at least, or no days for every day", show(raw))
	}
	for _, item := range list {
		name, _ := readText(item.raw) // "" is no day either
		day := slices.Index(dayNames[:], name)
		if day < 0 {
			return days, fmt.Errorf("days: %s: want mon, tue, wed, thu, fri, sat or sun", show(item.raw))
		}
		if days[day] {
			return days, fmt.Errorf("days: %q is given twice", name)
		}
		days[day] = true
	}
	return days, nil
}

// readHours reads the hours of a window, as its first minute of the day and its
// length in minutes: all day, when not given.
func readHours(from, to json.RawMessage) (start, length int, err error) {
	switch hasFrom, hasTo := given(from), given(to); {
	case !hasFrom && !hasTo:
		return 0, minutesOfDay, nil
	case !hasTo:
		return 0, 0, errors.New("from without to: want both, or neither for all day")
	case !hasFrom:
		return 0, 0, errors.New("to without from: want both, or neither for all day")
	}
	start, err = readMinute("from", from)
	if err != nil {
		return 0, 0, err
	}
	end, err := readMinute("to", to)
	if err != nil {
		return 0, 0, err
	}
	if start == end {
		return 0, 0, fmt.Errorf("from and to are both %s: leave them out for all day", show(from))
	}
	return start, (end - start + minutesOfDay) % minutesOfDay, nil
}

// readMinute reads a time of the day, in minutes.
func readMinute(key string, raw json.RawMessage) (int, error) {
	const layout = "15:04"
	text, _ := readText(raw) // "" is no time either
	t, err := time.Parse(layout, text)
	if err != nil || len(text) != len(layout) { // it accepts one digit for the hour
		return 0, fmt.Errorf(`%s %s: want "HH:MM", 00:00 to 23:59; a window until midnight ends at 00:00`, key, show(raw))
	}
	return t.Hour()*60 + t.Minute(), nil
}

func readRate(raw json.RawMessage) (float64, error) {
	// Not by encoding/json, which has words of its own for a number too large.
	rate, err := strconv.ParseFloat(string(raw), 64)
	switch {
	case errors.Is(err, strconv.ErrSyntax):
		return 0, fmt.Errorf("per_hour %s: want a number", show(raw))
	case err == nil && rate == 0:
		return 0, fmt.Errorf("per_hour %s: leave the window out for nothing to happen in it", show(raw))
	case err != nil || rate < 0 || rate > maxRate:
		return 0, fmt.Errorf("per_hour %s: want over 0, up to %d", show(raw), maxRate)
	}
	return rate, nil
}
