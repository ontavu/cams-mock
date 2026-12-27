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
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/soap"
)

func contentType(value string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Content-Type", value) }
}

func method(value string) func(*http.Request) { return func(r *http.Request) { r.Method = value } }

// to sends a request to another path than post does, with a query or not.
func to(target string) func(*http.Request) {
	return func(r *http.Request) { r.URL = httptest.NewRequest(http.MethodPost, target, nil).URL }
}

// plain fails the test unless w is an answer of HTTP alone.
func plain(t testing.TB, w *httptest.ResponseRecorder, status int) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status is %d, want %d: %s", w.Code, status, w.Body)
	}
	if got := w.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/plain") {
		t.Errorf("Content-Type is %q", got)
	}
	if n := w.Body.Len(); n == 0 || n > 100 {
		t.Errorf("the text has %d bytes", n)
	}
}

// padded is a good request of n bytes.
func padded(n int) string {
	body := envelope("", "<d:Get/>")
	return body + strings.Repeat(" ", n-len(body))
}

const maxBody = 262144 // 256 KB

// The mistakes of the program that NewHandler does not let wait for a request.
func TestNewHandler_Mistakes(t *testing.T) {
	good, handle := operation(soap.ReadSystem), operation(soap.ReadSystem).Handle
	of := func(namespace, name string, o soap.Operation) soap.Service {
		return soap.Service{Namespace: namespace, Operations: map[string]soap.Operation{name: o}}
	}
	for name, tc := range map[string]struct {
		services []soap.Service
		says     string // "" for no mistake
	}{
		"none":                       {[]soap.Service{of(ns.Device, "Get", good), of(ns.Device, "Set", good), of(ns.Media, "Get", good)}, ""},
		"no service":                 {nil, ""},
		"a name twice":               {[]soap.Service{of(ns.Device, "Get", good), of(ns.Media, "Get", good), of(ns.Device, "Get", good)}, "Get in " + ns.Device + " is there twice"},
		"no Handle":                  {[]soap.Service{of(ns.Device, "Get", soap.Operation{Access: soap.PreAuth})}, "Get in " + ns.Device + " has no Handle"},
		"no Access":                  {[]soap.Service{of(ns.Device, "Get", soap.Operation{Handle: handle})}, "Get in " + ns.Device + " has no Access"},
		"an Access before the first": {[]soap.Service{of(ns.Device, "Get", soap.Operation{Access: -1, Handle: handle})}, "Get in " + ns.Device + " has no Access"},
		"an Access after the last":   {[]soap.Service{of(ns.Device, "Get", soap.Operation{Access: soap.Actuate + 1, Handle: handle})}, "Get in " + ns.Device + " has no Access"},
	} {
		// The mistake is one with noAuth too, where no Access is looked at.
		for _, noAuth := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, %v", name, noAuth), func(t *testing.T) {
				defer func() {
					got := recover()
					if (got == nil) != (tc.says == "") || !strings.Contains(fmt.Sprint(got), tc.says) {
						t.Errorf("the panic is %v, want %q", got, tc.says)
					}
				}()
				soap.NewHandler(&device{}, noAuth, tc.services...)
			})
		}
	}
}

// The zero Limits have no place: a request would wait for one for ever.
func TestLimits_NotMade(t *testing.T) {
	defer func() {
		if got := recover(); !strings.Contains(fmt.Sprint(got), "NewLimits") {
			t.Errorf("the panic is %v", got)
		}
	}()
	new(soap.Limits).NewHandler(&device{}, true)
}

type cutShort struct{}

func (cutShort) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

