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

import "time"

// Kind is what an activity is of.
type Kind string

// The kinds of activity, as a policy writes them.
const (
	Vehicle      Kind = "vehicle"
	Person       Kind = "person"
	Animal       Kind = "animal"
	Motion       Kind = "motion"        // of nothing that a camera recognises
	DigitalInput Kind = "digital-input" // a contact wired to the camera, as a bell
)

var kinds = []Kind{Vehicle, Person, Animal, Motion, DigitalInput}

// Activity is something that happens in front of a camera, or at its input.
type Activity struct {
	Kind       Kind
	ID         uint32 // of the object, the same wherever the activity shows
	Start, End time.Time
}

// Crossing is when the object is halfway, on the line in the middle of the frame.
func (a Activity) Crossing() time.Time { return a.Start.Add(a.End.Sub(a.Start) / 2) }

// Box is where the object is, in the frame of ONVIF: from -1 to 1, to the right
// and upwards, so that top is over bottom. It goes from the left side to the right
// one at an even speed, and is always whole within the frame. Out of the time of
// the activity, it is where it was then. A kind without object has four zeros.
func (a Activity) Box(at time.Time) (left, top, right, bottom float64) {
	const ground = -0.5
	var width, height float64
	switch a.Kind {
	case Vehicle:
		width, height = 0.4, 0.3
	case Person:
		width, height = 0.12, 0.5
	case Animal:
		width, height = 0.2, 0.15
	default:
		return 0, 0, 0, 0
	}
	var done float64 // from 0 to 1
	switch {
	case !at.After(a.Start):
	case !at.Before(a.End):
		done = 1
	default:
		done = float64(at.Sub(a.Start)) / float64(a.End.Sub(a.Start))
	}
	// From its middle, which gives -1, 0 and 1 with no error of rounding.
	middle := (2*done - 1) * (1 - width/2)
	return middle - width/2, ground + height, middle + width/2, ground
}
