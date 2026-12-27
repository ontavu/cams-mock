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
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/soap"
)

func authorization(value string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Authorization", value) }
}

// login is a client that logs in by HTTP Digest, RFC 2617, apart from the code
// under test. What is empty takes the usual value; what is "-" is left out.
type login struct {
	user, password, nonce string

	method, uri, realm, algorithm, qop, nc, cnonce string
}

func (l login) header() string {
	or := func(value, usual string) string {
		switch value {
		case "":
			return usual
		case "-":
			return ""
		}
		return value
	}
	sum := func(parts ...string) string {
		b := md5.Sum([]byte(strings.Join(parts, ":")))
		return hex.EncodeToString(b[:])
	}
	method, uri, realm := or(l.method, "POST"), or(l.uri, service), or(l.realm, "cams-mock")
	algorithm, qop, nc, cnonce := or(l.algorithm, "MD5"), or(l.qop, "auth"), or(l.nc, "00000001"), or(l.cnonce, "0a4f113b")
	secret, target := sum(l.user, realm, l.password), sum(method, uri)
	response := sum(secret, l.nonce, target)
	if qop != "" {
		response = sum(secret, l.nonce, nc, cnonce, qop, target)
	}
	var b strings.Builder
	quote := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	b.WriteString("Digest ")
	for _, p := range []struct{ name, value string }{
		{"username", quote.Replace(l.user)}, {"realm", realm}, {"nonce", l.nonce}, {"uri", uri}, {"response", response},
		{"algorithm", algorithm}, {"cnonce", cnonce}, {"nc", nc}, {"qop", qop},
	} {
		switch {
		case p.value == "":
		case p.name == "algorithm", p.name == "nc", p.name == "qop":
			fmt.Fprintf(&b, "%s=%s, ", p.name, p.value)
		default:
			fmt.Fprintf(&b, `%s="%s", `, p.name, p.value)
		}
	}
	return strings.TrimSuffix(b.String(), ", ")
}

var challengePattern = regexp.MustCompile(`^Digest realm="cams-mock", qop="auth", algorithm=MD5, nonce="([0-9a-f]+)"(, stale=true)?$`)

// challengeOf fails the test unless w asks for HTTP Digest, and gives the nonce
// and whether the one that was used is stale.
func challengeOf(t testing.TB, w *httptest.ResponseRecorder) (nonce string, stale bool) {
	t.Helper()
	plain(t, w, http.StatusUnauthorized)
	values := w.Header().Values("WWW-Authenticate")
	if len(values) != 1 {
		t.Fatalf("%d challenges, want 1", len(values))
	}
	parts := challengePattern.FindStringSubmatch(values[0])
	if parts == nil {
		t.Fatalf("the challenge is %s", values[0])
	}
	return parts[1], parts[2] != ""
}

// challenged is challengeOf for a credential that is missing, or wrong.
func challenged(t testing.TB, w *httptest.ResponseRecorder) (nonce string) {
	t.Helper()
	nonce, stale := challengeOf(t, w)
	if stale {
		t.Error("the nonce is said to be stale")
	}
	return nonce
}

// The example of RFC 2617 section 3.5; the second value, for the older form, was
// worked out with another program.
func TestDigestResponse(t *testing.T) {
	params := map[string]string{
		"username": "Mufasa", "realm": "testrealm@host.com", "nonce": "dcd98b7102dd2f0e8b11d0f600bfb0c093",
		"uri": "/dir/index.html", "qop": "auth", "nc": "00000001", "cnonce": "0a4f113b",
	}
	if got, want := soap.DigestResponse(params, "GET", "Circle Of Life"), "6629fae49393a05397450978507c4ef1"; got != want {
		t.Errorf("the response is %s, want %s", got, want)
	}
	delete(params, "qop")
	if got, want := soap.DigestResponse(params, "GET", "Circle Of Life"), "670fd8c2df070c60b045671b8b24ff02"; got != want {
		t.Errorf("the response without qop is %s, want %s", got, want)
	}
}

