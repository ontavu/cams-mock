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
	"context"
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/soap"
)

// answered fails the test unless a reply is one that the handler may give, and
// its envelope is one, with one element in its body.
func answered(t *testing.T, h http.Handler, body string, change ...func(*http.Request)) (status int) {
	t.Helper()
	w := post(h, body, change...)
	switch {
	case w.Code == http.StatusRequestEntityTooLarge, w.Code == http.StatusUnsupportedMediaType,
		w.Code == http.StatusBadRequest && body == "":
		plain(t, w, w.Code)
	case w.Code == http.StatusUnauthorized:
		challenged(t, w)
	case w.Code == http.StatusOK, w.Code == http.StatusBadRequest, w.Code == http.StatusInternalServerError:
		if at := find(t, w, in(ns.SOAP, "Body")); at == nil || len(at.ChildElements()) != 1 {
			t.Errorf("the reply is %s", w.Body)
		}
	default:
		t.Errorf("status is %d", w.Code)
	}
	return w.Code
}

// FuzzHandler: whatever is posted, there is an answer, and none does what needs a
// login.
func FuzzHandler(f *testing.F) {
	const oldToken = `<w:Security><w:UsernameToken><w:Username>admin</w:Username><w:Password Type="` + digestType +
		`">tuOSpGlFlIXsozq4HFNeeGeFLEI=</w:Password><w:Nonce>LKqI6G/AikKCQrN0zqZFlg==</w:Nonce>` +
		`<u:Created>2010-09-16T07:50:45Z</u:Created></w:UsernameToken></w:Security>`
	for _, body := range []string{
		"", "<", "<a/>", envelope("", get), envelope("", "<d:Free><a><b>true</b></a></d:Free>"), envelope("", "<d:Free/><d:Free/>"),
		envelope(oldToken, get), envelope(oldToken, "<d:Free/>"), envelope("<w:Security><w:UsernameToken/></w:Security>", get),
		envelope(oldToken+oldToken, get), envelope(strings.Replace(oldToken, "<w:Username>", `<x:Username xmlns:x="urn:x"/><w:Username>`, 1), get),
		envelope(`<a:To>b</a:To><a:MessageID>c</a:MessageID><x e:mustUnderstand="1"/>`, "<d:Free/>"),
		envelope("", "<x/>"), envelope("", "<d:Other/>"), "<!DOCTYPE a>" + envelope("", get), deep(65),
		strings.Replace(envelope("", get), ns.SOAP, "http://schemas.xmlsoap.org/soap/envelope/", 1),
	} {
		f.Add(body, soap12)
	}
	f.Add(envelope("", get), "text/xml")
	f.Add(envelope("", get), "text/html; a=\"")
	d := &device{accounts: map[string]account{"admin": {"userpassword", soap.LevelAdministrator}}}
	let := func(t *testing.T, noAuth bool) http.Handler {
		return soap.NewHandler(d, noAuth, soap.Service{Namespace: ns.Device, Operations: map[string]soap.Operation{
			"Free": {Access: soap.PreAuth, Handle: func(_ context.Context, r *soap.Request) (any, error) {
				if _, _, err := soap.Bool(r.Body, "a/b"); err != nil {
					return nil, err
				}
				if _, err := soap.Duration(soap.Text(r.Body, "a")); err != nil {
					return nil, err
				}
				return done{}, nil
			}},
			"Get": {Access: soap.ReadSystem, Handle: func(context.Context, *soap.Request) (any, error) {
				if !noAuth {
					t.Error("there was no good credential")
				}
				return done{}, nil
			}},
		}})
	}
	f.Fuzz(func(t *testing.T, body, kind string) {
		defer logged.take() // for it not to grow
		for _, noAuth := range []bool{false, true} {
			answered(t, let(t, noAuth), body, contentType(kind))
		}
		if strings.Contains(logged.take(), `"level":"error"`) {
			t.Error("a request is no failure of ours")
		}
	})
}

// FuzzAuthorization: no header lets anybody in, and what is read of one is read
// the same when it is written again.
func FuzzAuthorization(f *testing.F) {
	h := guarded(&device{accounts: map[string]account{"admin": {"s3cr3t", soap.LevelAdministrator}}}, noonClock)
	for _, seed := range []string{
		"", "Basic dTpw", "Digest", "Digest ", "Digest a", `Digest a="\`, `Digest a="b\"c", d=e,, f = "g"`, `Digest a=b, A=b`,
		login{user: "admin", password: "wrong", nonce: "0a"}.header(),
		login{user: `a "b" \`, password: "wrong", qop: "-", nc: "-", cnonce: "-"}.header(),
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, header string) {
		defer logged.take()
		if status := answered(t, h, envelope("", get), authorization(header)); status != http.StatusUnauthorized {
			t.Errorf("%q gives %d", header, status)
		}
		_, text, _ := strings.Cut(header, " ") // the scheme is not a parameter
		parameters, err := soap.ParseAuthorization(text)
		if err != nil {
			return
		}
		var b strings.Builder
		for name, value := range parameters {
			b.WriteString(name + `="` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(value) + `",`)
		}
		if again, err := soap.ParseAuthorization(b.String()); err != nil || !maps.Equal(again, parameters) {
			t.Errorf("%q is %q, then %q, %v", text, parameters, again, err)
		}
	})
}
