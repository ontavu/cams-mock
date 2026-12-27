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
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"runtime"
	"slices"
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
		missing = "the token has no wsse:Nonce, or no wsu:Created"
		asText  = "the token has no wsse:Password of the type PasswordDigest"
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
			u.nonce, u.created = "\n "+u.nonce+"\t", " "+u.created+"\n"
		}).String(), ""},
		// That of a name counts: it is an xs:string, the AttributedString of WS-Security.
		"white space around the name": {admin(func(u *usernameToken) {
			u.user = "\n admin "
		}).String(), wrong},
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

// A token is one where WS-Security has it, and of its names: a client that writes
// them otherwise fails here as on a camera.
func TestToken_Names(t *testing.T) {
	d := &device{accounts: map[string]account{"admin": {"s3cr3t", soap.LevelAdministrator}, "guest": {"other", soap.LevelUser}}}
	h := guarded(d, noonClock)
	const (
		none     = "no credential: asked for HTTP Digest"
		missing  = "the token has no wsse:Nonce, or no wsu:Created: "
		asText   = "the token has no wsse:Password of the type PasswordDigest: "
		wrong    = "the user or the password is wrong: "
		security = "there is more than one Security: "
		foreign  = `<x:Username xmlns:x="urn:x">guest</x:Username>`
	)
	for name, tc := range map[string]struct {
		change func(token string) string
		reason string // in the log, "" for a good login
	}{
		"as it should be": {func(s string) string { return s }, ""},
		"with other prefixes": {func(s string) string {
			s = strings.NewReplacer("<w:", "<a1:", "</w:", "</a1:", "u:Created", "b1:Created").Replace(s)
			return strings.Replace(s, "<a1:Security", `<a1:Security xmlns:a1="`+ns.WSSE+`" xmlns:b1="`+ns.WSU+`"`, 1)
		}, ""},
		"with no prefix": {func(s string) string {
			s = strings.NewReplacer("<w:", "<", "</w:", "</").Replace(s)
			return strings.Replace(s, "<Security", `<Security xmlns="`+ns.WSSE+`"`, 1)
		}, ""},
		"beside something else": {func(s string) string {
			return strings.Replace(s, "<w:Security>", "<w:Security><u:Timestamp><u:Created>x</u:Created></u:Timestamp>", 1)
		}, ""},
		"with something else": {func(s string) string {
			return strings.Replace(s, "<w:Username>", foreign+"<w:Username>", 1)
		}, ""},
		"beside a token of another": {func(s string) string {
			return strings.Replace(s, "<w:Security>", `<w:Security><x:UsernameToken xmlns:x="urn:x"/>`, 1)
		}, ""},
		"beside a Security of another": {func(s string) string { return `<x:Security xmlns:x="urn:x"/>` + s }, ""},

		"a token of another": {func(s string) string {
			return strings.NewReplacer("<w:UsernameToken>", `<x:UsernameToken xmlns:x="urn:x">`, "</w:UsernameToken>", "</x:UsernameToken>").Replace(s)
		}, none},
		"a token of no namespace": {func(s string) string { return strings.ReplaceAll(s, "w:UsernameToken>", "UsernameToken>") }, none},
		"a token of wsu":          {func(s string) string { return strings.ReplaceAll(s, "w:UsernameToken>", "u:UsernameToken>") }, none},
		"a prefix bound to nothing": {func(s string) string {
			return strings.ReplaceAll(s, "w:UsernameToken>", "zz:UsernameToken>")
		}, none},
		"all of it of another": {func(s string) string {
			return strings.Replace(s, "<w:Security>", `<w:Security xmlns:w="urn:x">`, 1)
		}, none},
		"deeper": {func(s string) string {
			return strings.NewReplacer("<w:UsernameToken>", "<w:Other><w:UsernameToken>", "</w:UsernameToken>", "</w:UsernameToken></w:Other>").Replace(s)
		}, none},
		"in no Security": {func(s string) string {
			return strings.NewReplacer("<w:Security>", "", "</w:Security>", "").Replace(s)
		}, none},
		"a Username of another": {func(s string) string { return strings.ReplaceAll(s, "w:Username>", "u:Username>") }, wrong},
		"a Password of another": {func(s string) string { return strings.ReplaceAll(s, "w:Password", "u:Password") }, asText},
		"a Nonce of another":    {func(s string) string { return strings.ReplaceAll(s, "w:Nonce", "u:Nonce") }, missing},
		"a Created of wsse":     {func(s string) string { return strings.ReplaceAll(s, "u:Created", "w:Created") }, missing},
		"a Nonce deeper": {func(s string) string {
			return strings.NewReplacer("<w:Nonce>", "<w:Other><w:Nonce>", "</w:Nonce>", "</w:Nonce></w:Other>").Replace(s)
		}, missing},
		"a Type with a prefix": {func(s string) string { return strings.Replace(s, " Type=", " w:Type=", 1) }, asText},

		"two of Security, the first right":  {func(s string) string { return s + "<w:Security/>" }, security},
		"two of Security, the second right": {func(s string) string { return "<w:Security/>" + s }, security},
		"two of Security, both right": {func(s string) string {
			return s + newToken("guest", "other", noon).String()
		}, security},
		"two tokens, the first right": {func(s string) string {
			return strings.Replace(s, "</w:Security>", "<w:UsernameToken/></w:Security>", 1)
		}, "there is more than one UsernameToken: "},
		"two tokens, the second right": {func(s string) string {
			return strings.Replace(s, "<w:Security>", "<w:Security><w:UsernameToken/>", 1)
		}, "there is more than one UsernameToken: "},
		"two of Username, the first right": {func(s string) string {
			return strings.Replace(s, "</w:Username>", "</w:Username><w:Username>guest</w:Username>", 1)
		}, "there is more than one Username: "},
		"two of Username, the second right": {func(s string) string {
			return strings.Replace(s, "<w:Username>", "<w:Username>guest</w:Username><w:Username>", 1)
		}, "there is more than one Username: "},
		"two of Password, the first right": {func(s string) string {
			return strings.Replace(s, "</w:Password>", "</w:Password><w:Password>s3cr3t</w:Password>", 1)
		}, "there is more than one Password: "},
		"two of Password, the second right": {func(s string) string {
			return strings.Replace(s, "<w:Password ", "<w:Password>s3cr3t</w:Password><w:Password ", 1)
		}, "there is more than one Password: "},
		"the same Nonce twice": {func(s string) string {
			return regexp.MustCompile("<w:Nonce>.*</w:Nonce>").ReplaceAllString(s, "$0$0")
		}, "there is more than one Nonce: "},
		"the same Created twice": {func(s string) string {
			return regexp.MustCompile("<u:Created>.*</u:Created>").ReplaceAllString(s, "$0$0")
		}, "there is more than one Created: "},

		// The namespace of each is a walk up to the root: a few are looked up, no more.
		"beside three of another": {func(s string) string {
			return strings.Replace(s, "<w:Username>", strings.Repeat(foreign, 3)+"<w:Username>", 1)
		}, ""},
		"beside four of another": {func(s string) string {
			return strings.Replace(s, "<w:Username>", strings.Repeat(foreign, 4)+"<w:Username>", 1)
		}, "there are over 4 of Username: "},
		"before a crowd of others": {func(s string) string {
			return strings.Replace(s, "</w:Username>", "</w:Username>"+strings.Repeat("<x:Username/>", 3000), 1)
		}, "there are over 4 of Username: "},
		"tokens of others alone": {func(string) string {
			return "<w:Security>" + strings.Repeat("<x:UsernameToken/>", 3000) + "</w:Security>"
		}, "there are over 4 of UsernameToken: "},
	} {
		t.Run(name, func(t *testing.T) {
			logged.take()
			w := post(h, envelope(tc.change(newToken("admin", "s3cr3t", noon).String()), get))
			text := logged.take()
			switch tc.reason {
			case "":
				ok(t, w, in(ns.Device, "Done"))
				return
			case none:
				challenged(t, w)
			default:
				refused(t, w)
			}
			if !strings.Contains(text, tc.reason) || strings.Contains(text, "s3cr3t") {
				t.Errorf("logged %s, want %q", text, tc.reason)
			}
		})
	}
	// A wrong Digest is judged before it, and nothing of it where no credential is.
	twice := token("admin", "s3cr3t") + token("admin", "s3cr3t")
	challenged(t, post(h, envelope(twice, get), authorization("Digest x")))
	ok(t, post(soap.NewHandler(d, false, soap.Service{Namespace: ns.Device, Operations: map[string]soap.Operation{
		"Get": operation(soap.PreAuth)}}), envelope(twice, get)), in(ns.Device, "Done"))
}