func TestDigest(t *testing.T) {
	d := &device{accounts: map[string]account{
		"admin":   {"s3cr3t", soap.LevelAdministrator},
		"guest":   {"other", soap.LevelUser},
		`a "b" \`: {"p:q", soap.LevelUser},
		"é":       {"é", soap.LevelUser},
		"empty":   {"", soap.LevelAdministrator},
	}}
	h := guarded(d, noonClock)
	nonce := challenged(t, post(h, envelope("", get)))
	admin := login{user: "admin", password: "s3cr3t", nonce: nonce}
	with := func(change func(*login)) string {
		l := admin
		change(&l)
		return l.header()
	}
	const (
		wrong  = "the user or the password is wrong"
		others = "the uri is not that of the request"
		broken = "the header is not of the form of RFC 2617"
	)
	for name, tc := range map[string]struct {
		header string
		reason string // in the log, "" for a good login
	}{
		"right":                      {admin.header(), ""},
		"again":                      {admin.header(), ""}, // the count of a nonce is not kept
		"the older form":             {with(func(l *login) { l.qop, l.nc, l.cnonce = "-", "-", "-" }), ""},
		"no algorithm":               {with(func(l *login) { l.algorithm = "-" }), ""},
		"the algorithm quoted":       {strings.Replace(admin.header(), "=MD5", `="md5"`, 1), ""},
		"qop quoted":                 {strings.Replace(admin.header(), "qop=auth", `qop="auth"`, 1), ""},
		"the scheme in lower case":   {strings.Replace(admin.header(), "Digest", "digest", 1), ""},
		"without spaces":             {strings.ReplaceAll(admin.header(), ", ", ","), ""},
		"something more":             {admin.header() + `, opaque="x", other=y`, ""},
		"a name to escape":           {login{user: `a "b" \`, password: "p:q", nonce: nonce}.header(), ""},
		"not in ASCII":               {login{user: "é", password: "é", nonce: nonce}.header(), ""},
		"the whole address":          {with(func(l *login) { l.uri = "http://192.0.2.7:8081" + service }), ""},
		"the wrong password":         {with(func(l *login) { l.password = "S3cr3t" }), wrong},
		"that of another":            {with(func(l *login) { l.password = "other" }), wrong},
		"nobody":                     {with(func(l *login) { l.user = "nobody" }), wrong},
		"nobody, no password":        {with(func(l *login) { l.user, l.password = "nobody", "" }), wrong},
		"nobody, with what we drew":  {with(func(l *login) { l.user, l.password = "nobody", "drawn" }), wrong},
		"an empty account":           {with(func(l *login) { l.user, l.password = "empty", "" }), wrong},
		"the same, what we drew":     {with(func(l *login) { l.user, l.password = "empty", "drawn" }), wrong},
		"another method":             {with(func(l *login) { l.method = "GET" }), wrong},
		"another realm":              {with(func(l *login) { l.realm = "other" }), "the realm is not ours"},
		"auth-int":                   {with(func(l *login) { l.qop = "auth-int" }), "the qop is not auth"},
		"SHA-256":                    {with(func(l *login) { l.algorithm = "SHA-256" }), "the algorithm is not MD5"},
		"MD5-sess":                   {with(func(l *login) { l.algorithm = "MD5-sess" }), "the algorithm is not MD5"},
		"qop without a count":        {with(func(l *login) { l.nc = "-" }), "there is a qop, and no nc or no cnonce"},
		"qop without its nonce":      {with(func(l *login) { l.cnonce = "-" }), "there is a qop, and no nc or no cnonce"},
		"another path":               {with(func(l *login) { l.uri = "/onvif/media_service" }), others},
		"another query":              {with(func(l *login) { l.uri = service + "?a" }), others},
		"another address":            {with(func(l *login) { l.uri = "http://192.0.2.7:8081/" }), others},
		"no path":                    {with(func(l *login) { l.uri = "-" }), others},
		"half of a path":             {with(func(l *login) { l.uri = "device_service" }), others},
		"no user":                    {with(func(l *login) { l.user = "" }), wrong},
		"the user as something else": {strings.Replace(admin.header(), "Digest username", "Digest user", 1), wrong},
		"an empty response":          {regexp.MustCompile(`response="[^"]*"`).ReplaceAllString(admin.header(), `response=""`), wrong},
		"no response":                {regexp.MustCompile(`response="[^"]*", `).ReplaceAllString(admin.header(), ""), wrong},
		"half a response":            {regexp.MustCompile(`(response="[^"]{16})[^"]*`).ReplaceAllString(admin.header(), "$1"), wrong},
		"a user said twice":          {admin.header() + `, username="guest"`, broken},
		"broken":                     {admin.header() + `, x="`, broken},
		"the scheme alone":           {"Digest", "the realm is not ours"},
		"nothing in it":              {"Digest ", "the realm is not ours"},
	} {
		t.Run(name, func(t *testing.T) {
			logged.take()
			w := post(h, envelope("", get), authorization(tc.header))
			text := logged.take()
			if tc.reason == "" {
				ok(t, w, in(ns.Device, "Done"))
				return
			}
			challenged(t, w)
			if !strings.Contains(text, `"level":"debug"`) || !strings.Contains(text, `\": `+tc.reason+": asked for HTTP Digest") {
				t.Errorf("logged %s", text)
			}
			for _, secret := range []string{"s3cr3t", "S3cr3t", "other\"", "drawn"} {
				if strings.Contains(text, secret) {
					t.Errorf("a password is in the log: %s", text)
				}
			}
		})
	}
}