// Each request has all that is wrong with those below it, and is judged by what
// comes first.
func TestOrder(t *testing.T) {
	d := &device{accounts: map[string]account{"u": {"p", soap.LevelUser}}}
	called := false
	h := soap.NewHandler(d, false, soap.Service{Namespace: ns.Device, Paths: []string{service}, Operations: map[string]soap.Operation{
		"Get": {Access: soap.WriteSystem, Handle: func(context.Context, *soap.Request) (any, error) {
			called = true
			return done{}, nil
		}},
	}})
	tooLong, broken := strings.Repeat("<", maxBody+1), "<"
	wrongToken := token("u", "wrong")

	d.down = true
	plain(t, post(h, tooLong, to("/"), method(http.MethodGet), contentType("text/html")), http.StatusServiceUnavailable)
	d.down = false

	plain(t, post(h, tooLong, to("/"), method(http.MethodGet), contentType("text/html")), http.StatusNotFound)
	w := post(h, tooLong, method(http.MethodGet), contentType("text/html"))
	plain(t, w, http.StatusMethodNotAllowed)
	if got := w.Header().Get("Allow"); got != http.MethodPost {
		t.Errorf("Allow is %q", got)
	}
	plain(t, post(h, tooLong, contentType("text/html")), http.StatusUnsupportedMediaType)
	plain(t, post(h, tooLong), http.StatusRequestEntityTooLarge)
	fault(t, post(h, broken), http.StatusBadRequest, "s:Sender", "ter:WellFormed")
	fault(t, post(h, strings.Replace(envelope(wrongToken, "<x/>"), ns.SOAP, "urn:x", 1)),
		http.StatusInternalServerError, "s:VersionMismatch")
	fault(t, post(h, envelope(wrongToken, "<x/>")), http.StatusBadRequest, "s:Sender", "ter:UnknownAction")
	fault(t, post(h, envelope(wrongToken, "<d:Other/>")), http.StatusInternalServerError, "s:Receiver", "ter:ActionNotSupported")
	fault(t, post(h, envelope(wrongToken, "<d:Get/>")), http.StatusBadRequest, "s:Sender", "ter:NotAuthorized")
	fault(t, post(h, envelope(token("u", "p"), "<d:Get/>")), http.StatusBadRequest, "s:Sender", "ter:NotAuthorized")
	if called {
		t.Error("the operation was called")
	}
}

func TestMethod(t *testing.T) {
	h := open("Get", operation(soap.PreAuth).Handle)
	for _, m := range []string{"GET", "HEAD", "PUT", "DELETE", "OPTIONS", "post", "M-POST"} {
		plain(t, post(h, envelope("", "<d:Get/>"), method(m)), http.StatusMethodNotAllowed)
	}
}

func TestContentType(t *testing.T) {
	h := open("Get", operation(soap.PreAuth).Handle)
	for value, good := range map[string]bool{
		"application/soap+xml": true,
		"text/xml":             true,
		"application/soap+xml; charset=utf-8; action=\"a/b\"": true,
		"application/soap+xml;action=http://a/b":              true, // not quoted, as some clients have it
		"Application/SOAP+XML ; charset=UTF-8":                true,
		"text/xml;":                                           true,
		"":                                                    false,
		"application/xml":                                     false,
		"text/html":                                           false,
		"application/soap+xml2":                               false,
		"multipart/related; type=\"application/soap+xml\"": false,
		"text/html, text/xml":                              false,
	} {
		t.Run(value, func(t *testing.T) {
			w := post(h, envelope("", "<d:Get/>"), contentType(value))
			if good {
				ok(t, w, in(ns.Device, "Done"))
				return
			}
			plain(t, w, http.StatusUnsupportedMediaType)
		})
	}
	w := post(h, envelope("", "<d:Get/>"), func(r *http.Request) { r.Header.Del("Content-Type") })
	plain(t, w, http.StatusUnsupportedMediaType)
}

func TestSize(t *testing.T) {
	h := open("Get", operation(soap.PreAuth).Handle)
	ok(t, post(h, padded(maxBody)), in(ns.Device, "Done"))
	plain(t, post(h, padded(maxBody+1)), http.StatusRequestEntityTooLarge)
	// What was read is a whole request, but there was more to come.
	plain(t, post(h, "", func(r *http.Request) {
		r.Body = io.NopCloser(io.MultiReader(strings.NewReader(padded(1000)), cutShort{}))
	}), http.StatusBadRequest)
}

// The same over a connection, with a body whose length is not said.
func TestSize_Chunked(t *testing.T) {
	server := httptest.NewServer(open("Get", operation(soap.PreAuth).Handle))
	defer server.Close()
	for n, want := range map[int]int{maxBody: http.StatusOK, maxBody + 1: http.StatusRequestEntityTooLarge} {
		reply, err := server.Client().Post(server.URL, soap12, io.MultiReader(strings.NewReader(padded(n))))
		if err != nil {
			t.Fatal(err)
		}
		if err := reply.Body.Close(); err != nil {
			t.Error(err)
		}
		if reply.StatusCode != want {
			t.Errorf("%d bytes give %d, want %d", n, reply.StatusCode, want)
		}
	}
}

