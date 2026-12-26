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
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/soap"
)

const digestType = "http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-username-token-profile-1.0#PasswordDigest"

// usernameToken is a token as a client writes it, with its digest worked out
// apart from the code under test. What is empty is left out.
type usernameToken struct {
	user, password string
	nonce, created string // as they are written
	kind           string // the Type of the password
	digest         string // in place of the right one
}

// newToken is a good token, for a clock that shows at.
func newToken(user, password string, at time.Time) usernameToken {
	return usernameToken{user: user, password: password, nonce: rand64(), kind: digestType,
		created: at.UTC().Format(time.RFC3339Nano)}
}

func rand64() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.StdEncoding.EncodeToString(b)
}

func (u usernameToken) String() string {
	digest := u.digest
	if digest == "" {
		nonce, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(u.nonce)) // a test may want it wrong
		sum := sha1.Sum([]byte(string(nonce) + strings.TrimSpace(u.created) + u.password))
		digest = base64.StdEncoding.EncodeToString(sum[:])
	}
	element := func(name, text string) string {
		if text == "" {
			return ""
		}
		return "<" + name + ">" + text + "</" + name + ">"
	}
	password := "<w:Password>"
	if u.kind != "" {
		password = `<w:Password Type="` + u.kind + `">`
	}
	return "<w:Security><w:UsernameToken>" + element("w:Username", u.user) + password + digest + "</w:Password>" +
		element("w:Nonce", u.nonce) + element("u:Created", u.created) + "</w:UsernameToken></w:Security>"
}

// token is a good token for a camera whose clock is the host's.
func token(user, password string) string { return newToken(user, password, time.Now()).String() }

// refused fails the test unless w refuses a token, as every other one.
func refused(t testing.TB, w *httptest.ResponseRecorder) {
	t.Helper()
	if reason := fault(t, w, http.StatusBadRequest, "s:Sender", "ter:NotAuthorized"); reason != "Sender not Authorized" {
		t.Errorf("the reason is %q", reason)
	}
	if got := w.Header().Get("WWW-Authenticate"); got != "" {
		t.Errorf("there is a challenge: %s", got)
	}
}

// guarded is a handler with one operation, Get, for any user, and a clock.
func guarded(d soap.Device, now func() time.Time) http.Handler {
	return soap.NewHandlerAt(d, false, now, func() string { return "drawn" },
		soap.Service{Namespace: ns.Device, Operations: map[string]soap.Operation{"Get": operation(soap.ReadSystem)}})
}

const get = "<d:Get/>"

// The example of the ONVIF Application Programmer's Guide.
func TestPasswordDigest(t *testing.T) {
	got, err := soap.PasswordDigest("LKqI6G/AikKCQrN0zqZFlg==", "2010-09-16T07:50:45Z", "userpassword")
	if want := "tuOSpGlFlIXsozq4HFNeeGeFLEI="; got != want || err != nil {
		t.Errorf("the digest is %q, %v, want %q", got, err, want)
	}
	if got, err := soap.PasswordDigest("not base64", "2010-09-16T07:50:45Z", "userpassword"); err == nil {
		t.Errorf("a nonce that is not base64 gives %q", got)
	}
}

var noon = time.Date(2027, 1, 6, 12, 0, 0, 0, time.UTC)

func noonClock() time.Time { return noon }