// blank is a camera with an account that has no name.
type blank struct {
	device
	asked bool
}

func (b *blank) Account(name string) (string, soap.Level, bool) {
	b.asked = b.asked || name == ""
	return "s3cr3t", soap.LevelAdministrator, true
}

// Who gives no name is nobody, whatever the camera says of an account without one.
func TestNoName(t *testing.T) {
	d := &blank{}
	h := guarded(d, noonClock)
	nonce := challenged(t, post(h, envelope("", get)))
	nameless := login{password: "s3cr3t", nonce: nonce}.header()
	unnamed := newToken("", "s3cr3t", noon).String()
	for name, w := range map[string]*httptest.ResponseRecorder{
		"no Username":  post(h, envelope(unnamed, get)),
		"an empty one": post(h, envelope(strings.Replace(unnamed, "<w:Password", "<w:Username/><w:Password", 1), get)),
	} {
		t.Run(name, func(t *testing.T) { refused(t, w) })
	}
	for name, header := range map[string]string{
		"an empty username": nameless,
		"no username":       strings.Replace(nameless, `username="", `, "", 1),
	} {
		t.Run(name, func(t *testing.T) { challenged(t, post(h, envelope("", get), authorization(header))) })
	}
	if d.asked {
		t.Error("the camera is asked for the account without a name")
	}
	// The same with a name, which white space alone is too.
	ok(t, post(h, envelope(newToken("u", "s3cr3t", noon).String(), get)), in(ns.Device, "Done"))
	ok(t, post(h, envelope(newToken(" ", "s3cr3t", noon).String(), get)), in(ns.Device, "Done"))
	ok(t, post(h, envelope("", get), authorization(login{user: "u", password: "s3cr3t", nonce: nonce}.header())), in(ns.Device, "Done"))
}