func TestDispatch(t *testing.T) {
	answer := func(name string) soap.Operation {
		return soap.Operation{Access: soap.PreAuth, Handle: func(context.Context, *soap.Request) (any, error) {
			return struct{ XMLName xml.Name }{xml.Name{Local: "tt:" + name}}, nil
		}}
	}
	h := soap.NewHandler(&device{}, false,
		soap.Service{Namespace: ns.Device, Operations: map[string]soap.Operation{"Get": answer("A"), "Set": answer("B")}},
		soap.Service{Namespace: ns.Media, Operations: map[string]soap.Operation{"Get": answer("C")}},
		soap.Service{Namespace: ns.WSNT, Operations: map[string]soap.Operation{"Renew": answer("D")}},
		soap.Service{Namespace: "urn:other", Operations: map[string]soap.Operation{"Get": answer("E")}},
	)
	long := strings.Repeat("é", 100)
	for _, tc := range []struct{ namespace, name, want string }{
		{ns.Device, "Get", "A"},
		{ns.Device, "Set", "B"},
		{ns.Media, "Get", "C"},
		{ns.WSNT, "Renew", "D"},
		{"urn:other", "Get", "E"},
		{ns.Media, "Set", "ter:ActionNotSupported"},
		{ns.Device, "get", "ter:ActionNotSupported"},
		{ns.WSNT, "Get", "ter:ActionNotSupported"},
		{"http://www.onvif.org/ver20/ptz/wsdl", "Stop", "ter:ActionNotSupported"},
		{"http://www.onvif.org/", "Get", "ter:ActionNotSupported"},
		{ns.Device, long, "ter:ActionNotSupported"},
		{"http://www.onvif.org", "Get", "ter:UnknownAction"},
		{"https://www.onvif.org/ver10/device/wsdl", "Get", "ter:UnknownAction"},
		{ns.WSNT + "/", "Get", "ter:UnknownAction"},
		{ns.SOAP, "Get", "ter:UnknownAction"},
		{"urn:other", "Set", "ter:UnknownAction"},
		{"urn:other", long, "ter:UnknownAction"},
		{"", "Get", "ter:UnknownAction"},
	} {
		t.Run(tc.name+" in "+tc.namespace, func(t *testing.T) {
			body := fmt.Sprintf(`<%s xmlns=%q/>`, tc.name, tc.namespace)
			w := post(h, envelope("", body), func(r *http.Request) { r.URL.Path = "/any/path" })
			var reason, words string
			switch tc.want {
			case "ter:ActionNotSupported":
				reason = fault(t, w, http.StatusInternalServerError, "s:Receiver", tc.want)
				words = "Optional Action Not Implemented: "
			case "ter:UnknownAction":
				reason = fault(t, w, http.StatusBadRequest, "s:Sender", tc.want)
				words = "Unknown Action: "
			default:
				ok(t, w, in(ns.Schema, tc.want))
				return
			}
			name := string([]rune(tc.name)[:min(64, len([]rune(tc.name)))])
			if reason != words+name {
				t.Errorf("the reason is %q", reason)
			}
		})
	}
	// A prefix that is bound to nothing is of no namespace.
	fault(t, post(h, envelope("", "<zz:Get/>")), http.StatusBadRequest, "s:Sender", "ter:UnknownAction")
}

