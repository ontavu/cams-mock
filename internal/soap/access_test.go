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
	"strings"
	"testing"
	"time"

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

// What does not ask for a credential is answered whatever comes with it.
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
	// A right token is remembered as used all the same.
	refused(t, post(asking, envelope(spent, "<d:Read/>")))
}

// watched is a camera that tells whose account it was asked for.
type watched struct {
	device
	asked []string
}

func (w *watched) Account(name string) (string, soap.Level, bool) {
	w.asked = append(w.asked, name)
	return w.device.Account(name)
}

// A right token is good once, whatever it came with: many clients put one on every
// request, and whoever overhears it could use it for an operation of their choice. The
// answer to the first is the same with a token of any sort, or without one: a client
// whose clock is wrong has to get the time. The log says nothing of it.
func TestTokenNotAskedFor(t *testing.T) {
	services := []soap.Service{
		{Namespace: ns.Device, Paths: []string{service}, Operations: map[string]soap.Operation{
			"GetSystemDateAndTime": operation(soap.PreAuth), "Set": operation(soap.WriteSystem)}},
		{Namespace: ns.Media, Paths: []string{"/onvif/media_service"}, Operations: map[string]soap.Operation{
			"DeleteProfile": operation(soap.Actuate)}},
	}
	const set = "<d:Set/>"
	for name, tc := range map[string]struct {
		header, body string
		status       int
	}{
		"an operation for anybody":              {"", "<d:GetSystemDateAndTime/>", 200},
		"an operation that is not offered":      {"", "<d:Other/>", 500},
		"an operation that is unknown":          {"", "<x/>", 400},
		"an operation of another address":       {"", `<DeleteProfile xmlns="` + ns.Media + `"/>`, 400},
		"no operation":                          {"", "", 400},
		"a header block that is not understood": {`<x e:mustUnderstand="1"/>`, set, 500},
	} {
		t.Run(name, func(t *testing.T) {
			d := &watched{device: device{accounts: map[string]account{"admin": {"s3cr3t", soap.LevelAdministrator}}}}
			now := noon
			clock := func() time.Time { return now }
			h := soap.NewHandlerAt(d, false, clock, func() string { return "drawn" }, services...)
			// send gives the answer, and what the log has of it.
			send := func(h http.Handler, token string) (answer, says string) {
				logged.take()
				w := post(h, envelope(token+tc.header, tc.body))
				if w.Code != tc.status {
					t.Errorf("status is %d, want %d: %s", w.Code, tc.status, w.Body)
				}
				for line := range strings.Lines(logged.take()) {
					_, line, _ = strings.Cut(line, `"time":`)
					_, line, _ = strings.Cut(line, ",")
					says += line
				}
				return w.Body.String(), says
			}
			answer, says := send(h, "")
			right, late := newToken("admin", "s3cr3t", noon), newToken("admin", "s3cr3t", noon.Add(2*time.Minute))
			wrong := right
			wrong.nonce, wrong.password = rand64(), "wrong"
			for what, header := range map[string]string{
				"a right token": right.String(), "of another time": late.String(), "of another password": wrong.String(),
				"of nobody": newToken("nobody", "s3cr3t", noon).String(), "empty": "<w:Security><w:UsernameToken/></w:Security>",
				"two of Security": "<w:Security/><w:Security/>",
			} {
				if got, tells := send(h, header); got != answer || tells != says {
					t.Errorf("%s: the answer is %s, want %s\nlogged %s, want %s", what, got, answer, tells, says)
				}
			}
			refused(t, post(h, envelope(right.String(), set)))
			if got, tells := send(h, right.String()); got != answer || tells != says {
				t.Errorf("used: the answer is %s, want %s\nlogged %s, want %s", got, answer, tells, says)
			}
			// What was not a right one of its time is not remembered.
			wrong.password = "s3cr3t"
			ok(t, post(h, envelope(wrong.String(), set)), in(ns.Device, "Done"))
			now = noon.Add(time.Minute)
			ok(t, post(h, envelope(late.String(), set)), in(ns.Device, "Done"))

			// With noAuth none is looked at.
			d.asked = nil
			send(soap.NewHandlerAt(d, true, clock, func() string { return "drawn" }, services...), newToken("admin", "s3cr3t", now).String())
			if len(d.asked) != 0 {
				t.Errorf("the camera is asked for the accounts of %q", d.asked)
			}
		})
	}
	logged.take()
}