func TestToken(t *testing.T) {
	d := &device{accounts: map[string]account{
		"admin": {"s3cr3t", soap.LevelAdministrator},
		"guest": {"other", soap.LevelUser},
		"é b":   {"pässword", soap.LevelUser},
		"empty": {"", soap.LevelAdministrator},
	}}
	admin := func(change func(*usernameToken)) usernameToken {
		u := newToken("admin", "s3cr3t", noon)
		change(&u)
		return u
	}
	const (
		missing = "the token has no Nonce, or no Created"
		asText  = "the token has no Password of the type PasswordDigest"
		wrong   = "the user or the password is wrong"
	)
	for name, tc := range map[string]struct {
		header string
		reason string // in the log, "" for a good token
	}{
		"right":              {newToken("admin", "s3cr3t", noon).String(), ""},
		"another user":       {newToken("guest", "other", noon).String(), ""},
		"not in ASCII":       {newToken("é b", "pässword", noon).String(), ""},
		"white space around": {strings.ReplaceAll(newToken("admin", "s3cr3t", noon).String(), "><", ">\n\t<"), ""},
		"white space in them": {admin(func(u *usernameToken) {
			u.nonce, u.created, u.user = "\n "+u.nonce+"\t", " "+u.created+"\n", "\n admin "
		}).String(), ""},
		"white space at its digest": {strings.Replace(newToken("admin", "s3cr3t", noon).String(), "</w:Password>", "\n </w:Password>", 1), ""},
		"the wrong password":        {newToken("admin", "S3cr3t", noon).String(), wrong},
		"that of another":           {newToken("admin", "other", noon).String(), wrong},
		"nobody":                    {newToken("nobody", "s3cr3t", noon).String(), wrong},
		"another case":              {newToken("Admin", "s3cr3t", noon).String(), wrong},
		"no user":                   {newToken("", "s3cr3t", noon).String(), wrong},
		"no nonce":                  {admin(func(u *usernameToken) { u.nonce = "" }).String(), missing},
		"an empty nonce":            {admin(func(u *usernameToken) { u.nonce = " " }).String(), missing},
		"no time":                   {admin(func(u *usernameToken) { u.created = "" }).String(), missing},
		"an empty time":             {admin(func(u *usernameToken) { u.created = " " }).String(), missing},
		"a nonce not base64":        {admin(func(u *usernameToken) { u.nonce = "*" }).String(), "the Nonce is not in base64"},
		"a nonce not whole":         {admin(func(u *usernameToken) { u.nonce = strings.TrimRight(u.nonce, "=") }).String(), "the Nonce is not in base64"},
		"not a time":                {admin(func(u *usernameToken) { u.created = "today" }).String(), "the Created is not a date and time"},
		"the password as text":      {admin(func(u *usernameToken) { u.kind, u.digest = strings.Replace(digestType, "Digest", "Text", 1), "s3cr3t" }).String(), asText},
		"a digest said a text":      {admin(func(u *usernameToken) { u.kind = strings.Replace(digestType, "Digest", "Text", 1) }).String(), asText},
		// Without a Type it is a text, WS-Security UsernameToken Profile 1.0 section 3.1.
		"the password without a type": {admin(func(u *usernameToken) { u.kind, u.digest = "", "s3cr3t" }).String(), asText},
		"a digest without a type":     {admin(func(u *usernameToken) { u.kind = "" }).String(), asText},
		"an empty digest":             {admin(func(u *usernameToken) { u.digest = " " }).String(), wrong},
		"half a digest":               {strings.Replace(newToken("admin", "s3cr3t", noon).String(), "=</w:Password>", "</w:Password>", 1), wrong},
		"no password":                 {regexp.MustCompile("<w:Password.*</w:Password>").ReplaceAllString(newToken("admin", "s3cr3t", noon).String(), ""), asText},
		"nothing in it":               {"<w:Security><w:UsernameToken/></w:Security>", missing},
		// Nothing that is known in advance lets anybody in.
		"nobody, without a password":       {newToken("nobody", "", noon).String(), wrong},
		"nobody, with what we drew":        {newToken("nobody", "drawn", noon).String(), wrong},
		"nobody at all, with what we drew": {newToken("", "drawn", noon).String(), wrong},
		"an account without a password":    {newToken("empty", "", noon).String(), wrong},
		"the same, with what we drew":      {newToken("empty", "drawn", noon).String(), wrong},
	} {
		t.Run(name, func(t *testing.T) {
			logged.take()
			w := post(guarded(d, noonClock), envelope(tc.header, get))
			text := logged.take()
			if tc.reason == "" {
				ok(t, w, in(ns.Device, "Done"))
				return
			}
			refused(t, w)
			if !strings.Contains(text, `"level":"debug"`) || strings.Contains(text, `"level":"warn"`) || !strings.Contains(text, `\": `+tc.reason+": s:Sender ter:NotAuthorized") {
				t.Errorf("logged %s", text)
			}
			for _, secret := range []string{"s3cr3t", "S3cr3t", "other", "drawn"} {
				if strings.Contains(text, secret) {
					t.Errorf("a password is in the log: %s", text)
				}
			}
		})
	}
}