// An operation is at the paths of its service alone, and who sends it to another service is
// told where it is. What the camera has not, it has on none of them. A path that is of no
// service is for HTTP to refuse, which tells a long one cut. A path is compared as it is
// decoded.
func TestPaths(t *testing.T) {
	const faultAction = "http://www.w3.org/2005/08/addressing/soap/fault"
	d := &device{accounts: map[string]account{"u": {"p", soap.LevelUser}}}
	operations := []struct{ namespace, name, first string }{
		{ns.Device, "Get", "/device"}, {ns.Media, "Read", "/media"}, {ns.Event, "Pull", "/event"}, {ns.WSNT, "Renew", "/event"},
	}
	var services []soap.Service
	for _, o := range operations {
		s := soap.Service{Namespace: o.namespace, Paths: []string{o.first}, Operations: map[string]soap.Operation{o.name: operation(soap.ReadMedia)}}
		if o.first == "/event" {
			s.Paths = append(s.Paths, "/events/")
		}
		services = append(services, s)
	}
	h := soap.NewHandler(d, false, services...)
	events := []string{ns.Event, ns.WSNT}
	for target, there := range map[string][]string{ // the namespaces that are there
		"/device": {ns.Device}, "/device?a=/media": {ns.Device}, "/media": {ns.Media},
		"/event": events, "/events/": events, "/events/1": events, "/events/1/2?a": events,
		"/": nil, "/events": nil, "/event/1": nil, "/device/": nil, "/devic": nil, "/devices": nil,
		"/Device": nil, "//device": nil, "/a/../device": nil, "/?/device": nil,
		"/%64evice": {ns.Device}, "/" + strings.Repeat("a", 200): nil,
	} {
		t.Run(target, func(t *testing.T) {
			send := func(header, namespace, name string) *httptest.ResponseRecorder {
				return post(h, envelope(header, fmt.Sprintf("<%s xmlns=%q/>", name, namespace)), to(target))
			}
			for _, o := range operations {
				if there == nil {
					w := send(token("u", "p"), o.namespace, o.name)
					plain(t, w, http.StatusNotFound)
					path, _, _ := strings.Cut(target, "?")
					if want := fmt.Sprintf("there is no service at %.64q\n", path); w.Body.String() != want {
						t.Errorf("it says %q, want %q", w.Body, want)
					}
					continue
				}
				fault(t, send("", o.namespace, "Other"), http.StatusInternalServerError, "s:Receiver", "ter:ActionNotSupported")
				if slices.Contains(there, o.namespace) {
					ok(t, send(token("u", "p"), o.namespace, o.name), in(ns.Device, "Done"))
					challenged(t, send("", o.namespace, o.name))
					continue
				}
				w := send("", o.namespace, o.name)
				if got, want := fault(t, w, http.StatusBadRequest, "s:Sender", "ter:UnknownAction"), "Unknown Action: "+o.name+" is at "+o.first; got != want {
					t.Errorf("the reason is %q, want %q", got, want)
				}
				action := ""
				if e := find(t, w, in(ns.SOAP, "Header"), in(ns.WSA, "Action")); e != nil {
					action = e.Text()
				}
				if want := map[bool]string{true: faultAction}[slices.Contains(events, o.namespace)]; action != want {
					t.Errorf("the action of the fault of %s is %q, want %q", o.name, action, want)
				}
			}
			if there != nil {
				fault(t, send("", "", "x"), http.StatusBadRequest, "s:Sender", "ter:UnknownAction")
			}
		})
	}
}

