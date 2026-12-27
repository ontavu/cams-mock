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
	"io"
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
			fault(t, post(open("Get", uncalled(t)), body), http.StatusBadRequest, "s:Sender", "ter:WellFormed")
		})
	}
}

// What a request may ask of the parser is bounded by its marks, and not by its
// bytes alone.
func TestEnvelope_Marks(t *testing.T) {
	const most = 4096
	h := open("Get", operation(soap.PreAuth).Handle)
	// with is a request with so many "<" and "=" in all.
	with := func(elements, attributes int) string {
		bare := envelope("", "<d:Get></d:Get>")
		var b strings.Builder
		for i := range attributes - strings.Count(bare, "=") {
			fmt.Fprintf(&b, " a%d='b'", i)
		}
		b.WriteString(">" + strings.Repeat("<x/>", elements-strings.Count(bare, "<")))
		return envelope("", "<d:Get"+b.String()+"</d:Get>")
	}
	ok(t, post(h, with(most, 100)), in(ns.Device, "Done"))
	ok(t, post(h, with(100, most)), in(ns.Device, "Done"))
	ok(t, post(h, with(most, most)), in(ns.Device, "Done"))
	fault(t, post(h, with(most+1, 100)), http.StatusBadRequest, "s:Sender", "ter:WellFormed")
	fault(t, post(h, with(100, most+1)), http.StatusBadRequest, "s:Sender", "ter:WellFormed")
}

// What is over the bounds is refused before a tree is built of it, which would take
// some 20 MB.
func TestEnvelope_MarksCost(t *testing.T) {
	h := soap.NewHandler(&device{}, false, soap.Service{Namespace: ns.Device, Operations: map[string]soap.Operation{
		"Get": {Access: soap.PreAuth, Handle: uncalled(t)}}})
	for name, body := range map[string]string{
		"elements":   envelope("", "<d:Get>"+strings.Repeat("<a/>", 65000)+"</d:Get>"),
		"attributes": envelope("", "<d:Get"+strings.Repeat(" a=''", 52000)+"/>"),
	} {
		// What it takes to read its bytes depends on the build: -race doubles it.
		reading := allocated(func() {
			if _, err := io.ReadAll(strings.NewReader(body)); err != nil {
				t.Fatal(err)
			}
		})
		cost := allocated(func() {
			fault(t, post(h, body), http.StatusBadRequest, "s:Sender", "ter:WellFormed")
		})
		if cost > reading+1<<20 {
			t.Errorf("%s: %d bytes are allocated, and %d to read it alone", name, cost, reading)
		}
	}
	logged.take()
}

