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

package discovery

import (
	"encoding/hex"
	"net/url"
	"slices"
	"strings"
	"testing"
	"unicode"

	"github.com/ontavu/cams-mock/internal/uuid"
)

const (
	rfc3986 = nsDiscovery + "/rfc3986"
	rfc2396 = nsDiscovery + "/rfc2396"
	strcmp0 = nsDiscovery + "/strcmp0"
)

func TestMatching_Types(t *testing.T) {
	targets := []Target{&camera{id: cameraID}}
	for _, tc := range []struct {
		name  string
		types string // as on the wire, with the prefixes of datagram
		want  bool
	}{
		{"none", "", true},
		{"ONVIF 1", "dn:NetworkVideoTransmitter", true},
		{"ONVIF 2", "tds:Device", true},
		{"both", "tds:Device dn:NetworkVideoTransmitter", true},
		{"one twice", "tds:Device tds:Device", true},
		{"another device", "dn:NetworkVideoDisplay", false},
		{"one of the two is not ours", "tds:Device dn:NetworkVideoDisplay", false},
		{"the names swapped", "dn:Device", false},
		{"another case", "tds:device", false},
		{"no prefix", "Device", false},
		{"a prefix not declared", "x:Device", false},
		{"one of the two prefixes is not declared", "tds:Device x:Device", false},
		{"two prefixes", "tds:tds:Device", false},
		{"no name", "tds:", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, ok := parse([]byte(datagram("x", `<d:Probe><d:Types>`+tc.types+`</d:Types></d:Probe>`)))
			if !ok {
				t.Fatal("the Probe is dropped")
			}
			if got := len(q.matching(targets)) == 1; got != tc.want {
				t.Fatalf("a Probe for %q matches: %t, want %t", tc.types, got, tc.want)
			}
		})
	}
}

// The example of ONVIF Core section 7.3.2.2.2.
func TestMatchScopes_Core(t *testing.T) {
	have := []string{
		"onvif://www.onvif.org/Profile/Streaming",
		"onvif://www.onvif.org/hardware/D1-566",
		"onvif://www.onvif.org/location/country/china",
		"onvif://www.onvif.org/location/city/bejing",
		"onvif://www.onvif.org/location/building/headquarter",
		"onvif://www.onvif.org/location/floor/R5",
		"onvif://www.onvif.org/name/ARV-453",
	}
	for uri, want := range map[string]bool{
		"onvif://www.onvif.org":                        true,
		"onvif://www.onvif.org/location/country/china": true,
		"onvif://www.onvif.org/hardware/D1":            false,
	} {
		for _, rule := range []string{"", rfc3986, rfc2396} {
			if got := matchScopes(rule, []string{uri})(have); got != want {
				t.Errorf("a Probe for %s, rule %q, matches: %t, want %t", uri, rule, got, want)
			}
		}
	}
}

