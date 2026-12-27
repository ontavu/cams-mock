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
	"encoding/xml"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/ontavu/cams-mock/internal/ns"
)

// matching gives the places, among the targets, of those that q looks for. It
// calls the targets, and brings up to date what is kept of the scopes of each.
func (q request) matching(targets []Target, kept []scopeList) []int {
	var found []int
	switch q.kind {
	case probe:
		if !matchTypes(q.types) {
			return nil
		}
		match := matchScopes(q.matchBy, q.scopes)
		for i, t := range targets {
			kept[i].update(t.ScopeURIs())
			if match(kept[i]) {
				found = append(found, i)
			}
		}
	case resolve:
		for i, t := range targets {
			if strings.EqualFold(q.endpoint, t.UUID().URN()) {
				return []int{i}
			}
		}
	}
	return found
}

// matchTypes tells whether a camera is all that is asked for, by namespace and
// name. They are the names in types.
func matchTypes(asked []xml.Name) bool {
	return !slices.ContainsFunc(asked, func(n xml.Name) bool {
		return n != xml.Name{Space: nsNetwork, Local: "NetworkVideoTransmitter"} &&
			n != xml.Name{Space: ns.Device, Local: "Device"}
	})
}

// matchScopes gives what tells whether each of the scopes asked for matches one of
// a camera's, by a rule of WS-Discovery. The rule of ONVIF Core section 7.3.3 is
// the default, and that of WS-Discovery itself, April 2005, is the same but for the
// RFC it refers to. Nothing matches by a rule that is not known.
func matchScopes(rule string, asked []string) func(have scopeList) bool {
	never := func(scopeList) bool { return false }
	if len(asked) == 0 {
		return func(scopeList) bool { return true }
	}
	switch rule {
	case "", nsDiscovery + "/rfc3986", nsDiscovery + "/rfc2396":
		wanted := scopesOf(asked)
		if len(wanted) < len(asked) {
			return never
		}
		return func(have scopeList) bool {
			return !slices.ContainsFunc(wanted, func(s scope) bool { return !slices.ContainsFunc(have.split, s.begins) })
		}
	case nsDiscovery + "/strcmp0":
		return func(have scopeList) bool {
			return !slices.ContainsFunc(asked, func(s string) bool { return !slices.Contains(have.uris, s) })
		}
	}
	return never
}

// scopeList is the scopes of a camera, as they were when a request last looked at them.
// They are kept split: to split those of 32 cameras again takes eight times as long as to
// read a small Probe.
type scopeList struct {
	uris  []string
	split []scope // those of uris that may match by the rule of RFC 3986
}

// update makes l the list of these scopes. They are compared at each request, which takes
// little, and so a change is seen whatever else the target says of it.
func (l *scopeList) update(uris []string) {
	if !slices.Equal(l.uris, uris) {
		// A copy, or a change that the target makes in its own list would not be seen.
		l.uris, l.split = slices.Clone(uris), scopesOf(uris)
	}
}

// scope is what the rule of RFC 3986 looks at in a URI.
type scope struct {
	scheme, authority string
	path              []string // its segments, without their percent-encoding
}

// The parts of a URI, as RFC 3986 appendix B splits it, but that the scheme is
// needed: the scheme, the authority and the path.
var uriParts = regexp.MustCompile(`^([^:/?#]+):(?://([^/?#]*))?([^?#]*)`)

// scopesOf splits URIs, and leaves out those that match nothing: what is no URI,
// and what has a segment "." or "..".
func scopesOf(uris []string) []scope {
	var all []scope
	for _, uri := range uris {
		parts := uriParts.FindStringSubmatch(uri)
		if parts == nil {
			continue
		}
		if path, ok := segments(parts[3]); ok {
			all = append(all, scope{scheme: parts[1], authority: parts[2], path: path})
		}
	}
	return all
}

// segments splits a path. A slash at its end counts for nothing.
func segments(path string) ([]string, bool) {
	path = strings.TrimSuffix(path, "/")
	if path == "" {
		return nil, true
	}
	all := strings.Split(path, "/")
	for i, s := range all {
		// After the split, or a slash that is percent-encoded would separate.
		decoded, err := url.PathUnescape(s)
		if err != nil || decoded == "." || decoded == ".." {
			return nil, false
		}
		all[i] = decoded
	}
	return all, true
}

// begins tells whether s matches the scope of a camera: its path is that of the
// scope, or the first segments of it.
func (s scope) begins(have scope) bool {
	return strings.EqualFold(s.scheme, have.scheme) && strings.EqualFold(s.authority, have.authority) &&
		len(s.path) <= len(have.path) && slices.Equal(s.path, have.path[:len(s.path)])
}