// Where there is no message there is no fault, ONVIF Core section 5.11.2.4. A
// client that is set for HTTP Digest may ask for the challenge that way before it
// posts anything, as libcurl does.
func TestNoMessage(t *testing.T) {
	d := &device{accounts: map[string]account{"u": {"p", soap.LevelUser}}}
	h := guarded(d, time.Now)
	right := authorization(login{user: "u", password: "p", nonce: challenged(t, post(h, ""))}.header())
	ok(t, post(h, envelope("", get), right), in(ns.Device, "Done"))
	plain(t, post(h, "", right), http.StatusBadRequest)
	plain(t, post(open("Get", uncalled(t)), ""), http.StatusBadRequest)
}

// Another scheme is as no credential.
func TestDigest_OtherSchemes(t *testing.T) {
	d := &device{accounts: map[string]account{"u": {"p", soap.LevelUser}}}
	h := guarded(d, time.Now)
	for _, value := range []string{"", " ", "Basic dTpw", "Bearer x", `Digestive username="u"`, "u", ","} {
		challenged(t, post(h, envelope("", get), authorization(value)))
		ok(t, post(h, envelope(token("u", "p"), get), authorization(value)), in(ns.Device, "Done"))
	}
}

// A header too long is a wrong Digest, whatever it says, and is not parsed.
func TestDigest_Long(t *testing.T) {
	const most = 4096
	d := &device{accounts: map[string]account{"u": {"p", soap.LevelUser}}}
	h := guarded(d, time.Now)
	right := login{user: "u", password: "p", nonce: challenged(t, post(h, envelope("", get)))}.header() + `, opaque="`
	of := func(n int) func(*http.Request) {
		return authorization(right + strings.Repeat("x", n-len(right)-1) + `"`)
	}
	ok(t, post(h, envelope("", get), of(most)), in(ns.Device, "Done"))
	logged.take()
	challenged(t, post(h, envelope("", get), of(most+1)))
	if text := logged.take(); !strings.Contains(text, "the header is over 4096 bytes") || strings.Contains(text, "xxx") {
		t.Errorf("logged %.500s", text)
	}
	challenged(t, post(h, envelope(token("u", "p"), get), of(most+1)))
	// Another scheme is still as no credential.
	ok(t, post(h, envelope(token("u", "p"), get), authorization("Bearer "+strings.Repeat("x", most))), in(ns.Device, "Done"))

	var b strings.Builder
	b.WriteString("Digest ")
	for i := 0; b.Len() < 1<<20; i++ {
		fmt.Fprintf(&b, "a%d=b,", i)
	}
	long := authorization(b.String())
	if cost := allocated(func() { challenged(t, post(h, envelope("", get), long)) }); cost > 100<<10 {
		t.Errorf("%d bytes are allocated for a header of 1 MB", cost)
	}
}