// What an operation gives beside a reply, and what of it is sent and logged.
func TestFaults(t *testing.T) {
	type limits struct {
		XMLName xml.Name `xml:"tev:PullMessagesFaultResponse"`
		Timeout string   `xml:"tev:MaxTimeout"`
		Limit   int      `xml:"tev:MaxMessageLimit"`
	}
	type cause struct {
		XMLName xml.Name `xml:"wsrf-r:ResourceUnknownFault"`
		At      string   `xml:"wsrf-bf:Timestamp"` // in every fault of wsrf-r and wsnt
	}
	const secret = "/etc/secret"
	for _, tc := range []struct {
		name   string
		reply  any
		err    error
		status int
		codes  []string
		reason string
		level  string
		says   string // in the log
	}{
		{name: "a fault of the client", err: soap.Invalid("ter:NoProfile", "no profile %q", "<x>"),
			status: 400, codes: []string{"s:Sender", "ter:InvalidArgVal", "ter:NoProfile"}, reason: `no profile "<x>"`,
			level: "debug", says: "ter:NoProfile"},
		{name: "wrapped", err: fmt.Errorf("look in %s: %w", secret, soap.Invalid("ter:NoProfile", "no profile")),
			status: 400, codes: []string{"s:Sender", "ter:InvalidArgVal", "ter:NoProfile"}, reason: "no profile",
			level: "debug", says: secret},
		{name: "a fault of a receiver", err: &soap.Fault{Receiver: true, Subcodes: []string{"wsrf-r:ResourceUnknownFault"}, Reason: "gone"},
			status: 500, codes: []string{"s:Receiver", "wsrf-r:ResourceUnknownFault"}, reason: "gone", level: "debug", says: "gone"},
		{name: "no subcode", err: &soap.Fault{Reason: "no"},
			status: 400, codes: []string{"s:Sender"}, reason: "no", level: "debug", says: "no"},
		{name: "an error of ours", err: errors.New("open " + secret),
			status: 500, codes: []string{"s:Receiver", "ter:Action"}, reason: "Action Failed", level: "error", says: secret},
		{name: "a fault that is nil", err: (*soap.Fault)(nil),
			status: 500, codes: []string{"s:Receiver", "ter:Action"}, reason: "Action Failed", level: "error"},
		{name: "a reply that cannot be written", reply: struct{ F func() }{},
			status: 500, codes: []string{"s:Receiver", "ter:Action"}, reason: "Action Failed", level: "error", says: "func()"},
		{name: "no reply", status: 500, codes: []string{"s:Receiver", "ter:Action"}, reason: "Action Failed", level: "error"},
		{name: "a reply that is a nil", reply: (*done)(nil),
			status: 500, codes: []string{"s:Receiver", "ter:Action"}, reason: "Action Failed", level: "error"},
		{name: "a detail that cannot be written", err: &soap.Fault{Reason: "no", Detail: make(chan int)},
			status: 500, codes: []string{"s:Receiver", "ter:Action"}, reason: "Action Failed", level: "error", says: "chan"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logged.take()
			w := post(open("Get", func(context.Context, *soap.Request) (any, error) { return tc.reply, tc.err }),
				envelope("<a:MessageID>m</a:MessageID>", "<d:Get/>"))
			if reason := fault(t, w, tc.status, tc.codes...); reason != tc.reason {
				t.Errorf("the reason is %q, want %q", reason, tc.reason)
			}
			if strings.Contains(w.Body.String(), secret) {
				t.Errorf("the reply tells of our error: %s", w.Body)
			}
			if _, relatesTo := addressing(t, w); relatesTo != "m" {
				t.Errorf("RelatesTo is %q", relatesTo)
			}
			if got := w.Header().Get("Content-Length"); got != fmt.Sprint(w.Body.Len()) {
				t.Errorf("Content-Length is %q for %d bytes", got, w.Body.Len())
			}
			if find(t, w, in(ns.SOAP, "Body"), in(ns.SOAP, "Fault"), in(ns.SOAP, "Detail")) != nil {
				t.Errorf("there is a detail: %s", w.Body)
			}
			got := entries(t, tc.level)
			if len(got) != 1 || got[0]["operation"] != "Get" || !strings.Contains(fmt.Sprint(got[0]["error"]), tc.says) {
				t.Errorf("logged %v, want one at %s that says %q", got, tc.level, tc.says)
			}
		})
	}
	t.Run("a detail", func(t *testing.T) {
		w := post(open("Get", func(context.Context, *soap.Request) (any, error) {
			return nil, &soap.Fault{Receiver: true, Reason: "no", Detail: []any{
				limits{Timeout: soap.FormatDuration(5 * time.Minute), Limit: 100}, cause{At: noon.Format(time.RFC3339)}}}
		}), envelope("", "<d:Get/>"))
		fault(t, w, http.StatusInternalServerError, "s:Receiver")
		detail := []xml.Name{in(ns.SOAP, "Body"), in(ns.SOAP, "Fault"), in(ns.SOAP, "Detail")}
		for _, line := range []struct {
			parent, child xml.Name
			want          string
		}{
			{in(ns.Event, "PullMessagesFaultResponse"), in(ns.Event, "MaxTimeout"), "PT5M"},
			{in(ns.Event, "PullMessagesFaultResponse"), in(ns.Event, "MaxMessageLimit"), "100"},
			{in(ns.WSRF, "ResourceUnknownFault"), in(ns.WSBF, "Timestamp"), "2027-01-06T12:00:00Z"},
		} {
			if at := find(t, w, append(slices.Clone(detail), line.parent, line.child)...); at == nil || at.Text() != line.want {
				t.Errorf("the detail has no %s, %s: %s", line.child.Local, line.want, w.Body)
			}
		}
	})
}