// A password that a device gives beside a refusal is not one.
type leaky struct{ device }

func (leaky) Account(string) (string, soap.Level, bool) {
	return "s3cr3t", soap.LevelAdministrator, false
}

func TestToken_NotAnAccount(t *testing.T) {
	h := guarded(&leaky{}, noonClock)
	refused(t, post(h, envelope(newToken("admin", "s3cr3t", noon).String(), get)))
	nonce := challenged(t, post(h, envelope("", get)))
	challenged(t, post(h, envelope("", get), authorization(login{user: "admin", password: "s3cr3t", nonce: nonce}.header())))
}

// The name in the log is cut, and the reply does not have it.
func TestToken_LongName(t *testing.T) {
	logged.take()
	name := strings.Repeat("é", 100000)
	w := post(guarded(&device{}, time.Now), envelope(token(name, "s3cr3t"), get))
	refused(t, w)
	if text := logged.take(); !strings.Contains(text, name[:2*64]) || len(text) > 1000 {
		t.Errorf("logged %d bytes: %.500s", len(text), text)
	}
}

// The Security of a request may hold something else than a token: that is no
// credential.
func TestToken_None(t *testing.T) {
	h := guarded(&device{}, time.Now)
	for _, header := range []string{
		"", "<w:Security/>", "<w:Security><u:Timestamp/></w:Security>",
		// Not where, nor in the namespace, that WS-Security says.
		`<Security xmlns="urn:x"><UsernameToken/></Security>`, "<x>" + token("u", "p") + "</x>",
	} {
		challenged(t, post(h, envelope(header, get)))
	}
}

// The time of a token is that of the camera's clock, up to a minute away.
func TestToken_Time(t *testing.T) {
	const minute = time.Minute
	d := &device{accounts: map[string]account{"admin": {"s3cr3t", soap.LevelAdministrator}}, offset: 3 * time.Hour}
	shown := noon.Add(d.offset)
	h := guarded(d, noonClock)
	for _, tc := range []struct {
		name, created string
		difference    string // logged with a refusal
	}{
		{"now", shown.Format(time.RFC3339), ""},
		{"with a fraction", shown.Format("2006-01-02T15:04:05.000Z07:00"), ""},
		{"without a zone", shown.Format("2006-01-02T15:04:05"), ""},
		{"without a zone, with a fraction", shown.Format("2006-01-02T15:04:05.0000000"), ""},
		{"in another zone", shown.In(time.FixedZone("", 5*3600+1800)).Format(time.RFC3339), ""},
		{"a minute before", shown.Add(-minute).Format(time.RFC3339), ""},
		{"a minute after", shown.Add(minute).Format(time.RFC3339), ""},
		{"over a minute before", shown.Add(-minute - 1).Format(time.RFC3339Nano), "-1m0.000000001s"},
		{"over a minute after", shown.Add(minute + 1).Format(time.RFC3339Nano), "1m0.000000001s"},
		{"the host's time", noon.Format(time.RFC3339), "-3h0m0s"},
		{"local time said to be UTC", shown.Add(-7 * time.Minute).Format(time.RFC3339), "-7m0s"},
		{"the first year", "0001-01-01T00:00:00Z", "-2562047h47m16.854775808s"},
		{"the last year", "9999-12-31T23:59:59Z", "2562047h47m16.854775807s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logged.take()
			u := newToken("admin", "s3cr3t", noon)
			u.created = tc.created
			w := post(h, envelope(u.String(), get))
			warnings := entries(t, "warn")
			if tc.difference == "" {
				ok(t, w, in(ns.Device, "Done"))
				if len(warnings) != 0 {
					t.Errorf("logged %v", warnings)
				}
				return
			}
			refused(t, w)
			if len(warnings) != 1 {
				t.Fatalf("logged %d warnings, want 1", len(warnings))
			}
			got, created := warnings[0], fmt.Sprint(warnings[0]["token"])
			if got["user"] != "admin" || got["camera"] != "2027-01-06T15:00:00Z" || got["difference"] != tc.difference ||
				created[:16] != tc.created[:16] {
				t.Errorf("logged %v, want the difference %s", got, tc.difference)
			}
			// Without the password nobody learns of the clock, in the log either.
			u.password = "wrong"
			refused(t, post(h, envelope(u.String(), get)))
			if warnings := entries(t, "warn"); len(warnings) != 0 {
				t.Errorf("logged for a wrong password: %v", warnings)
			}
		})
	}
}

