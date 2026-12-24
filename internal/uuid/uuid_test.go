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

package uuid_test

import (
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/ontavu/cams-mock/internal/uuid"
)

// The namespace of DNS names, RFC 9562 section 6.6.
const namespaceDNS uuid.UUID = "6ba7b810-9dad-11d1-80b4-00c04fd430c8"

// The vector of RFC 9562, appendix A.4.
func TestV5(t *testing.T) {
	const want uuid.UUID = "2ed6657d-e927-568b-95e1-2665a8aea6a2"
	if got := uuid.V5(namespaceDNS, "www.example.com"); got != want {
		t.Fatalf("V5() = %q, want %q", got, want)
	}
}

// A namespace that is no UUID is a mistake of the program, not an input.
func TestV5_BadNamespace(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("V5() accepted a namespace that is no UUID")
		}
	}()
	uuid.V5("x", "www.example.com")
}

func TestParse(t *testing.T) {
	const canonical = "2ed6657d-e927-568b-95e1-2665a8aea6a2"
	for _, tc := range []struct {
		name string
		in   string
		ok   bool
	}{
		{"canonical", canonical, true},
		{"upper case", "2ED6657D-E927-568B-95E1-2665A8AEA6A2", true},
		{"a URN", "urn:uuid:" + canonical, true},
		{"a URN in upper case", "URN:UUID:2ED6657D-E927-568B-95E1-2665A8AEA6A2", true},
		{"empty", "", false},
		{"one letter", "x", false},
		{"a URN of nothing", "urn:uuid:", false},
		{"a letter too many", canonical + "a", false},
		{"a letter too few", canonical[1:], false},
		{"no hexadecimal", "2ed6657d-e927-568b-95e1-2665a8aea6ag", false},
		{"a hyphen out of place", "2ed6657de-927-568b-95e1-2665a8aea6a2", false},
		{"a hyphen for a digit", "2ed6657d-e927-568b-95e1-2665a8aea6a-", false},
		{"a letter that lowers to ASCII", "urn:uu\u0130d:" + canonical, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := uuid.Parse(tc.in)
			if tc.ok {
				if err != nil || got != canonical {
					t.Fatalf("Parse(%q) = %q, %v, want %q", tc.in, got, err, canonical)
				}
				return
			}
			if !errors.Is(err, uuid.ErrInvalid) || got != "" {
				t.Fatalf("Parse(%q) = %q, %v, want %v", tc.in, got, err, uuid.ErrInvalid)
			}
		})
	}
}

// What a refusal quotes of its input is bounded.
func TestParse_LongInput(t *testing.T) {
	_, err := uuid.Parse(strings.Repeat("a", 1<<16))
	if !errors.Is(err, uuid.ErrInvalid) || len(err.Error()) > 100 {
		t.Fatalf("Parse() = %.200v", err)
	}
}

func FuzzParse(f *testing.F) {
	for _, seed := range []string{"", "x", "urn:uuid:", string(namespaceDNS), namespaceDNS.URN()} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		u, err := uuid.Parse(s)
		if err != nil {
			if !errors.Is(err, uuid.ErrInvalid) || u != "" {
				t.Fatalf("Parse(%q) = %q, %v", s, u, err)
			}
			return
		}
		// What is accepted is canonical: it parses as itself.
		if again, err := uuid.Parse(u.URN()); err != nil || again != u {
			t.Fatalf("Parse(%q) = %q, then %q, %v", s, u, again, err)
		}
	})
}

func TestURN(t *testing.T) {
	const want = "urn:uuid:6ba7b810-9dad-11d1-80b4-00c04fd430c8"
	if got := namespaceDNS.URN(); got != want {
		t.Fatalf("URN() = %q, want %q", got, want)
	}
}

// Version 4 and variant 10, RFC 9562 section 5.4.
func TestV4(t *testing.T) {
	form := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	seen := map[uuid.UUID]bool{}
	// Enough draws that a version or variant left to chance would show.
	for range 100 {
		u := uuid.V4()
		if !form.MatchString(string(u)) || seen[u] {
			t.Fatalf("V4() = %q, seen before: %t", u, seen[u])
		}
		seen[u] = true
	}
}
