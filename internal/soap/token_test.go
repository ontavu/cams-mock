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

package soap

import (
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ontavu/go-wsd/v2/gosoap"
)

var testNow = time.Date(2026, 12, 26, 20, 0, 0, 0, time.UTC)

// header is what a client sends as the header of a message, read as the mock
// reads one.
func header(t *testing.T, message string) *Element {
	t.Helper()
	m, err := Parse([]byte(message))
	if err != nil {
		t.Fatal(err)
	}
	return m.Header
}

// signed is a message signed by the library cams-agent signs with.
func signed(username, password string, created time.Time) string {
	msg := gosoap.NewEmptySOAP()
	msg.AddWSSecurityAt(username, password, created)
	return msg.String()
}

func TestCheck(t *testing.T) {
	account := Credentials{Username: "admin", Password: "s3cr3t&<é"}
	good := signed(account.Username, account.Password, testNow)
	// edit changes what a good message says, which it has to say.
	edit := func(old, new string) string {
		if !strings.Contains(good, old) {
			t.Fatalf("no %q in %s", old, good)
		}
		return strings.Replace(good, old, new, 1)
	}
	nonce := regexp.MustCompile(`(?s)<Nonce.*</Nonce>`)
	if !nonce.MatchString(good) {
		t.Fatalf("no nonce in %s", good)
	}
	for _, tc := range []struct {
		title, message string
		accepted       bool
	}{
		{"the account", good, true},
		{"a clock a little slow", signed(account.Username, account.Password, testNow.Add(-4*time.Minute)), true},
		{"a clock a little fast", signed(account.Username, account.Password, testNow.Add(4*time.Minute)), true},
		{"a token too old", signed(account.Username, account.Password, testNow.Add(-6*time.Minute)), false},
		{"a token from the future", signed(account.Username, account.Password, testNow.Add(6*time.Minute)), false},
		{"another password", signed(account.Username, "other", testNow), false},
		{"an empty password", signed(account.Username, "", testNow), false},
		{"another user", signed("root", account.Password, testNow), false},
		{"no header", `<s:Envelope ` + env + `><s:Body/></s:Envelope>`, false},
		{"no token", `<s:Envelope ` + env + `><s:Header/><s:Body/></s:Envelope>`, false},
		{"a password that is no digest", edit("#PasswordDigest", "#PasswordText"), false},
		{"no nonce", nonce.ReplaceAllString(good, ""), false},
		{"no creation time", edit(testNow.Format(time.RFC3339Nano), ""), false},
		{"a creation time changed since", edit("20:00:00Z", "20:00:01Z"), false},
	} {
		t.Run(tc.title, func(t *testing.T) {
			err := account.Check(header(t, tc.message), testNow)
			if accepted := err == nil; accepted != tc.accepted {
				t.Fatalf("Check = %v, want accepted %v", err, tc.accepted)
			}
			if err != nil && !errors.Is(err, faultNotAuthorized) {
				t.Fatalf("%v, want %v", err, faultNotAuthorized)
			}
			if err != nil && strings.Contains(err.Error(), account.Password) {
				t.Fatalf("the password is in %q", err)
			}
		})
	}
}

// The digest itself, against the one example the ONVIF Application Programmer's
// Guide works out, so that the mock and the client above cannot be wrong
// together.
func TestCheckAgainstThePublishedExample(t *testing.T) {
	const message = `<s:Envelope ` + env + `><s:Header><Security xmlns="` + namespaceSecurity + `"><UsernameToken>` +
		`<Username>user</Username>` +
		`<Password Type="` + passwordDigest + `">tuOSpGlFlIXsozq4HFNeeGeFLEI=</Password>` +
		`<Nonce>LKqI6G/AikKCQrN0zqZFlg==</Nonce>` +
		`<Created xmlns="` + namespaceUtility + `">2010-09-16T07:50:45Z</Created>` +
		`</UsernameToken></Security></s:Header><s:Body/></s:Envelope>`
	at := time.Date(2010, 9, 16, 7, 50, 45, 0, time.UTC)
	if err := (Credentials{Username: "user", Password: "userpassword"}).Check(header(t, message), at); err != nil {
		t.Fatal(err)
	}
}