// A token is good once.
func TestToken_Replay(t *testing.T) {
	d := &device{accounts: map[string]account{
		"admin": {"same", soap.LevelAdministrator}, "guest": {"same", soap.LevelUser}, "other": {"another", soap.LevelUser}}}
	now := noon
	clock := func() time.Time { return now }

	u := newToken("guest", "same", noon)
	u.nonce = base64.StdEncoding.EncodeToString([]byte("0123456789abcdef")) // ends with Zg==
	again := func(change func(*usernameToken)) string {
		v := u
		change(&v)
		return v.String()
	}
	h := guarded(d, clock)
	ok(t, post(h, envelope(u.String(), get)), in(ns.Device, "Done"))
	for name, header := range map[string]string{
		"the same":         u.String(),
		"with white space": again(func(v *usernameToken) { v.nonce, v.created = " "+v.nonce+"\n", "\t"+v.created+" " }),
		// The same bytes: base64 has bits to spare at its end, and lines may be cut.
		"with its nonce written otherwise": again(func(v *usernameToken) { v.nonce = strings.Replace(v.nonce, "Zg==", "Zh==", 1) }),
		"with its nonce in two lines":      again(func(v *usernameToken) { v.nonce = v.nonce[:8] + "\n" + v.nonce[8:] }),
		// The digest has no user in it: with one password for two, a token of the one
		// would let its bearer in as the other.
		"for a user of the same password": again(func(v *usernameToken) { v.user = "admin" }),
	} {
		t.Run(name, func(t *testing.T) {
			refused(t, post(h, envelope(header, get)))
		})
	}
	// Another nonce, or another time, is another token; so is that of another
	// password, and what another camera was given.
	for name, header := range map[string]string{
		"another nonce":    again(func(v *usernameToken) { v.nonce = rand64() }),
		"another time":     again(func(v *usernameToken) { v.created = noon.Add(time.Second).Format(time.RFC3339) }),
		"another password": again(func(v *usernameToken) { v.user, v.password = "other", "another" }),
	} {
		t.Run(name, func(t *testing.T) {
			ok(t, post(h, envelope(header, get)), in(ns.Device, "Done"))
		})
	}
	ok(t, post(guarded(d, clock), envelope(u.String(), get)), in(ns.Device, "Done"))

	t.Run("up to its last instant", func(t *testing.T) {
		h := guarded(d, clock)
		u := newToken("guest", "same", noon)
		now = noon.Add(-time.Minute)
		ok(t, post(h, envelope(u.String(), get)), in(ns.Device, "Done"))
		for _, now = range []time.Time{noon, noon.Add(time.Minute)} {
			refused(t, post(h, envelope(u.String(), get)))
		}
		if got := entries(t, "warn"); len(got) != 0 {
			t.Errorf("the clock is at fault, not the token: %v", got)
		}
	})
	t.Run("whatever becomes of the camera's clock", func(t *testing.T) {
		d := &device{accounts: d.accounts}
		h := guarded(d, clock)
		u := newToken("guest", "same", noon)
		now = noon
		ok(t, post(h, envelope(u.String(), get)), in(ns.Device, "Done"))
		d.offset = time.Hour
		ok(t, post(h, envelope(newToken("guest", "same", noon.Add(d.offset)).String(), get)), in(ns.Device, "Done"))
		d.offset = 0
		refused(t, post(h, envelope(u.String(), get)))
	})
	t.Run("not one refused for the time", func(t *testing.T) {
		h := guarded(d, clock)
		u := newToken("guest", "same", noon)
		now = noon.Add(-time.Hour)
		refused(t, post(h, envelope(u.String(), get)))
		now = noon
		ok(t, post(h, envelope(u.String(), get)), in(ns.Device, "Done"))
	})
	t.Run("not one refused for the password", func(t *testing.T) {
		h := guarded(d, clock)
		u := newToken("guest", "same", noon)
		bad := u
		bad.password = "wrong"
		refused(t, post(h, envelope(bad.String(), get)))
		ok(t, post(h, envelope(u.String(), get)), in(ns.Device, "Done"))
	})
	t.Run("at the same time", func(t *testing.T) {
		h, body := guarded(d, clock), envelope(newToken("guest", "same", noon).String(), get)
		var passed atomic.Int32
		var wg sync.WaitGroup
		for range 32 {
			wg.Go(func() {
				if post(h, body).Code == http.StatusOK {
					passed.Add(1)
				}
			})
		}
		wg.Wait()
		if n := passed.Load(); n != 1 {
			t.Errorf("%d requests passed with one token, want 1", n)
		}
	})
}