type odd struct{ text string }

// A panic is told of with its place, and without what it was given. The server
// goes on.
func TestPanic(t *testing.T) {
	const secret = "s3cr3t"
	var value any
	server := httptest.NewServer(open("Get", func(_ context.Context, r *soap.Request) (any, error) {
		if value == nil {
			return done{}, nil
		}
		if value == "index" {
			return r.Body.Child[len(r.Body.Child)], nil
		}
		panic(value)
	}))
	defer server.Close()
	for _, tc := range []struct {
		value any
		says  string
	}{
		{secret, "string"},
		{odd{secret}, "soap_test.odd"},
		{errors.New("parse " + secret), "*errors.errorString"},
		{"index", "index out of range [1] with length 1"},
	} {
		t.Run(tc.says, func(t *testing.T) {
			logged.take()
			value = tc.value
			reply, err := server.Client().Post(server.URL, soap12, strings.NewReader(envelope("", "<d:Get>"+secret+"</d:Get>")))
			if err != nil {
				t.Fatal(err)
			}
			w := recorded(t, reply)
			fault(t, w, http.StatusInternalServerError, "s:Receiver", "ter:Action")
			text := logged.take()
			if strings.Contains(text, secret) || strings.Contains(w.Body.String(), secret) {
				t.Errorf("a part of the request is told: %s\n%s", text, w.Body)
			}
			for _, want := range []string{`"level":"error"`, `"operation":"Get"`, tc.says, "TestPanic", "handler_test.go"} {
				if !strings.Contains(text, want) {
					t.Errorf("the log has no %s: %s", want, text)
				}
			}
		})
	}
	value = nil
	reply, err := server.Client().Post(server.URL, soap12, strings.NewReader(envelope("", "<d:Get/>")))
	if err != nil {
		t.Fatal(err)
	}
	ok(t, recorded(t, reply), in(ns.Device, "Done"))
}

// recorded reads a reply that came over a connection.
func recorded(t testing.TB, reply *http.Response) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	for name, values := range reply.Header {
		w.Header()[name] = values
	}
	w.WriteHeader(reply.StatusCode)
	if _, err := io.Copy(w, reply.Body); err != nil {
		t.Fatal(err)
	}
	if err := reply.Body.Close(); err != nil {
		t.Fatal(err)
	}
	return w
}

// broken is a connection that takes nothing.
type broken struct{ http.ResponseWriter }

func (broken) Write([]byte) (int, error)        { return 0, io.ErrClosedPipe }
func (broken) SetWriteDeadline(time.Time) error { return io.ErrClosedPipe }
func (broken) FlushError() error                { return io.ErrClosedPipe }

