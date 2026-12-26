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
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/soap"
)

// deep is an envelope whose elements are n deep.
func deep(n int) string {
	n -= 3 // the envelope, the body and the operation
	return envelope("", "<d:Get>"+strings.Repeat("<x>", n)+strings.Repeat("</x>", n)+"</d:Get>")
}

func TestEnvelope(t *testing.T) {
	good := envelope("", "<d:Get/>")
	for name, body := range map[string]string{
		"usual":                     good,
		"a mark of the byte order":  "\ufeff" + good,
		"white space after it":      good + "\r\n\t ",
		"a comment before it":       strings.Replace(good, "<e:Env", "<!-- a --><e:Env", 1),
		"comments inside":           strings.ReplaceAll(good, "\t<e:", "<!-- a --><e:"),
		"no header":                 `<Envelope xmlns="` + ns.SOAP + `"><Body><Get xmlns="` + ns.Device + `"/></Body></Envelope>`,
		"no declaration of XML":     strings.TrimPrefix(good, `<?xml version="1.0" encoding="UTF-8"?>`),
		"as deep as can be":         deep(64),
		"as many headers as can be": envelope(strings.Repeat("<x/>", 64), "<d:Get/>"),
		"a prefix bound twice":      envelope("", `<e:Get xmlns:e="`+ns.Device+`"/>`),
	} {
		t.Run(name, func(t *testing.T) {
			h := open("Get", func(_ context.Context, r *soap.Request) (any, error) {
				if r.Body.Tag != "Get" || r.Path != service || r.To != "" {
					t.Errorf("the request is %s at %s to %q", r.Body.Tag, r.Path, r.To)
				}
				return done{}, nil
			})
			ok(t, post(h, body), in(ns.Device, "Done"))
		})
	}
}

func TestEnvelope_NotWellFormed(t *testing.T) {
	good := envelope("", "<d:Get/>")
	doctype := `<!DOCTYPE a [<!ENTITY b "c">]>`
	inside := func(old, new string) string { return strings.Replace(good, old, new, 1) }
	for name, body := range map[string]string{
		"white space":              " \n",
		"not XML":                  "GetUsers",
		"JSON":                     `{"a": "<b/>"}`,
		"cut short":                strings.TrimSuffix(good, "</e:Envelope>"),
		"an end too many":          good + "</e:Envelope>",
		"another end":              inside("</e:Body>", "</d:Body>"),
		"not UTF-8":                inside("<d:Get/>", "<d:Get>\xff</d:Get>"),
		"an entity":                inside("<d:Get/>", "<d:Get>&b;</d:Get>"),
		"a DTD":                    inside("<e:Env", doctype+"<e:Env"),
		"a DTD in the body":        inside("<d:Get/>", doctype+"<d:Get/>"),
		"a DTD deep down":          inside("<d:Get/>", "<d:Get><x><x>"+doctype+"</x></x></d:Get>"),
		"a DTD after it":           good + doctype,
		"too deep":                 deep(65),
		"far too deep":             deep(30000),
		"text before it":           "a" + good,
		"text after it":            good + "a",
		"a comment after it":       good + "<!-- a -->",
		"an instruction after it":  good + "<?a b?>",
		"a second envelope":        good + good[strings.Index(good, "<e:"):],
		"no body":                  inside("<e:Body><d:Get/></e:Body>", ""),
		"two bodies":               inside("</e:Body>", "</e:Body><e:Body><d:Get/></e:Body>"),
		"an empty body":            envelope("", ""),
		"text for a body":          envelope("", "Get"),
		"two operations":           envelope("", "<d:Get/><d:Get/>"),
		"two headers":              inside("<e:Header>", "<e:Header/><e:Header>"),
		"a header after the body":  inside("</e:Body>", "</e:Body><e:Header/>"),
		"something after the body": inside("</e:Body>", "</e:Body><d:Get/>"),
		"a body of another kind":   strings.ReplaceAll(good, "e:Body", "d:Body"),
		"too many headers":         envelope(strings.Repeat("<x/>", 65), "<d:Get/>"),
	} {
		t.Run(name, func(t *testing.T) {
			h := open("Get", func(context.Context, *soap.Request) (any, error) {
				t.Error("the operation is called")
				return done{}, nil
			})
			fault(t, post(h, body), http.StatusBadRequest, "s:Sender", "ter:WellFormed")
		})
	}
}

// The log says what is wrong with the XML, and cuts it.
func TestEnvelope_Log(t *testing.T) {
	logged.take()
	name := strings.Repeat("b", 100000)
	fault(t, post(open("Get", nil), envelope("", "<d:Get>&"+name+";</d:Get>")), http.StatusBadRequest, "s:Sender", "ter:WellFormed")
	if text := logged.take(); !strings.Contains(text, "invalid character entity &bb") || len(text) > 1000 {
		t.Errorf("logged %d bytes: %.500s", len(text), text)
	}
}

