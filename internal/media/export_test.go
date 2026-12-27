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

package media

import (
	"sort"
	"time"
)

// FrameAt is the frame that shows at d from the start of the loop, which d may
// be many times over, or before.
func (t *Track) FrameAt(d time.Duration) int {
	d %= t.Length
	if d < 0 {
		d += t.Length
	}
	return sort.Search(len(t.Frames), func(i int) bool { return t.Frames[i].At > d }) - 1
}
