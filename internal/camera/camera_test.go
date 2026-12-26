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

package camera

import (
	"errors"
	"strings"
	"testing"
)

func TestNew(t *testing.T) {
	const uuid = "00000000-0000-4000-8000-000000000011"
	for _, tc := range []struct {
		title, name, uuid string
		valid             bool
	}{
		{"a name alone", "front-door", "", true},
		{"a name and an identifier", "home-1.front_door", uuid, true},
		{"the longest name", strings.Repeat("a", 63), "", true},
		{"no name", "", "", false},
		{"a name too long", strings.Repeat("a", 64), "", false},
		{"a name that would need escaping in a scope", "front door", "", false},
		{"a name that would add a segment to a scope", "front/door", "", false},
		{"a name on two lines", "front\ndoor", "", false},
		{"a name with a line after it", "front\n", "", false},
		{"an identifier in upper case", "a", strings.ToUpper("0000000a-0000-4000-8000-000000000011"), false},
		{"an identifier with its prefix", "a", "urn:uuid:" + uuid, false},
		{"an identifier that is no UUID", "a", "front-door", false},
	} {
		t.Run(tc.title, func(t *testing.T) {
			c, err := New(tc.name, tc.uuid)
			if valid := err == nil; valid != tc.valid {
				t.Fatalf("New(%q, %q) = %v, want valid %v", tc.name, tc.uuid, err, tc.valid)
			}
			if err != nil {
				if !errors.Is(err, ErrNotValid) {
					t.Fatalf("%v does not wrap ErrNotValid", err)
				}
				return
			}
			if tc.uuid != "" && c.UUID != tc.uuid {
				t.Fatalf("identifier %q, want the one given", c.UUID)
			}
		})
	}
}

// The identifier a name makes is for good: a camera that got another one after
// an upgrade would come back to the hub as another camera, with no archive.
func TestIdentifierOfANameNeverChanges(t *testing.T) {
	for name, want := range map[string]string{
		"cams-mock":         "f2420380-85d0-89c9-83be-6fef82182228",
		"home-1-front-door": "3647c606-a3b6-8704-bf42-ad94d38c6148",
	} {
		c, err := New(name, "")
		if err != nil {
			t.Fatal(err)
		}
		if c.UUID != want {
			t.Errorf("the identifier of %q is %s, want %s", name, c.UUID, want)
		}
		if got := c.EndpointReference(); got != "urn:uuid:"+want {
			t.Errorf("endpoint reference %q", got)
		}
	}
}

func TestProfile(t *testing.T) {
	c, err := New("a", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range c.Profiles {
		if got, ok := c.Profile(p.Token); !ok || got != p {
			t.Errorf("Profile(%q) = %v, %v", p.Token, got, ok)
		}
	}
	if _, ok := c.Profile("none"); ok {
		t.Error("a profile of a token the camera does not have")
	}
}
