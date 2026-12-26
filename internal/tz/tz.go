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
// Package tz loads the time zones that a user names.
package tz

import (
	"fmt"
	"time"
)

// Load is time.LoadLocation, without the names it accepts that do not say which
// zone: "" is UTC to it, "Local" the host's, and "localtime" and "posixrules" are
// links of a host's database to what the host chose, which the embedded database
// lacks. Its errors start with the name.
func Load(name string) (*time.Location, error) {
	const want = "want a zone of the IANA database, as UTC or Europe/Paris"
	switch name {
	case "", "Local", "localtime", "posixrules":
		return nil, fmt.Errorf("%q: %s", name, want)
	}
	zone, err := time.LoadLocation(name)
	if err != nil {
		return nil, fmt.Errorf("%q: %s: %w", name, want, err)
	}
	return zone, nil
}