// Every line of the log on a request says which camera it was for: there may be 32 in it.
func TestLogNamesTheCamera(t *testing.T) {
	d := &device{accounts: map[string]account{"admin": {"s3cr3t", soap.LevelAdministrator}}}
	answers := func(reply any, err error) soap.Operation {
		return soap.Operation{Access: soap.PreAuth, Handle: func(context.Context, *soap.Request) (any, error) { return reply, err }}
	}
	h := soap.NewHandler(d, false, soap.Service{Namespace: ns.Device, Operations: map[string]soap.Operation{
		"Login": operation(soap.ReadSystem),
		"Then":  answers(soap.Then{Reply: done{}, Do: func() {}}, nil),
		"Fails": answers(nil, errors.New("ours")),
		"Mute":  answers(nil, &soap.Fault{Reason: "no", Detail: make(chan int)}),
		"Panics": {Access: soap.PreAuth, Handle: func(context.Context, *soap.Request) (any, error) {
			panic("here")
		}},
	}})
	gone, leave := context.WithCancel(t.Context())
	leave()
	late := newToken("admin", "s3cr3t", time.Now().Add(-time.Hour)).String()
	for _, tc := range []struct {
		name, header, operation string
		change                  func(*http.Request)
		broken                  bool
		says                    []string
	}{
		{name: "by HTTP", operation: "Login", change: func(r *http.Request) { r.Method = http.MethodGet }, says: []string{"request refused"}},
		{name: "no login", operation: "Login", says: []string{"request refused"}},
		{name: "a clock that is wrong", header: late, operation: "Login", says: []string{"login refused: the password is right", "request refused"}},
		{name: "a fault", operation: "Other", says: []string{"request refused"}},
		{name: "a failure", operation: "Fails", says: []string{"operation failed"}},
		{name: "a fault that cannot be written", operation: "Mute", says: []string{"request refused", "fault not sent"}},
		{name: "a panic", operation: "Panics", says: []string{"operation panicked"}},
		{name: "a client that is gone", operation: "Fails", change: func(r *http.Request) { *r = *r.WithContext(gone) }, says: []string{"the client is gone"}},
		{name: "a connection that is broken", operation: "Then", broken: true, says: []string{"no deadline to write", "reply not sent", "reply not flushed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logged.take()
			change := tc.change
			if change == nil {
				change = func(*http.Request) {}
			}
			post(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.broken {
					w = broken{w}
				}
				h.ServeHTTP(w, r)
			}), envelope(tc.header, "<d:"+tc.operation+"/>"), change)
			text := logged.take()
			for _, message := range tc.says {
				if !strings.Contains(text, message) {
					t.Errorf("the log has no %q: %s", message, text)
				}
			}
			for line := range strings.Lines(text) {
				if !strings.Contains(line, `"camera":"lab-1"`) {
					t.Errorf("the camera is not in %s", line)
				}
			}
		})
	}
}

// An operation that waits, as PullMessages, is told when its client leaves, and
// that is no failure of ours.
func TestClientGone(t *testing.T) {
	logged.take()
	waiting, over := make(chan struct{}), make(chan struct{})
	inner := open("Get", func(ctx context.Context, _ *soap.Request) (any, error) {
		close(waiting)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(over)
		inner.ServeHTTP(w, r)
	}))
	defer server.Close()
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	go func() {
		<-waiting
		leave()
	}()
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, strings.NewReader(envelope("", "<d:Get/>")))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Content-Type", soap12)
	if reply, err := server.Client().Do(r); !errors.Is(err, context.Canceled) {
		t.Fatalf("the request gives %v, %v", reply, err)
	}
	<-over
	if got := entries(t, "error"); len(got) != 0 {
		t.Errorf("logged as errors: %v", got)
	}
}

// The client has the whole reply before what is to be done after it comes to its end,
// over a connection.
func TestThen(t *testing.T) {
	read, over := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(open("Get", func(context.Context, *soap.Request) (any, error) {
		return soap.Then{Reply: done{}, Do: func() {
			defer close(over)
			select {
			case <-read:
			case <-time.After(10 * time.Second): // for the test to end if it is wrong
				t.Error("the client has no reply before it is done")
			}
		}}, nil
	}))
	defer server.Close()
	reply, err := server.Client().Post(server.URL, soap12, strings.NewReader(envelope("", "<d:Get/>")))
	if err != nil {
		t.Fatal(err)
	}
	ok(t, recorded(t, reply), in(ns.Device, "Done"))
	close(read)
	<-over
}

// told is a client whose replies are told of, with what is done between them.
type told struct {
	*httptest.ResponseRecorder
	events []string
	broken bool // nothing can be written
}

func (w *told) Write(p []byte) (int, error) {
	w.events = append(w.events, "write")
	if w.broken {
		return 0, io.ErrClosedPipe
	}
	return w.ResponseRecorder.Write(p)
}

func (w *told) FlushError() error {
	w.events = append(w.events, "flush")
	if w.broken {
		return io.ErrClosedPipe
	}
	return nil
}

// unflushed cannot be told to flush.
type unflushed struct{ http.ResponseWriter }