// The log says where a request stops being XML, and why, and repeats none of it: a
// password can be where it breaks.
func TestEnvelope_Log(t *testing.T) {
	const secret = "s3cr3tPa5s"
	// Its line is the seventh of the request.
	password := func(text string) string {
		return envelope("<w:Security><w:UsernameToken>\n<w:Password>"+text+"</w:Password></w:UsernameToken></w:Security>", get)
	}
	cutAfter := func(body string) string { return body[:strings.Index(body, secret)+len(secret)] }
	good := password(secret)
	for name, tc := range map[string]struct{ body, says string }{
		"cut in the password":     {cutAfter(good), "the tags do not match"},
		"cut in a tag":            {cutAfter(password("<" + secret)), "line 7: unexpected EOF"},
		"cut in an end tag":       {cutAfter(password("</" + secret)), "line 7: unexpected EOF"},
		"an entity":               {password("x&" + secret + ";"), "line 7: invalid character entity"},
		"a long entity":           {password("x&" + strings.Repeat(secret, 1000) + ";"), "line 7: invalid character entity"},
		"an ampersand":            {password(secret[:4] + "&" + secret[4:]), "line 7: invalid character entity"},
		"a character by number":   {password("&#" + secret + ";"), "line 7: invalid character entity"},
		"a less-than":             {password(secret[:3] + "<" + secret[3:]), "line 7: expected attribute name"},
		"a tag left open":         {password("<" + secret + ">"), "the tags do not match"},
		"an end of another":       {password("</" + secret + ">"), "the tags do not match"},
		"an end with more":        {password("</" + secret + " x>"), "line 7"},
		"an attribute alone":      {strings.Replace(good, "Password>"+secret, "Password "+secret+">", 1), "line 7: attribute name without ="},
		"an attribute not quoted": {strings.Replace(good, "Password>"+secret, "Password a="+secret+">", 1), "line 7: unquoted or missing attribute value"},
		"a tag in an attribute":   {strings.Replace(good, "Password>"+secret, `Password a="<`+secret+`">`, 1), "line 7: unescaped < inside quoted string"},
		"a name that is none":     {password("<" + secret + "\u00d7>"), "line 7: invalid XML name"},
		"a control character":     {password(secret + "\x01"), "line 7: illegal character code"},
		"not UTF-8":               {password(secret + "\xff"), "line 7: invalid UTF-8"},
		"an end of CDATA":         {password(secret + "]]>"), "line 7"},
		"not a CDATA":             {password("<![" + secret), "line 7"},
		"not a comment":           {password("<!-- " + secret + "--" + secret + " -->"), "line 7"},
		"another version of XML":  {strings.Replace(good, `"1.0"`, `"`+secret+`"`, 1), "this is not XML: "},
		"a version in the middle": {password(`<?xml version="` + secret + `"?>`), "this is not XML: "},
		"a DTD":                   {`<!DOCTYPE ` + secret + `>` + good, "a DTD is not accepted"},
		"text before it":          {secret + good, "text outside the Envelope"},
		"an instruction after it": {good + "<?" + secret + "?>", "something after the Envelope"},
	} {
		t.Run(name, func(t *testing.T) {
			logged.take()
			w := post(open("Get", uncalled(t)), tc.body)
			fault(t, w, http.StatusBadRequest, "s:Sender", "ter:WellFormed")
			text := logged.take()
			if !strings.Contains(text, `"level":"debug"`) || !strings.Contains(text, tc.says) || len(text) > 1000 {
				t.Errorf("logged %.500s, want %q", text, tc.says)
			}
			// Nor a piece of it.
			for i := range len(secret) - 3 {
				if piece := secret[i : i+4]; strings.Contains(text, piece) || strings.Contains(w.Body.String(), piece) {
					t.Fatalf("%q is told: %.500s\n%s", piece, text, w.Body)
				}
			}
		})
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
			reason := fault(t, post(open("Get", uncalled(t)), body), http.StatusInternalServerError, "s:VersionMismatch")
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

// The namespace of an attribute is found by a walk through all those of its element
// and of what is above it: to look up all of thousands takes the square of that. How
// many are looked up is bounded, and it is this number which is tested here, not the
// time, which says nothing on a busy machine.
func TestEnvelope_MustUnderstand_Often(t *testing.T) {
	const most = 4
	often := func(n int) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, " p%d:mustUnderstand='1'", i)
		}
		return b.String()
	}
	// The worst that is let through: all the blocks there can be, each with all it can
	// have, below as many attributes as can be.
	worst := envelope(strings.Repeat("<x"+often(most)+"/>", 64), "<d:Get/>")
	var fill strings.Builder
	for i := range 4096 - strings.Count(worst, "=") {
		fmt.Fprintf(&fill, " a%d=''", i)
	}
	worst = strings.Replace(worst, "<e:Envelope", "<e:Envelope"+fill.String(), 1)

	h := open("Get", operation(soap.PreAuth).Handle)
	for name, tc := range map[string]struct {
		header string
		codes  []string // none for a good request
	}{
		"as often as can be":                                  {"<x" + often(most) + "/>", nil},
		"the last of them ours":                               {"<x" + often(most-1) + ` e:mustUnderstand="1"/>`, []string{"s:MustUnderstand"}},
		"the first of them ours":                              {`<x e:mustUnderstand="1"` + often(most-1) + "/>", []string{"s:MustUnderstand"}},
		"said twice, true and false":                          {`<x xmlns:f="` + ns.SOAP + `" e:mustUnderstand="1" f:mustUnderstand="0"/>`, []string{"s:MustUnderstand"}},
		"said twice, false and true":                          {`<x xmlns:f="` + ns.SOAP + `" e:mustUnderstand="0" f:mustUnderstand="1"/>`, []string{"s:MustUnderstand"}},
		"too often":                                           {"<x" + often(most+1) + "/>", []string{"s:Sender", "ter:WellFormed"}},
		"too often, the first ours":                           {`<x e:mustUnderstand="1"` + often(most) + "/>", []string{"s:Sender", "ter:WellFormed"}},
		"too often, the last no one's":                        {"<x" + often(most) + ` mustUnderstand="1"/>`, []string{"s:Sender", "ter:WellFormed"}},
		"too often in the last block":                         {strings.Repeat("<x/>", 62) + "<x" + often(most+1) + "/>", []string{"s:Sender", "ter:WellFormed"}},
		"far too often":                                       {"<x" + often(4000) + "/>", []string{"s:Sender", "ter:WellFormed"}},
		"too often, and before it one that is not understood": {`<x e:mustUnderstand="1"/><x` + often(most+1) + "/>", []string{"s:Sender", "ter:WellFormed"}},
		"too often, and after it one that is not understood":  {"<x" + often(most+1) + `/><x e:mustUnderstand="1"/>`, []string{"s:Sender", "ter:WellFormed"}},
		"another name":                                        {"<x" + strings.ReplaceAll(often(most+1), "must", "may") + "/>", nil},
	} {
		t.Run(name, func(t *testing.T) {
			// The fault has the identifier, be it after the block.
			const id = "<a:MessageID>m</a:MessageID>"
			for _, header := range []string{id + tc.header, tc.header + id} {
				w := post(h, envelope(header, "<d:Get/>"))
				switch len(tc.codes) {
				case 0:
					ok(t, w, in(ns.Device, "Done"))
				case 1:
					fault(t, w, http.StatusInternalServerError, tc.codes...)
				default:
					fault(t, w, http.StatusBadRequest, tc.codes...)
				}
				if _, relatesTo := addressing(t, w); relatesTo != "m" {
					t.Errorf("RelatesTo is %q", relatesTo)
				}
			}
		})
	}
	ok(t, post(h, worst), in(ns.Device, "Done"))
	fault(t, post(h, strings.Replace(worst, "<e:Envelope", "<e:Envelope a=''", 1)), http.StatusBadRequest, "s:Sender", "ter:WellFormed")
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
		// Section 9.9 has it for the faults of WS-BaseNotification, and so of events.
		{"not offered, of events", blocks, `<Seek xmlns="` + ns.Event + `"/>`, 500, "", faultAction, id},
		{"not offered, of notifications", "", `<PauseSubscription xmlns="` + ns.WSNT + `"/>`, 500, "", faultAction, "-"},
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