func TestMatchScopes(t *testing.T) {
	const have = "onvif://www.onvif.org/location/city/Lyon"
	one := func(uri string) []string { return []string{uri} }
	for _, tc := range []struct {
		name        string
		rule        string
		asked, have []string
		want        bool
	}{
		{"the same", rfc3986, one(have), one(have), true},
		{"the scheme and the authority in another case", rfc3986, one("ONVIF://WWW.onvif.ORG/location"), one(have), true},
		{"another scheme", rfc3986, one("http://www.onvif.org/location"), one(have), false},
		{"another authority", rfc3986, one("onvif://www.onvif.com/location"), one(have), false},
		{"another port", rfc3986, one("onvif://www.onvif.org:80/location"), one(have), false},
		{"the path in another case", rfc3986, one("onvif://www.onvif.org/location/city/lyon"), one(have), false},
		{"part of a segment", rfc3986, one("onvif://www.onvif.org/loc"), one(have), false},
		{"longer than the scope", rfc3986, one(have + "/3"), one(have), false},
		{"other segments first", rfc3986, one("onvif://www.onvif.org/city/Lyon"), one(have), false},
		{"a slash at the end", rfc3986, one("onvif://www.onvif.org/location/"), one(have), true},
		{"a slash at the end of all of it", rfc3986, one(have + "/"), one(have), true},
		{"a slash at the end of the scope", rfc3986, one(have), one(have + "/"), true},
		{"a slash alone", rfc3986, one("onvif://www.onvif.org/"), one("onvif://www.onvif.org"), true},
		{"two slashes at the end", rfc3986, one("onvif://www.onvif.org/location//"), one(have), false},
		{"percent-encoded for nothing", rfc3986, one("onvif://www.onvif.org/l%6fcation"), one(have), true},
		{"percent-encoded in the scope", rfc3986, one("a://b/c d"), one("a://b/c%20d/e"), true},
		{"hexadecimal in another case", rfc3986, one("a://b/%C3%A9"), one("a://b/%c3%a9"), true},
		{"a slash percent-encoded is no separator", rfc3986, one("onvif://www.onvif.org/location%2Fcity"), one(have), false},
		{"nor is it in the scope", rfc3986, one("onvif://www.onvif.org/a"), one("onvif://www.onvif.org/a%2Fb"), false},
		{"badly percent-encoded", rfc3986, one("onvif://www.onvif.org/%zz"), one("onvif://www.onvif.org/%zz"), false},
		{"a scope badly percent-encoded", rfc3986, one("onvif://www.onvif.org"), one("onvif://www.onvif.org/%zz"), false},
		{"a dot", rfc3986, one("onvif://www.onvif.org/./location"), one("onvif://www.onvif.org/./location"), false},
		{"two dots", rfc3986, one("onvif://www.onvif.org/location/.."), one("onvif://www.onvif.org/location/.."), false},
		{"a plus is no space", rfc3986, one("a:b+c"), one("a:b c"), false},
		{"a dot, percent-encoded", rfc3986, one("a://b/%2e"), one("a://b/%2e"), false},
		{"two dots, percent-encoded", rfc3986, one("a://b/%2E%2e"), one("a://b/%2E%2e"), false},
		{"two dots further in the scope", rfc3986, one("onvif://www.onvif.org/location"), one(have + "/../x"), false},
		{"three dots", rfc3986, one("onvif://www.onvif.org/..."), one("onvif://www.onvif.org/..."), true},
		{"a query and a fragment asked for", rfc3986, one("onvif://www.onvif.org/location?city=a/../b#c"), one(have), true},
		{"a query and a fragment of the scope", rfc3986, one(have), one(have + "?a=1#b"), true},
		{"a fragment alone", rfc3986, one("onvif://www.onvif.org/location#c"), one(have), true},
		{"a fragment alone, of the scope", rfc3986, one(have), one(have + "#b"), true},
		{"a query after no path", rfc3986, one("onvif://www.onvif.org?x"), one(have), true},
		{"a URN", rfc3986, one("urn:uuid:" + string(cameraID)), one("URN:uuid:" + string(cameraID)), true},
		{"another URN", rfc3986, one("urn:uuid"), one("urn:uuid:" + string(cameraID)), false},
		{"no scheme", rfc3986, one("//www.onvif.org/location"), one(have), false},
		{"no scheme on either side", rfc3986, one("location"), one("location"), false},
		{"a word", rfc3986, one("Lyon"), one(have), false},

		{"strcmp0, the same", strcmp0, one(have), one(have), true},
		{"strcmp0, the beginning", strcmp0, one("onvif://www.onvif.org"), one(have), false},
		{"strcmp0, another case", strcmp0, one("ONVIF" + have[len("onvif"):]), one(have), false},
		{"strcmp0, no URI", strcmp0, one("Lyon"), one("Lyon"), true},
		{"strcmp0, two dots", strcmp0, one("a:b/.."), one("a:b/.."), true},

		{"a rule not known", nsDiscovery + "/ldap", one(have), one(have), false},
		{"the rule of OASIS 1.1", "http://docs.oasis-open.org/ws-dd/ns/discovery/2009/01/rfc3986",
			one(have), one(have), false},
		{"nothing asked for, a rule not known", nsDiscovery + "/ldap", nil, one(have), true},

		{"nothing asked for", rfc3986, nil, one(have), true},
		{"no scope", rfc3986, one(have), nil, false},
		{"by two scopes", rfc3986, []string{"a:b", have}, []string{have, "a:b"}, true},
		{"one of two", rfc3986, []string{"a:c", have}, []string{have, "a:b"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchScopes(tc.rule, tc.asked)(tc.have); got != tc.want {
				t.Fatalf("matchScopes(%q, %q)(%q) = %t, want %t", tc.rule, tc.asked, tc.have, got, tc.want)
			}
		})
	}
}