func TestThen_Order(t *testing.T) {
	for name, tc := range map[string]struct {
		reply     any
		err       error
		noDo      bool
		pointer   bool // to a Then
		left      bool // the context of the request is over
		broken    bool
		unflushed bool
		events    []string
		says      string // in the log, for a failure of ours
	}{
		"a reply":                      {reply: done{}, events: []string{"write", "flush", "do"}},
		"a reply that is not written":  {reply: done{}, broken: true, events: []string{"write", "flush", "do"}},
		"a client that has left":       {reply: done{}, left: true, events: []string{"write", "flush", "do"}},
		"the same, nothing written":    {reply: done{}, left: true, broken: true, events: []string{"write", "flush", "do"}},
		"a pointer to a Then":          {reply: done{}, pointer: true, events: []string{"write"}, says: "func()"},
		"nothing to flush with":        {reply: done{}, unflushed: true, events: []string{"write", "do"}},
		"a reply that cannot be made":  {reply: struct{ F func() }{}, events: []string{"write"}, says: "func()"},
		"no reply":                     {events: []string{"write"}, says: "no element"},
		"a reply in a reply":           {reply: soap.Then{Reply: done{}, Do: func() {}}, events: []string{"write"}, says: "func()"},
		"nothing to do":                {reply: done{}, noDo: true, events: []string{"write"}, says: "Do"},
		"nothing to do, and no reply":  {noDo: true, events: []string{"write"}, says: "Do"},
		"a fault beside it":            {reply: done{}, err: soap.Invalid("ter:No", "no"), events: []string{"write"}},
		"an error of ours, beside it":  {reply: done{}, err: errors.New("broken"), events: []string{"write"}, says: "broken"},
		"a fault beside nothing to do": {err: soap.Invalid("ter:No", "no"), noDo: true, events: []string{"write"}},
	} {
		t.Run(name, func(t *testing.T) {
			logged.take()
			client := &told{ResponseRecorder: httptest.NewRecorder(), broken: tc.broken}
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			h := open("Get", func(context.Context, *soap.Request) (any, error) {
				then := soap.Then{Reply: tc.reply, Do: func() { client.events = append(client.events, "do") }}
				if tc.noDo {
					then.Do = nil
				}
				if tc.left {
					leave()
				}
				if tc.pointer {
					return &then, tc.err
				}
				return then, tc.err
			})
			post(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				r = r.WithContext(ctx)
				if tc.unflushed {
					h.ServeHTTP(unflushed{client}, r)
					return
				}
				h.ServeHTTP(client, r)
			}), envelope("", "<d:Get/>"))
			if !slices.Equal(client.events, tc.events) {
				t.Errorf("what is done is %q, want %q", client.events, tc.events)
			}
			failures := entries(t, "error")
			switch {
			case tc.says != "":
				fault(t, client.ResponseRecorder, http.StatusInternalServerError, "s:Receiver", "ter:Action")
				if len(failures) != 1 || failures[0]["operation"] != "Get" || !strings.Contains(fmt.Sprint(failures[0]["error"]), tc.says) {
					t.Errorf("logged %v, want one that says %q", failures, tc.says)
				}
			case tc.err != nil:
				fault(t, client.ResponseRecorder, http.StatusBadRequest, "s:Sender", "ter:InvalidArgVal", "ter:No")
			case !tc.broken:
				ok(t, client.ResponseRecorder, in(ns.Device, "Done"))
			}
			if tc.says == "" && len(failures) != 0 {
				t.Errorf("logged as errors: %v", failures)
			}
		})
	}
}

// A panic after the reply is told of as another, in the log alone: the client has its
// reply, and the server goes on, on the same connection.
func TestThen_Panic(t *testing.T) {
	const secret = "s3cr3t"
	server := httptest.NewServer(open("Get", func(context.Context, *soap.Request) (any, error) {
		return soap.Then{Reply: done{}, Do: func() { panic(secret) }}, nil
	}))
	defer server.Close()
	logged.take()
	for range 2 {
		reply, err := server.Client().Post(server.URL, soap12, strings.NewReader(envelope("", "<d:Get/>")))
		if err != nil {
			t.Fatal(err)
		}
		ok(t, recorded(t, reply), in(ns.Device, "Done"))
	}
	server.Close() // which waits for the requests
	text := logged.take()
	if strings.Count(text, "\n") != 2 || strings.Contains(text, secret) {
		t.Errorf("logged %s", text)
	}
	for _, want := range []string{`"level":"error"`, `"operation":"Get"`, `"panic":"string"`, "TestThen_Panic", "handler_test.go"} {
		if strings.Count(text, want) < 2 {
			t.Errorf("the log has not twice %s: %s", want, text)
		}
	}
}