// What a service sends unasked is written as a reply is, with the properties that it gives.
func TestWriteMessage(t *testing.T) {
	declarations := ""
	for _, a := range ns.Declarations() {
		declarations += fmt.Sprintf(" %s=%q", a.Name.Local, a.Value)
	}
	const start, end = `<?xml version="1.0" encoding="UTF-8"?>` + "\n<s:Envelope", "<s:Body><tds:Done></tds:Done></s:Body></s:Envelope>"
	for name, tc := range map[string]struct {
		header soap.Addressing
		want   string
	}{
		"nothing": {soap.Addressing{}, ""},
		"all": {soap.Addressing{Action: "urn:a", MessageID: "urn:b", RelatesTo: "urn:c", To: "http://d/?e&f"},
			"<s:Header><wsa:Action>urn:a</wsa:Action><wsa:MessageID>urn:b</wsa:MessageID>" +
				"<wsa:RelatesTo>urn:c</wsa:RelatesTo><wsa:To>http://d/?e&amp;f</wsa:To></s:Header>"},
		"some": {soap.Addressing{MessageID: "urn:b"}, "<s:Header><wsa:MessageID>urn:b</wsa:MessageID></s:Header>"},
	} {
		document, err := soap.WriteMessage(tc.header, done{})
		if want := start + declarations + ">" + tc.want + end; err != nil || string(document) != want {
			t.Errorf("%s: wrote %v\n%s\nwant\n%s", name, err, document, want)
		}
	}
	if document, err := soap.WriteMessage(soap.Addressing{Action: "urn:a"}, nil); err == nil {
		t.Errorf("a body of nothing gives %s", document)
	}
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