// Table 5 of ONVIF Core section 5.11.2.2.
func TestEnvelope_Version(t *testing.T) {
	good := envelope("", "<d:Get/>")
	for name, body := range map[string]string{
		"SOAP 1.1":        strings.Replace(good, ns.SOAP, "http://schemas.xmlsoap.org/soap/envelope/", 1),
		"no namespace":    "<Envelope><Body><Get/></Body></Envelope>",
		"no such prefix":  "<z:Envelope/>",
		"another element": `<Body xmlns="` + ns.SOAP + `"/>`,
	} {
		t.Run(name, func(t *testing.T) {
			reason := fault(t, post(open("Get", nil), body), http.StatusInternalServerError, "s:VersionMismatch")
			if reason != "SOAP version mismatch" {
				t.Errorf("the reason is %q", reason)
			}
		})
	}
}

func TestEnvelope_MustUnderstand(t *testing.T) {
	const other = `xmlns:x="urn:x"`
	for name, tc := range map[string]struct {
		header     string
		understood bool
	}{
		"1":                         {`<x:A ` + other + ` e:mustUnderstand="1"/>`, false},
		"true":                      {`<x:A ` + other + ` e:mustUnderstand=" true "/>`, false},
		"after others":              {`<a:To e:mustUnderstand="1">b</a:To><x:A ` + other + `/><x:A ` + other + ` e:mustUnderstand="1"/>`, false},
		"0":                         {`<x:A ` + other + ` e:mustUnderstand="0"/>`, true},
		"false":                     {`<x:A ` + other + ` e:mustUnderstand="false"/>`, true},
		"none":                      {`<x:A ` + other + `/>`, true},
		"without the namespace":     {`<x:A ` + other + ` mustUnderstand="1"/>`, true},
		"in another namespace":      {`<x:A ` + other + ` x:mustUnderstand="1"/>`, true},
		"not on a block":            {`<x:A ` + other + `><x:B e:mustUnderstand="1"/></x:A>`, true},
		"addressing":                {`<a:ReplyTo e:mustUnderstand="1"/><a:Action e:mustUnderstand="true">b</a:Action>`, true},
		"security":                  {`<w:Security e:mustUnderstand="1"/>`, true},
		"another of security":       {`<w:Other e:mustUnderstand="1"/>`, false},
		"a Security of another":     {`<x:Security ` + other + ` e:mustUnderstand="1"/>`, false},
		"the addressing of 2004/08": {`<x:To xmlns:x="http://schemas.xmlsoap.org/ws/2004/08/addressing" e:mustUnderstand="1"/>`, false},
	} {
		t.Run(name, func(t *testing.T) {
			h := open("Get", operation(soap.ReadSystem).Handle)
			w := post(h, envelope(tc.header, "<d:Get/>"))
			if tc.understood {
				ok(t, w, in(ns.Device, "Done"))
				return
			}
			if reason := fault(t, w, http.StatusInternalServerError, "s:MustUnderstand"); reason != "SOAP header blocks not understood" {
				t.Errorf("the reason is %q", reason)
			}
		})
	}
}

// addressing gives the WS-Addressing properties of a reply, "-" for none.
func addressing(t *testing.T, w *httptest.ResponseRecorder) (action, relatesTo string) {
	t.Helper()
	text := func(name string) string {
		if e := find(t, w, in(ns.SOAP, "Header"), in(ns.WSA, name)); e != nil {
			return e.Text()
		}
		return "-"
	}
	return text("Action"), text("RelatesTo")
}