// What is remembered is bounded, in number and in time.
func TestUsedTokens(t *testing.T) {
	const most = 4096
	var used soap.UsedTokens
	add := func(name string, at time.Time, want bool) {
		t.Helper()
		if got := used.Add(name, at); got != want {
			t.Errorf("Add(%s) at %v is %v, want %v", name, at, got, want)
		}
	}
	add("first", noon, true)
	add("second", noon, true)
	for i := range most - 2 {
		used.Add(fmt.Sprint(i), noon)
	}
	// Full. One that is there does not push another out.
	add("first", noon, false)
	add("first", noon, false)
	add("one more", noon, true)
	add("second", noon, false)
	add("first", noon, true) // the oldest was forgotten
	add("second", noon, true)
	if n := used.Len(); n != most {
		t.Errorf("%d tokens are remembered, want %d", n, most)
	}
	add("one more", noon.Add(2*time.Minute), false)
	add("one more", noon.Add(2*time.Minute+1), true)
	if n := used.Len(); n != 1 {
		t.Errorf("%d tokens are remembered after two minutes, want 1", n)
	}
}

// An unknown user costs what a known one does: the same work is done, which shows
// without a clock in the memory it takes when what is hashed is long.
func TestUnknownUserCosts(t *testing.T) {
	const long = 100 << 10
	known, unknown := strings.Repeat("u", long), strings.Repeat("u", long-1)+"x"
	h := guarded(&device{accounts: map[string]account{known: {"s3cr3t", soap.LevelAdministrator}}}, noonClock)
	nonce := challenged(t, post(h, envelope("", get)))
	cost := func(f func()) uint64 {
		const runs = 4
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for range runs {
			f()
		}
		runtime.ReadMemStats(&after)
		return (after.TotalAlloc - before.TotalAlloc) / runs
	}
	for name, ask := range map[string]func(user string) func(){
		"token": func(user string) func() {
			u := newToken(user, "wrong", noon)
			u.nonce = strings.Repeat("0123", long/4)
			body := envelope(u.String(), get)
			return func() { refused(t, post(h, body)) }
		},
		"digest": func(user string) func() {
			change := authorization(login{user: user, password: "wrong", nonce: nonce}.header())
			return func() { challenged(t, post(h, envelope("", get), change)) }
		},
	} {
		a, b := cost(ask(known)), cost(ask(unknown))
		if max(a, b)-min(a, b) > long/4 {
			t.Errorf("%s: a known user takes %d bytes, an unknown one %d", name, a, b)
		}
	}
	logged.take()
}