// The path of the header is that of the request, its query with it.
func TestDigest_URI(t *testing.T) {
	d := &device{accounts: map[string]account{"u": {"p", soap.LevelUser}}}
	h := guarded(d, time.Now)
	nonce := challenged(t, post(h, envelope("", get)))
	for _, tc := range []struct {
		request, header string
		good            bool
	}{
		{"/a/b?c=d&e", "/a/b?c=d&e", true},
		{"/a/b?c=d&e", "http://any/a/b?c=d&e", true},
		{"http://any/a/b?c", "/a/b?c", true},
		{"http://any/a/b?c", "http://any/a/b?c", true},
		{"/", "/", true},
		{"/", "http://any", true},
		{"/%41%2Fb", "/%41%2Fb", true},
		{"/a/b?c=d&e", "/a/b", false},
		{"/a/b?c=d&e", "/a/b?c=d", false},
		{"/a/b?c=d&e", "http://any/a/b", false},
		{"/a/b", "/a/b?c", false},
		{"/a/b", "/A/b", false},
		{"/a/b", "/a/c", false},
		{"/a/b", "/a/b/", false},
		{"/a/b", "a/b", false},
		{"/a/b", "/a/%zz", false},
		{"/a%2Fb", "/a/b", false},
	} {
		target := func(r *http.Request) {
			// As net/http does for a request line.
			r.RequestURI = tc.request
			u, err := r.URL.Parse(tc.request)
			if err != nil {
				t.Fatal(err)
			}
			r.URL = u
		}
		w := post(h, envelope("", get), target, authorization(login{user: "u", password: "p", nonce: nonce, uri: tc.header}.header()))
		if tc.good {
			ok(t, w, in(ns.Device, "Done"))
		} else {
			challenged(t, w)
		}
	}
}

// Figure 4 of ONVIF Core section 5.12.1, and whose level counts.
func TestBothCredentials(t *testing.T) {
	d := &device{accounts: map[string]account{
		"admin": {"a", soap.LevelAdministrator}, "guest": {"g", soap.LevelUser}}}
	h := soap.NewHandler(d, false, soap.Service{Namespace: ns.Device, Operations: map[string]soap.Operation{
		"Get": operation(soap.ReadSystem), "Set": operation(soap.WriteSystem)}})
	const set = "<d:Set/>"
	nonce := challenged(t, post(h, envelope("", get)))
	digest := func(user, password string) func(*http.Request) {
		return authorization(login{user: user, password: password, nonce: nonce}.header())
	}
	ok(t, post(h, envelope(token("guest", "g"), get), digest("guest", "g")), in(ns.Device, "Done"))
	ok(t, post(h, envelope(token("admin", "a"), set), digest("guest", "g")), in(ns.Device, "Done"))
	refused(t, post(h, envelope(token("guest", "g"), set), digest("admin", "a")))
	refused(t, post(h, envelope(token("admin", "x"), get), digest("admin", "a")))
	refused(t, post(h, envelope("<w:Security><w:UsernameToken/></w:Security>", get), digest("admin", "a")))
	// A right Digest does not settle which of two tokens is meant.
	refused(t, post(h, envelope(token("admin", "a")+token("admin", "a"), get), digest("admin", "a")))
	refused(t, post(h, envelope("<w:Security/><w:Security/>", get), digest("admin", "a")))
	refused(t, post(h, envelope("<w:Security><w:UsernameToken/><w:UsernameToken/></w:Security>", get), digest("admin", "a")))
	challenged(t, post(h, envelope(token("admin", "a"), get), digest("admin", "x")))
	challenged(t, post(h, envelope(token("admin", "x"), get), digest("admin", "x")))
	challenged(t, post(h, envelope(token("admin", "a"), get), authorization("Digest x")))

	// The token beside a wrong digest is not used up.
	kept := token("admin", "a")
	challenged(t, post(h, envelope(kept, get), digest("admin", "x")))
	ok(t, post(h, envelope(kept, get), digest("admin", "a")), in(ns.Device, "Done"))
}

