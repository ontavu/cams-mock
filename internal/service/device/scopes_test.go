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

package device_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ontavu/cams-mock/internal/camera"
)

// scopeRequest asks for a change of the scopes, in elements of that name.
func scopeRequest(operation, element string, scopes ...string) string {
	var all []string
	for _, scope := range scopes {
		all = append(all, in("tds:"+element, scope))
	}
	return request(operation, all...)
}

// scopesReply is the reply of GetScopes of the camera with these configurable scopes.
func scopesReply(configurable ...string) string {
	blocks := []string{strings.TrimSuffix(scopesTree, scopeTree("Configurable", labScope))}
	for _, scope := range configurable {
		blocks = append(blocks, scopeTree("Configurable", scope))
	}
	return nest("tds:GetScopesResponse", blocks...)
}

func TestScopes(t *testing.T) {
	l := start(t)
	const fixed = "onvif://www.onvif.org/name/lab-1"
	// The list replaces the configurable ones: a fixed one in it is skipped, ONVIF Core
	// section 8.3.15.
	l.accepts(t, scopeRequest("SetScopes", "Scopes", " urn:a ", fixed, "urn:b&amp;b", "urn:a"))
	l.answers(t, "<tds:GetScopes/>", scopesReply("urn:a", "urn:b&b"))
	l.accepts(t, scopeRequest("AddScopes", "ScopeItem", "urn:c", "urn:a", fixed))
	l.answers(t, "<tds:GetScopes/>", scopesReply("urn:a", "urn:b&b", "urn:c"))
	l.answers(t, scopeRequest("RemoveScopes", "ScopeItem", " urn:c ", "urn:a"),
		"tds:RemoveScopesResponse\n  tds:ScopeItem \"urn:c\"\n  tds:ScopeItem \"urn:a\"\n")
	l.answers(t, "<tds:GetScopes/>", scopesReply("urn:b&b"))

	const (
		noScope = "Sender ter:InvalidArgVal ter:NoScope"
		tooMany = "Receiver ter:Action ter:TooManyScopes"
	)
	l.refuses(t, scopeRequest("RemoveScopes", "ScopeItem", "urn:b&amp;b", fixed), "Sender ter:OperationProhibited ter:FixedScope")
	l.refuses(t, scopeRequest("RemoveScopes", "ScopeItem", "urn:b&amp;b", "urn:none"), noScope)
	l.refuses(t, scopeRequest("RemoveScopes", "ScopeItem", "urn:b&amp;b", "urn:b&amp;b"), noScope)
	l.refuses(t, scopeRequest("RemoveScopes", "ScopeItem", ""), noScope)
	for _, bad := range []string{"", "no-scheme", "urn:two words", "urn:" + strings.Repeat("a", 253)} {
		l.refuses(t, scopeRequest("SetScopes", "Scopes", "urn:good", bad), invalidValue)
		l.refuses(t, scopeRequest("AddScopes", "ScopeItem", "urn:good", bad), invalidValue)
	}
	var many []string
	for n := range camera.MaxScopes + 1 {
		many = append(many, fmt.Sprintf("urn:%d", n))
	}
	l.refuses(t, scopeRequest("SetScopes", "Scopes", many...), tooMany)
	l.refuses(t, scopeRequest("AddScopes", "ScopeItem", many[:camera.MaxScopes]...), tooMany)
	l.accepts(t, scopeRequest("SetScopes", "Scopes", many[:camera.MaxScopes]...))
	l.refuses(t, scopeRequest("AddScopes", "ScopeItem", "urn:one-more"), tooMany)
	for _, empty := range []string{"<tds:SetScopes/>", "<tds:AddScopes/>", "<tds:RemoveScopes/>",
		// The elements of one are not those of another.
		scopeRequest("SetScopes", "ScopeItem", "urn:a"), scopeRequest("AddScopes", "Scopes", "urn:a")} {
		l.refuses(t, empty, invalidArgs)
	}
}

func TestDiscoveryMode(t *testing.T) {
	l := start(t)
	mode := func(mode string) {
		t.Helper()
		l.accepts(t, request("SetDiscoveryMode", in("tds:DiscoveryMode", " "+mode+" ")))
		l.answers(t, "<tds:GetDiscoveryMode/>", "tds:GetDiscoveryModeResponse\n  tds:DiscoveryMode \""+mode+"\"\n")
		if got := l.cam.Discoverable(); got != (mode == "Discoverable") {
			t.Errorf("after %s, the camera is discoverable: %v", mode, got)
		}
	}
	// What is refused changes neither of the two.
	refused := func() {
		t.Helper()
		for _, bad := range []string{"", "Hidden", "discoverable", "nondiscoverable"} {
			l.refuses(t, request("SetDiscoveryMode", in("tds:DiscoveryMode", bad)), invalidValue)
		}
	}
	refused()
	mode("NonDiscoverable")
	refused()
	mode("Discoverable")
}
