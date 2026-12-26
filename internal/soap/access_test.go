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

package soap_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/soap"
)

// Table 7 of ONVIF Core section 5.12.2.3, through both ways to log in.
func TestAccess(t *testing.T) {
	const (
		a  = soap.LevelAdministrator
		o  = soap.LevelOperator
		u  = soap.LevelUser
		no = soap.LevelAnonymous
	)
	table := []struct {
		name    string
		access  soap.Access
		allowed []soap.Level
	}{
		{"PreAuth", soap.PreAuth, []soap.Level{a, o, u, no, "", "administrator"}}, // nobody is asked who they are
		{"ReadSystem", soap.ReadSystem, []soap.Level{a, o, u}},
		{"ReadSystemSensitive", soap.ReadSystemSensitive, []soap.Level{a, o}},
		{"ReadSystemSecret", soap.ReadSystemSecret, []soap.Level{a}},
		{"WriteSystem", soap.WriteSystem, []soap.Level{a}},
		{"Unrecoverable", soap.Unrecoverable, []soap.Level{a}},
		{"ReadMedia", soap.ReadMedia, []soap.Level{a, o, u}},
		{"Actuate", soap.Actuate, []soap.Level{a, o}},
		// An operation whose class was forgotten is for nobody.
		{"None", soap.Access(0), nil},
		{"Unknown", soap.Access(99), nil},
	}
	operations := map[string]soap.Operation{}
	for _, line := range table {
		operations[line.name] = operation(line.access)
	}
	accounts := map[string]account{}
	levels := []soap.Level{a, o, u, no, "", "administrator"}
	for _, level := range levels {
		accounts["user-"+string(level)] = account{"password", level}
	}
	services := soap.Service{Namespace: ns.Device, Operations: operations}
	h := soap.NewHandler(&device{accounts: accounts}, false, services)
	free := soap.NewHandler(&device{accounts: accounts}, true, services)
	nonce := challenged(t, post(h, envelope("", "<d:Unrecoverable/>")))
	for _, line := range table {
		for _, level := range levels {
			t.Run(fmt.Sprintf("%s by %q", line.name, level), func(t *testing.T) {
				user, body := "user-"+string(level), "<d:"+line.name+"/>"
				withToken := post(h, envelope(token(user, "password"), body))
				withDigest := post(h, envelope("", body), authorization(login{user: user, password: "password", nonce: nonce}.header()))
				for _, w := range []*httptest.ResponseRecorder{withToken, withDigest} {
					if slices.Contains(line.allowed, level) {
						ok(t, w, in(ns.Device, "Done"))
						continue
					}
					if reason := fault(t, w, http.StatusBadRequest, "s:Sender", "ter:NotAuthorized"); reason != "Sender not Authorized" {
						t.Errorf("the reason is %q", reason)
					}
				}
			})
		}
		// Without authentication everybody may do everything.
		ok(t, post(free, envelope("", "<d:"+line.name+"/>")), in(ns.Device, "Done"))
	}
}

// What does not ask for a credential does not look at one, be it wrong.
func TestNoCredentialLookedAt(t *testing.T) {
	d := &device{accounts: map[string]account{"u": {"p", soap.LevelUser}}}
	services := soap.Service{Namespace: ns.Device, Operations: map[string]soap.Operation{
		"Free": operation(soap.PreAuth), "Read": operation(soap.ReadSystem), "Kept": operation(soap.Unrecoverable),
	}}
	asking, free := soap.NewHandler(d, false, services), soap.NewHandler(d, true, services)
	spent := token("u", "p")
	for name, tc := range map[string]struct {
		header string
		change func(*http.Request)
	}{
		"none":           {},
		"a token":        {header: token("u", "p")},
		"a wrong token":  {header: token("u", "wrong")},
		"an empty token": {header: "<w:Security><w:UsernameToken/></w:Security>"},
		"the same token": {header: spent},
		"again":          {header: spent},
		"a digest":       {change: authorization("Digest username=\"u\"")},
		"a wrong scheme": {change: authorization("Basic dTpw")},
	} {
		t.Run(name, func(t *testing.T) {
			change := tc.change
			if change == nil {
				change = func(*http.Request) {}
			}
			ok(t, post(asking, envelope(tc.header, "<d:Free/>"), change), in(ns.Device, "Done"))
			ok(t, post(free, envelope(tc.header, "<d:Free/>"), change), in(ns.Device, "Done"))
			ok(t, post(free, envelope(tc.header, "<d:Kept/>"), change), in(ns.Device, "Done"))
		})
	}
	// Nor is it remembered as used.
	ok(t, post(asking, envelope(spent, "<d:Read/>")), in(ns.Device, "Done"))
	refused(t, post(asking, envelope(spent, "<d:Read/>")))
}
