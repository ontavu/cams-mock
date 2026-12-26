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
package scene_test

import (
	"math"
	"testing"
	"time"

	"github.com/ontavu/cams-mock/internal/scene"
)

// alike tells whether two coordinates are the same but for rounding.
func alike(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestCrossing(t *testing.T) {
	start := time.Date(2027, time.January, 6, 12, 0, 0, 0, time.UTC)
	a := scene.Activity{Kind: scene.Vehicle, Start: start, End: start.Add(4001 * time.Millisecond)}
	if got, want := a.Crossing(), start.Add(2000500*time.Microsecond); !got.Equal(want) {
		t.Errorf("Crossing() = %v, want %v", got, want)
	}
}

func TestBox(t *testing.T) {
	start := time.Date(2027, time.January, 6, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		kind          scene.Kind
		width, height float64
	}{
		{scene.Vehicle, 0.4, 0.3},
		{scene.Person, 0.12, 0.5},
		{scene.Animal, 0.2, 0.15},
	} {
		// A length that no power of two divides, nor any width.
		a := scene.Activity{Kind: tc.kind, Start: start, End: start.Add(7001 * time.Millisecond)}
		box := func(at time.Time) [4]float64 {
			left, top, right, bottom := a.Box(at)
			return [4]float64{left, top, right, bottom}
		}

		// The edges of the frame, and the line, are met exactly.
		if left := box(a.Start)[0]; left != -1 {
			t.Errorf("%s: at the start, its left side is at %v", tc.kind, left)
		}
		if right := box(a.End)[2]; right != 1 {
			t.Errorf("%s: at the end, its right side is at %v", tc.kind, right)
		}
		if b := box(a.Crossing()); b[0]+b[2] != 0 {
			t.Errorf("%s: at the crossing, its middle is at %v", tc.kind, (b[0]+b[2])/2)
		}
		const steps = 1000
		before := -1.0
		for i := range steps + 1 {
			b := box(a.Start.Add(a.End.Sub(a.Start) * time.Duration(i) / steps))
			left, top, right, bottom := b[0], b[1], b[2], b[3]
			if left < -1 || right > 1 {
				t.Fatalf("%s: at step %d, it leaves the frame: %v to %v", tc.kind, i, left, right)
			}
			if !alike(right-left, tc.width) || !alike(top-bottom, tc.height) || bottom != -0.5 {
				t.Fatalf("%s: at step %d, it is %v", tc.kind, i, b)
			}
			if want := -1 + (2-tc.width)*float64(i)/steps; !alike(left, want) || left < before {
				t.Fatalf("%s: at step %d, its left side is at %v after %v, want %v", tc.kind, i, left, before, want)
			}
			before = left
		}

		// It is still outside of its time, however far.
		for _, d := range []time.Duration{1, time.Second, time.Hour, math.MaxInt64} {
			if got, want := box(a.Start.Add(-d)), box(a.Start); got != want {
				t.Errorf("%s: %v before the start, it is at %v, want %v", tc.kind, d, got, want)
			}
			if got, want := box(a.End.Add(d)), box(a.End); got != want {
				t.Errorf("%s: %v after the end, it is at %v, want %v", tc.kind, d, got, want)
			}
		}
	}

	for _, kind := range []scene.Kind{scene.Motion, scene.DigitalInput} {
		a := scene.Activity{Kind: kind, Start: start, End: start.Add(time.Second)}
		if left, top, right, bottom := a.Box(a.Crossing()); left != 0 || top != 0 || right != 0 || bottom != 0 {
			t.Errorf("%s has a box: %v, %v, %v, %v", kind, left, top, right, bottom)
		}
	}
}
