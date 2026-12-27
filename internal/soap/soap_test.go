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
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/beevik/etree"
	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/soap"
)

// logged is the log of the package under test, a line of JSON for each entry.
var logged lines

func TestMain(m *testing.M) {
	utils.Logger = utils.Logger.Output(&logged)
	os.Exit(m.Run())
}

type lines struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

// take empties the log, and gives what was there.
func (l *lines) take() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	defer l.text.Reset()
	return l.text.String()
}

// entries are the entries of the log at a level, which take removes with all
// the others.
func entries(t testing.TB, level string) (all []map[string]any) {
	t.Helper()
	for line := range strings.Lines(logged.take()) {
		entry := map[string]any{}
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if entry["level"] == level {
			all = append(all, entry)
		}
	}
	return all
}

type account struct {
	password string
	level    soap.Level
}

// device is a camera whose clock is offset from the host's.
type device struct {
	accounts map[string]account
	offset   time.Duration
	down     bool
}

func (d *device) Account(name string) (string, soap.Level, bool) {
	a, ok := d.accounts[name]
	return a.password, a.level, ok
}

func (d *device) At(host time.Time) time.Time { return host.Add(d.offset) }
func (d *device) Down() bool                  { return d.down }
func (d *device) Name() string                { return "lab-1" }

// operation answers with an element of its own, in tds.
func operation(access soap.Access) soap.Operation {
	return soap.Operation{Access: access, Handle: func(context.Context, *soap.Request) (any, error) {
		return done{}, nil
	}}
}

type done struct {
	XMLName xml.Name `xml:"tds:Done"`
}

// open is a handler that asks for no credential, with one operation in tds.
func open(name string, handle func(context.Context, *soap.Request) (any, error)) http.Handler {
	return soap.NewHandler(&device{}, true, soap.Service{Namespace: ns.Device, Operations: map[string]soap.Operation{
		name: {Access: soap.ReadSystem, Handle: handle},
	}})
}

// uncalled is an operation that the requests of a test do not get to.
func uncalled(t testing.TB) func(context.Context, *soap.Request) (any, error) {
	return func(context.Context, *soap.Request) (any, error) {
		t.Error("the operation is called")
		return done{}, nil
	}
}

const soap12 = "application/soap+xml; charset=utf-8"

// envelope is a request, with prefixes that are not those of the replies.
func envelope(header, body string) string {
	return `<?xml version="1.0" encoding="UTF-8"?>
<e:Envelope xmlns:e="http://www.w3.org/2003/05/soap-envelope" xmlns:d="http://www.onvif.org/ver10/device/wsdl"
	xmlns:a="http://www.w3.org/2005/08/addressing"
	xmlns:w="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-secext-1.0.xsd"
	xmlns:u="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-utility-1.0.xsd">
	<e:Header>` + header + `</e:Header>
	<e:Body>` + body + `</e:Body>
</e:Envelope>`
}

const service = "/onvif/device_service"

// post sends a request, with changes made to it, and gives the reply.
func post(h http.Handler, body string, change ...func(*http.Request)) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, service, strings.NewReader(body))
	r.Header.Set("Content-Type", soap12)
	for _, f := range change {
		f(r)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// find is the element at a path of namespaces and local names below the root of
// the document in w, nil without one.
func find(t testing.TB, w *httptest.ResponseRecorder, path ...xml.Name) *etree.Element {
	t.Helper()
	if got := w.Header().Get("Content-Type"); got != soap12 {
		t.Fatalf("answer %d is of type %q, want %q: %.300s", w.Code, got, soap12, w.Body)
	}
	at := element(t, w.Body.String())
	if at.NamespaceURI() != ns.SOAP || at.Tag != "Envelope" {
		t.Fatalf("the root is %s in %q", at.Tag, at.NamespaceURI())
	}
	for _, name := range path {
		i := slices.IndexFunc(at.ChildElements(), func(e *etree.Element) bool {
			return e.NamespaceURI() == name.Space && e.Tag == name.Local
		})
		if i < 0 {
			return nil
		}
		at = at.ChildElements()[i]
	}
	return at
}

// allocated is how many bytes f takes from the heap: the least of a few runs, for
// what else goes on in the process only adds to it.
func allocated(f func()) uint64 {
	least := uint64(math.MaxUint64)
	for range 8 {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		f()
		runtime.ReadMemStats(&after)
		least = min(least, after.TotalAlloc-before.TotalAlloc)
	}
	return least
}

func in(space, local string) xml.Name { return xml.Name{Space: space, Local: local} }

// ok fails the test unless w has a body that holds the element given alone.
func ok(t testing.TB, w *httptest.ResponseRecorder, name xml.Name) {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("status is %d, want 200: %s", w.Code, w.Body)
	}
	if body := find(t, w, in(ns.SOAP, "Body")); body == nil || len(body.ChildElements()) != 1 {
		t.Errorf("the reply has not one element in its body: %s", w.Body)
	}
	if find(t, w, in(ns.SOAP, "Body"), name) == nil {
		t.Errorf("the reply has no %v: %s", name, w.Body)
	}
}

// fault fails the test unless w has the fault whose codes are given, each with
// the prefix of the specification, and gives its reason.
func fault(t testing.TB, w *httptest.ResponseRecorder, status int, codes ...string) (reason string) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status is %d, want %d: %s", w.Code, status, w.Body)
	}
	body, soapFault := in(ns.SOAP, "Body"), in(ns.SOAP, "Fault")
	var got []string
	at := find(t, w, body, soapFault, in(ns.SOAP, "Code"))
	for at != nil {
		var next *etree.Element
		for _, child := range at.ChildElements() {
			if child.NamespaceURI() != ns.SOAP {
				t.Errorf("%s is in %q", child.Tag, child.NamespaceURI())
			}
			switch child.Tag {
			case "Value":
				// A qualified name: its prefix has to be bound where it stands.
				prefix, _, _ := strings.Cut(child.Text(), ":")
				if !declared(child, prefix) {
					t.Errorf("the prefix of %s is not bound", child.Text())
				}
				got = append(got, child.Text())
			case "Subcode":
				next = child
			}
		}
		at = next
	}
	if !slices.Equal(got, codes) {
		t.Errorf("the codes are %q, want %q: %s", got, codes, w.Body)
	}
	text := find(t, w, body, soapFault, in(ns.SOAP, "Reason"), in(ns.SOAP, "Text"))
	if text == nil {
		t.Fatalf("no reason: %s", w.Body)
	}
	if text.SelectAttrValue("xml:lang", "") != "en" || text.Text() == "" {
		t.Errorf("the reason is %q in %q", text.Text(), text.SelectAttrValue("xml:lang", ""))
	}
	return text.Text()
}

// declared tells whether a prefix is bound to one of our namespaces at e.
func declared(e *etree.Element, prefix string) bool {
	probe := e.CreateElement(prefix + ":probe")
	defer e.RemoveChild(probe)
	return probe.NamespaceURI() != ""
}