// ONVIF Core section 9: the examples of 9.10, and the action of faults in 9.9.
func TestAddressing(t *testing.T) {
	const faultAction = "http://www.w3.org/2005/08/addressing/soap/fault"
	var to string
	handle := func(_ context.Context, r *soap.Request) (any, error) {
		to = r.To
		if r.Body.Tag == "Refuse" {
			return nil, soap.Invalid("ter:No", "no")
		}
		return done{}, nil
	}
	h := soap.NewHandler(&device{}, true, soap.Service{Namespace: ns.Device, Operations: map[string]soap.Operation{
		"Get":    {Access: soap.ReadMedia, Handle: handle},
		"Pull":   {Access: soap.ReadMedia, Handle: handle, ReplyAction: "urn:PullResponse"},
		"Refuse": {Access: soap.ReadMedia, Handle: handle, ReplyAction: "urn:RefuseResponse"},
	}})
	const id, blocks = "urn:uuid:<1&2>", `<a:To>
		http://160.10.64.10/Subscription?Idx=0&amp;b </a:To><a:MessageID> urn:uuid:&lt;1&amp;2&gt; </a:MessageID>`
	longest := strings.Repeat("é", 1024/2)
	for _, tc := range []struct {
		name, header, body    string
		status                int
		to, action, relatesTo string
	}{
		{"nothing asked", "", "<d:Get/>", 200, "", "-", "-"},
		{"an identifier", blocks, "<d:Get/>", 200, "http://160.10.64.10/Subscription?Idx=0&b", "-", id},
		{"an action", "", "<d:Pull/>", 200, "", "urn:PullResponse", "-"},
		{"both", blocks, "<d:Pull/>", 200, "http://160.10.64.10/Subscription?Idx=0&b", "urn:PullResponse", id},
		{"a fault of the operation", blocks, "<d:Refuse/>", 400, "http://160.10.64.10/Subscription?Idx=0&b", faultAction, id},
		{"not offered", blocks, "<d:Other/>", 500, "", "-", id},
		{"not understood, said first", `<x e:mustUnderstand="1"/>` + blocks, "<d:Pull/>", 500, "", "-", id},
		{"a bad body", blocks, "", 400, "", "-", id},
		{"an empty identifier", "<a:MessageID/>", "<d:Get/>", 200, "", "-", "-"},
		{"another namespace", `<MessageID>a</MessageID><To>b</To>`, "<d:Get/>", 200, "", "-", "-"},
		{"the longest identifier", "<a:MessageID>" + longest + "</a:MessageID>", "<d:Get/>", 200, "", "-", longest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			to = ""
			w := post(h, envelope(tc.header, tc.body))
			if w.Code != tc.status {
				t.Fatalf("status is %d, want %d: %s", w.Code, tc.status, w.Body)
			}
			if action, relatesTo := addressing(t, w); action != tc.action || relatesTo != tc.relatesTo {
				t.Errorf("Action is %q and RelatesTo %q, want %q and %q", action, relatesTo, tc.action, tc.relatesTo)
			}
			if to != tc.to {
				t.Errorf("To is %q, want %q", to, tc.to)
			}
			if header := find(t, w, in(ns.SOAP, "Header")); header != nil && len(header.ChildElements()) == 0 {
				t.Errorf("an empty header: %s", w.Body)
			}
		})
	}
	t.Run("an identifier too long", func(t *testing.T) {
		w := post(h, envelope("<a:MessageID>"+longest+"x</a:MessageID>", "<d:Get/>"))
		fault(t, w, http.StatusBadRequest, "s:Sender", "ter:InvalidArgVal")
		if _, relatesTo := addressing(t, w); relatesTo != "-" || w.Body.Len() > 4096 {
			t.Errorf("RelatesTo is %.20q, in %d bytes", relatesTo, w.Body.Len())
		}
	})
}

// Each element of a reply is read back in the namespace its prefix stands for in
// the table of ns.
func TestReply_Namespaces(t *testing.T) {
	type item struct {
		XMLName xml.Name
		Text    string `xml:"tt:Text"`
	}
	type reply struct {
		XMLName xml.Name `xml:"trt:GetProfilesResponse"`
		Token   string   `xml:"token,attr"`
		Items   []item
	}
	var want []xml.Name
	var items []item
	for _, a := range ns.Declarations() {
		prefix := strings.TrimPrefix(a.Name.Local, "xmlns:")
		want = append(want, in(a.Value, "Of-"+prefix))
		items = append(items, item{xml.Name{Local: prefix + ":Of-" + prefix}, "a <b> & \x00c"})
	}
	h := open("Get", func(context.Context, *soap.Request) (any, error) {
		return &reply{Token: `"t"`, Items: items}, nil
	})
	w := post(h, envelope("", "<d:Get/>"))
	ok(t, w, in(ns.Media, "GetProfilesResponse"))
	if got := w.Header().Get("Content-Length"); got != fmt.Sprint(w.Body.Len()) {
		t.Errorf("Content-Length is %q for %d bytes", got, w.Body.Len())
	}
	if !strings.HasPrefix(w.Body.String(), `<?xml version="1.0" encoding="UTF-8"?>`) {
		t.Errorf("no declaration: %.60s", w.Body)
	}
	root := find(t, w, in(ns.SOAP, "Body"), in(ns.Media, "GetProfilesResponse"))
	if got := root.SelectAttrValue("token", ""); got != `"t"` {
		t.Errorf("the attribute is %q", got)
	}
	var got []xml.Name
	for _, child := range root.ChildElements() {
		got = append(got, in(child.NamespaceURI(), child.Tag))
		if text := child.ChildElements()[0]; text.NamespaceURI() != ns.Schema || text.Text() != "a <b> & \ufffdc" {
			t.Errorf("the text is %q in %q", text.Text(), text.NamespaceURI())
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("the elements are %v, want %v", got, want)
	}
}
