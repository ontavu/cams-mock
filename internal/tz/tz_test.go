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
package tz_test

import (
	"testing"
	"time"
	_ "time/tzdata" // for a machine without zones

	"github.com/ontavu/cams-mock/internal/tz"
)

func TestLoad(t *testing.T) {
	for _, name := range []string{"UTC", "Europe/Paris"} {
		zone, err := tz.Load(name)
		if err != nil {
			t.Fatal(err)
		}
		if zone.String() != name {
			t.Errorf("Load(%q) = %v", name, zone)
		}
	}
	paris, err := tz.Load("Europe/Paris")
	if err != nil {
		t.Fatal(err)
	}
	if got := time.Unix(0, 0).In(paris).Format(time.RFC3339); got != "1970-01-01T01:00:00+01:00" {
		t.Errorf("the epoch in Paris is %s", got)
	}
}

func TestLoad_Refused(t *testing.T) {
	const want = ": want a zone of the IANA database, as UTC or Europe/Paris"
	for _, tc := range []struct{ name, says string }{
		{"", `""` + want},
		{"Local", `"Local"` + want},
		{"localtime", `"localtime"` + want},
		{"posixrules", `"posixrules"` + want},
		{"Mars", `"Mars"` + want + ": unknown time zone Mars"},
		{"../UTC", `"../UTC"` + want + ": time: invalid location name"},
	} {
		zone, err := tz.Load(tc.name)
		if err == nil {
			t.Errorf("Load(%q) = %v, want an error", tc.name, zone)
			continue
		}
		if zone != nil || err.Error() != tc.says {
			t.Errorf("Load(%q) = %v, %q, want %q", tc.name, zone, err, tc.says)
		}
	}
}