// The time of a token is that of the camera's clock, up to five minutes away.
func TestToken_Time(t *testing.T) {
	const most = 5 * time.Minute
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
		{"4 min 59 s before", shown.Add(time.Second - most).Format(time.RFC3339), ""},
		{"4 min 59 s after", shown.Add(most - time.Second).Format(time.RFC3339), ""},
		{"five minutes before", shown.Add(-most).Format(time.RFC3339), ""},
		{"five minutes after", shown.Add(most).Format(time.RFC3339), ""},
		{"a nanosecond more before", shown.Add(-most - 1).Format(time.RFC3339Nano), "-5m0.000000001s"},
		{"a nanosecond more after", shown.Add(most + 1).Format(time.RFC3339Nano), "5m0.000000001s"},
		{"5 min 1 s before", shown.Add(-most - time.Second).Format(time.RFC3339), "-5m1s"},
		{"5 min 1 s after", shown.Add(most + time.Second).Format(time.RFC3339), "5m1s"},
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
			if got["user"] != "admin" || got["camera"] != "lab-1" || got["clock"] != "2027-01-06T15:00:00Z" || got["difference"] != tc.difference ||
				created[:16] != tc.created[:16] {
				t.Errorf("logged %v, want the difference %s", got, tc.difference)
			}
			if message := fmt.Sprint(got["message"]); !strings.HasSuffix(message, "the clock of the client over five minutes from the camera's") {
				t.Errorf("logged %q", message)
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
		now = noon.Add(-5 * time.Minute)
		ok(t, post(h, envelope(u.String(), get)), in(ns.Device, "Done"))
		for _, now = range []time.Time{noon, noon.Add(5 * time.Minute)} {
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

// What a token does is not in its digest: were it forgotten, whoever overheard it
// could use it again for something else. No account makes that of another forgotten.
func TestToken_PushedOut(t *testing.T) {
	d := &device{accounts: map[string]account{"admin": {"s3cr3t", soap.LevelAdministrator}, "guest": {"other", soap.LevelUser}}}
	h := soap.NewHandlerAt(d, false, noonClock, func() string { return "drawn" },
		soap.Service{Namespace: ns.Device, Operations: map[string]soap.Operation{
			"Get": operation(soap.ReadSystem), "Set": operation(soap.WriteSystem)}})
	overheard := newToken("admin", "s3cr3t", noon).String()
	ok(t, post(h, envelope(overheard, get)), in(ns.Device, "Done"))
	for range 4096 {
		if w := post(h, envelope(newToken("guest", "other", noon).String(), get)); w.Code != http.StatusOK {
			t.Fatalf("status is %d: %s", w.Code, w.Body)
		}
	}
	refused(t, post(h, envelope(overheard, "<d:Set/>")))
	logged.take()
}

// What is remembered of a token has not the size of its request.
func TestToken_Kept(t *testing.T) {
	d := &device{accounts: map[string]account{"admin": {"s3cr3t", soap.LevelAdministrator}}}
	h := guarded(d, noonClock)
	inUse := func() uint64 {
		var m runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	const tokens, padding = 10, 200 << 10
	before := inUse()
	for range tokens {
		u := newToken("admin", "s3cr3t", noon)
		u.nonce += strings.Repeat(" ", padding)
		ok(t, post(h, envelope(u.String(), get)), in(ns.Device, "Done"))
	}
	if after := inUse(); after > before+tokens*padding/4 {
		t.Errorf("%d bytes are kept for %d tokens", after-before, tokens)
	}
	runtime.KeepAlive(h)
}

// What is remembered is bounded, in number and in time.
func TestUsedTokens(t *testing.T) {
	const most = 4096
	var used soap.UsedTokens
	add := func(name string, at time.Time, want bool) {
		t.Helper()
		if got := used.Add("u", name, at); got != want {
			t.Errorf("Add(%s) at %v is %v, want %v", name, at, got, want)
		}
	}
	add("first", noon, true)
	add("second", noon, true)
	for i := range most - 2 {
		used.Add("u", fmt.Sprint(i), noon)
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
	add("one more", noon.Add(10*time.Minute), false)
	add("one more", noon.Add(10*time.Minute+1), true)
	if n := used.Len(); n != 1 {
		t.Errorf("%d tokens are remembered after ten minutes, want 1", n)
	}
}

// When there is no more room, it is the user with the most tokens who loses the
// oldest of theirs.
func TestUsedTokens_Users(t *testing.T) {
	const most = 4096
	for name, tc := range map[string]struct {
		had       map[string]int // tokens by user, added user by user in the order of their names
		adds      string         // who has one more
		forgotten string         // whose oldest
	}{
		"one alone":                   {map[string]int{"a": most}, "a", "a"},
		"who adds has the most":       {map[string]int{"a": 1, "b": most - 1}, "b", "b"},
		"the same, there first":       {map[string]int{"a": most - 1, "b": 1}, "a", "a"},
		"another has the most":        {map[string]int{"a": 1, "b": most - 2, "c": 1}, "a", "b"},
		"who adds is new":             {map[string]int{"a": 1, "b": most - 1}, "c", "b"},
		"who adds comes to the most":  {map[string]int{"a": most / 2, "b": most / 2}, "b", "b"},
		"two have the most, not both": {map[string]int{"a": 2, "b": most/2 - 1, "c": most/2 - 1}, "a", "b"},
	} {
		t.Run(name, func(t *testing.T) {
			var used soap.UsedTokens
			token := func(user string, i int) string { return fmt.Sprint(user, i) }
			for _, user := range slices.Sorted(maps.Keys(tc.had)) {
				for i := range tc.had[user] {
					if !used.Add(user, token(user, i), noon) {
						t.Fatalf("token %d of %s is there already", i, user)
					}
				}
			}
			if !used.Add(tc.adds, "one more", noon) {
				t.Fatal("the new token is there already")
			}
			// One was forgotten, and it is this one.
			if n := used.Len(); n != most {
				t.Errorf("%d tokens are remembered, want %d", n, most)
			}
			if !used.Add(tc.forgotten, token(tc.forgotten, 0), noon) {
				t.Errorf("the oldest token of %s is still there", tc.forgotten)
			}
		})
	}
}

// An unknown user costs what a known one does: the same work is done, which shows
// without a clock in the memory it takes when what is hashed is long.
func TestUnknownUserCosts(t *testing.T) {
	d := &device{accounts: map[string]account{}}
	h := guarded(d, noonClock)
	nonce := challenged(t, post(h, envelope("", get)))
	for name, tc := range map[string]struct {
		long int // of the name, as far as the way to log in lets it be
		ask  func(user string) func()
	}{
		"token": {100 << 10, func(user string) func() {
			u := newToken(user, "wrong", noon)
			u.nonce = strings.Repeat("0123", len(user)/4)
			body := envelope(u.String(), get)
			return func() { refused(t, post(h, body)) }
		}},
		"digest": {3 << 10, func(user string) func() {
			change := authorization(login{user: user, password: "wrong", nonce: nonce}.header())
			return func() { challenged(t, post(h, envelope("", get), change)) }
		}},
	} {
		known, unknown := strings.Repeat("u", tc.long), strings.Repeat("u", tc.long-1)+"x"
		d.accounts[known] = account{"s3cr3t", soap.LevelAdministrator}
		cost := func(user string) int {
			f := tc.ask(user)
			return int(allocated(func() {
				f()
				if text := logged.take(); !strings.Contains(text, "the user or the password is wrong") {
					t.Fatalf("%s: logged %.500s", name, text)
				}
			}))
		}
		if a, b := cost(known), cost(unknown); max(a, b)-min(a, b) > tc.long/4 {
			t.Errorf("%s: a known user takes %d bytes, an unknown one %d", name, a, b)
		}
	}
}
