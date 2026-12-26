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
// Package scene is what happens in front of a camera, and when: a pure function of
// a policy, of the camera's name and of the time. Whoever asks twice about the same
// instants, after a restart or not, gets the same activities, and there is no state
// to keep.
//
// It knows nothing of ONVIF, where the activities become events and metadata.
package scene

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/cams-mock/internal/tz"
)

// ErrBadPolicy refuses a policy.
const ErrBadPolicy = utils.ConstError("bad event policy")

const (
	maxActivities = 32 // in one policy

	minLasts, maxLasts = 100 * time.Millisecond, time.Hour
)

// Policy says what happens in front of the cameras that have it. It never changes
// once made, so all of them share it, from any goroutine, with no lock.
type Policy struct {
	name     string
	zone     *time.Location
	patterns []pattern
	longest  time.Duration // that any activity lasts
}

// pattern is an activity as a policy writes it: what comes, for how long and when.
type pattern struct {
	kind              Kind
	shortest, longest time.Duration
	windows           []window // no two overlap
	peak              float64  // the highest rate of the windows, 0 when all have a beat
}

// Parse reads a policy as the configuration file writes it. Its hours are those of
// zone, UTC if nil, unless it has a timezone of its own. A null is as if absent. The
// name is part of the draw, and cannot be that of a policy built in.
//
// A key given twice in one object is not seen here: config has refused it in the
// whole file.
func Parse(name string, raw json.RawMessage, zone *time.Location) (*Policy, error) {
	if _, taken := builtins()[name]; taken {
		return nil, fmt.Errorf("%w %.64q: a policy built in has this name: want another", ErrBadPolicy, name)
	}
	return parse(name, raw, zone)
}

// parse is Parse, for any name.
func parse(name string, raw json.RawMessage, zone *time.Location) (*Policy, error) {
	p, err := readPolicy(raw)
	if err != nil {
		return nil, fmt.Errorf("%w %.64q: %w", ErrBadPolicy, name, err)
	}
	p.name = name
	if p.zone == nil {
		p.zone = zone
	}
	if p.zone == nil {
		p.zone = time.UTC
	}
	return p, nil
}

// readPolicy leaves the zone nil when the policy has none.
func readPolicy(raw json.RawMessage) (*Policy, error) {
	var spec struct {
		Timezone   json.RawMessage `json:"timezone"`
		Activities json.RawMessage `json:"activities"`
	}
	if err := readObject(raw, &spec, "activities and timezone"); err != nil {
		return nil, err
	}
	p := &Policy{}
	if given(spec.Timezone) {
		name, ok := readText(spec.Timezone)
		if !ok {
			return nil, fmt.Errorf("timezone %s: want a string", show(spec.Timezone))
		}
		var err error
		if p.zone, err = tz.Load(name); err != nil {
			return nil, fmt.Errorf("timezone %w", err)
		}
	}
	if !given(spec.Activities) {
		return nil, errors.New("no activities: want a list, [] when nothing happens")
	}
	activities, ok := readList(spec.Activities)
	if !ok {
		return nil, fmt.Errorf("activities %s: want a list", show(spec.Activities))
	}
	if len(activities) > maxActivities {
		return nil, fmt.Errorf("%d activities: want at most %d", len(activities), maxActivities)
	}
	for _, a := range activities {
		pat, err := readPattern(a.raw)
		switch {
		case err != nil && pat.kind != "":
			return nil, fmt.Errorf("activity %d, %s: %w", a.place, pat.kind, err)
		case err != nil:
			return nil, fmt.Errorf("activity %d: %w", a.place, err)
		}
		p.patterns = append(p.patterns, pat)
		p.longest = max(p.longest, pat.longest)
	}
	return p, nil
}

// readPattern gives the kind with an error, once it is known.
func readPattern(raw json.RawMessage) (pattern, error) {
	var spec struct {
		Kind  json.RawMessage `json:"kind"`
		Lasts json.RawMessage `json:"lasts"`
		When  json.RawMessage `json:"when"`
	}
	specErr := readObject(raw, &spec, "kind, lasts and when")
	var pat pattern
	if name, _ := readText(spec.Kind); slices.Contains(kinds, Kind(name)) {
		pat.kind = Kind(name)
	}
	const wantKind = "want vehicle, person, animal, motion or digital-input"
	switch {
	case specErr != nil:
		return pat, specErr
	case !given(spec.Kind):
		return pat, errors.New("no kind: " + wantKind)
	case pat.kind == "":
		return pat, fmt.Errorf("kind %s: %s", show(spec.Kind), wantKind)
	}

	var err error
	if pat.shortest, pat.longest, err = readLasts(spec.Lasts); err != nil {
		return pat, err
	}
	windows, ok := readList(spec.When)
	if !ok {
		return pat, fmt.Errorf("when %s: want a list", show(spec.When))
	}
	if len(windows) == 0 {
		return pat, errors.New("no window: want one at least in when")
	}
	var taken week
	for _, item := range windows {
		w, err := readWindow(item.raw)
		if err == nil {
			err = taken.add(w, item.place)
		}
		if err != nil {
			return pat, fmt.Errorf("window %d: %w", item.place, err)
		}
		pat.windows = append(pat.windows, w)
		pat.peak = max(pat.peak, w.rate)
	}
	return pat, nil
}

// readLasts reads a duration, or the bounds of one.
func readLasts(raw json.RawMessage) (shortest, longest time.Duration, err error) {
	const want = `want a duration as "3s", or two as ["3s", "8s"]`
	if !given(raw) {
		return 0, 0, errors.New("no lasts: " + want)
	}
	bounds, ok := readList(raw)
	if !ok {
		shortest, err = readDuration("lasts", raw, minLasts, maxLasts)
		return shortest, shortest, err
	}
	if len(bounds) != 2 {
		return 0, 0, fmt.Errorf("lasts %s: %s", show(raw), want)
	}
	if shortest, err = readDuration("lasts", bounds[0].raw, minLasts, maxLasts); err != nil {
		return 0, 0, err
	}
	if longest, err = readDuration("lasts", bounds[1].raw, minLasts, maxLasts); err != nil {
		return 0, 0, err
	}
	if shortest > longest {
		return 0, 0, fmt.Errorf("lasts %s: want the lower bound first", show(raw))
	}
	return shortest, longest, nil
}

// Kinds gives each kind of activity that may come, once, in the order of the policy.
func (p *Policy) Kinds() []Kind {
	var all []Kind
	for _, pat := range p.patterns {
		if !slices.Contains(all, pat.kind) {
			all = append(all, pat.kind)
		}
	}
	return all
}