// A Probe is answered by every camera that matches, by its types and its scopes; a
// Resolve by the camera that it names.
func TestMatching(t *testing.T) {
	ids := []uuid.UUID{cameraID, "aaaaaaaa-0000-4000-8000-000000000001", "aaaaaaaa-0000-4000-8000-000000000002"}
	var targets []Target
	for i, id := range ids {
		targets = append(targets, &camera{id: id, scopes: []string{"a:all", "a:only/" + string(rune('0'+i))}})
	}
	for _, tc := range []struct {
		name, body string
		want       []int
	}{
		{"for all", `<d:Probe/>`, []int{0, 1, 2}},
		{"for a scope of all", `<d:Probe><d:Scopes>a:all</d:Scopes></d:Probe>`, []int{0, 1, 2}},
		{"for the scope of one", `<d:Probe><d:Scopes>a:only/1</d:Scopes></d:Probe>`, []int{1}},
		{"for the scopes of two", `<d:Probe><d:Scopes>a:only/1 a:only/2</d:Scopes></d:Probe>`, nil},
		{"a scope of all and the type of none",
			`<d:Probe><d:Types>dn:Other</d:Types><d:Scopes>a:all</d:Scopes></d:Probe>`, nil},
		{"by a rule", `<d:Probe><d:Scopes MatchBy="` + strcmp0 + `">a:only</d:Scopes></d:Probe>`, nil},
		{"Resolve", resolveOf(ids[1].URN()), []int{1}},
		{"Resolve in upper case", resolveOf(strings.ToUpper(ids[2].URN())), []int{2}},
		{"Resolve of another", resolveOf(answerID.URN()), nil},
		{"Resolve of nothing", resolveOf(""), nil},
		{"Resolve without an endpoint", `<d:Resolve/>`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, ok := parse([]byte(datagram("x", tc.body)))
			if !ok {
				t.Fatal("the request is dropped")
			}
			if got := q.matching(targets); !slices.Equal(got, tc.want) {
				t.Fatalf("matching() = %v, want %v", got, tc.want)
			}
		})
	}
}

// The rule of RFC 3986, compared with another way of saying it: the text of a URI
// without what does not count begins with that of the other.
func FuzzMatchScope(f *testing.F) {
	for _, seed := range [][2]string{
		{"onvif://www.onvif.org", "onvif://www.onvif.org/name/a"},
		{"onvif://www.onvif.org/name/", "ONVIF://www.onvif.org/name/%61?b#c"},
		{"onvif://www.onvif.org/a%2Fb", "onvif://www.onvif.org/a/b"},
		{"urn:a:b", "urn:a:b/c"}, {"a:b+c", "a:b%20c"}, {"a:/..", "a:/.."}, {"a://", "a:"}, {"", "%"}, {"a:%zz", "a:%"},
	} {
		f.Add(seed[0], seed[1])
	}
	f.Fuzz(func(t *testing.T, asked, have string) {
		a, askedValid := plain(asked)
		h, haveValid := plain(have)
		want := askedValid && haveValid && strings.HasPrefix(h, a)
		for _, rule := range []string{"", rfc3986, rfc2396} {
			if got := matchScopes(rule, []string{asked})([]string{have}); got != want {
				t.Errorf("matchScopes(%q, %q)(%q) = %t, want %t", rule, asked, have, got, want)
			}
		}
		if got := matchScopes(strcmp0, []string{asked})([]string{have}); got != (asked == have) {
			t.Errorf("matchScopes(%q, %q)(%q) = %t", strcmp0, asked, have, got)
		}
	})
}

// plain writes a URI with its scheme and authority in one case and each segment in
// hexadecimal, a slash after each. It is false for one that matches nothing.
func plain(uri string) (string, bool) {
	uri, _, _ = strings.Cut(uri, "#")
	uri, _, _ = strings.Cut(uri, "?")
	scheme, rest, ok := strings.Cut(uri, ":")
	if !ok || scheme == "" || strings.Contains(scheme, "/") {
		return "", false
	}
	authority := ""
	if after, found := strings.CutPrefix(rest, "//"); found {
		end := strings.IndexByte(after, '/')
		if end < 0 {
			end = len(after)
		}
		authority, rest = after[:end], after[end:]
	}
	text := hex.EncodeToString([]byte(strings.Map(folded, scheme))) + ":" +
		hex.EncodeToString([]byte(strings.Map(folded, authority))) + "/"
	rest = strings.TrimSuffix(rest, "/")
	if rest == "" {
		return text, true
	}
	for segment := range strings.SplitSeq(rest, "/") {
		decoded, err := url.PathUnescape(segment)
		if err != nil || decoded == "." || decoded == ".." {
			return "", false
		}
		text += hex.EncodeToString([]byte(decoded)) + "/"
	}
	return text, true
}

// folded is the same for the letters that strings.EqualFold holds for equal.
func folded(r rune) rune {
	least := r
	for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
		least = min(least, next)
	}
	return least
}