// The age of a nonce, by the clock that NewHandler gives.
func TestNonce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &device{accounts: map[string]account{"u": {"p", soap.LevelUser}}, offset: -time.Hour}
		services := soap.Service{Namespace: ns.Device, Operations: map[string]soap.Operation{"Get": operation(soap.ReadSystem)}}
		h, other := soap.NewHandler(d, false, services), soap.NewHandler(d, false, services)
		ask := func(nonce, password string) *httptest.ResponseRecorder {
			return post(h, envelope("", get), authorization(login{user: "u", password: password, nonce: nonce}.header()))
		}
		stale := func(what, nonce string) {
			t.Helper()
			next, stale := challengeOf(t, ask(nonce, "p"))
			if !stale {
				t.Errorf("%s: not said to be stale", what)
			}
			// The client logs in again by itself.
			ok(t, ask(next, "p"), in(ns.Device, "Done"))
			// A wrong digest is not told.
			challenged(t, ask(nonce, "x"))
		}
		nonce := challenged(t, post(h, envelope("", get)))
		later := nonce
		ok(t, ask(nonce, "p"), in(ns.Device, "Done"))
		time.Sleep(5 * time.Minute)
		ok(t, ask(nonce, "p"), in(ns.Device, "Done"))
		time.Sleep(time.Nanosecond)
		stale("over five minutes old", nonce)

		nonce = challenged(t, post(h, envelope("", get)))
		if nonce == later {
			t.Error("the nonce is the same")
		}
		stale("that of another camera", challenged(t, post(other, envelope("", get))))
		stale("made up", "dcd98b7102dd2f0e8b11d0f600bfb0c093")
		stale("empty", "")
		stale("cut", nonce[:len(nonce)-2])
		stale("longer", nonce+"00")
		stale("in upper case", strings.ToUpper(nonce))
		// The time of one with the proof of another.
		stale("made younger", nonce[:16]+later[16:])
		stale("made older", later[:16]+nonce[16:])
	})
}

// The host's clock was set back: a nonce that is not of now is not for ever.
func TestNonce_FromTheFuture(t *testing.T) {
	d := &device{accounts: map[string]account{"u": {"p", soap.LevelUser}}}
	now := noon
	h := guarded(d, func() time.Time { return now })
	nonce := challenged(t, post(h, envelope("", get)))
	now = noon.Add(-time.Hour)
	if _, stale := challengeOf(t, post(h, envelope("", get),
		authorization(login{user: "u", password: "p", nonce: nonce}.header()))); !stale {
		t.Error("not said to be stale")
	}
}

func TestParseAuthorization(t *testing.T) {
	for text, want := range map[string]map[string]string{
		"":                                   {},
		" , ,":                               {},
		"a=b":                                {"a": "b"},
		`a="b"`:                              {"a": "b"},
		`A = "b" ,  c=d`:                     {"a": "b", "c": "d"},
		",a=b,,c=d,":                         {"a": "b", "c": "d"},
		"a=b\t,\tc=d":                        {"a": "b", "c": "d"},
		`a=""`:                               {"a": ""},
		`a="b, c=d"`:                         {"a": "b, c=d"},
		`a="b\"c\\d\e"`:                      {"a": `b"c\de`},
		`a="\\",b=c`:                         {"a": `\`, "b": "c"},
		`uri="/a?b=c&d",nc=00000001`:         {"uri": "/a?b=c&d", "nc": "00000001"},
		"uri=/a?b=c":                         {"uri": "/a?b=c"},
		"a=é":                                {"a": "é"},
		`a="` + strings.Repeat("x", 9) + `"`: {"a": "xxxxxxxxx"},
		// Not of the form.
		"a":         nil,
		"a b=c":     nil,
		"=b":        nil,
		"a=":        nil,
		"a=,b=c":    nil,
		`a="b`:      nil,
		`a="b\`:     nil,
		`a="b\"`:    nil,
		`a="b"c`:    nil,
		`a="b" c=d`: nil,
		"a=b c":     nil,
		"a=b, a=b":  nil,
		"a=b, A=c":  nil,
		`"a"=b`:     nil,
		`a=b"c"`:    nil,
	} {
		got, err := soap.ParseAuthorization(text)
		if (err != nil) != (want == nil) || !maps.Equal(got, want) {
			t.Errorf("%q gives %q, %v, want %q", text, got, err, want)
		}
	}
}
