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

package discovery

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/uuid"
)

const probeID = "urn:uuid:8f23aa06-b090-4844-9167-66167704aaee"

// What go-wsd v2.0.0 sends for two types and a scope, as captured.
const goWSDProbe = `<?xml version="1.0" encoding="UTF-8"?><soap-env:Envelope ` +
	`xmlns:soap-env="http://www.w3.org/2003/05/soap-envelope" ` +
	`xmlns:soap-enc="http://www.w3.org/2003/05/soap-encoding" ` +
	`xmlns:a="http://schemas.xmlsoap.org/ws/2004/08/addressing"><soap-env:Header>` +
	`<a:Action soap-env:mustUnderstand="1">http://schemas.xmlsoap.org/ws/2005/04/discovery/Probe</a:Action>` +
	`<a:MessageID>` + probeID + `</a:MessageID>` +
	`<a:ReplyTo><a:Address>http://schemas.xmlsoap.org/ws/2004/08/addressing/role/anonymous</a:Address></a:ReplyTo>` +
	`<a:To soap-env:mustUnderstand="1">urn:schemas-xmlsoap-org:ws:2005:04:discovery</a:To></soap-env:Header>` +
	`<soap-env:Body><d:Probe xmlns:d="http://schemas.xmlsoap.org/ws/2005/04/discovery">` +
	`<d:Types xmlns:t0="http://www.onvif.org/ver10/device/wsdl" xmlns:t1="http://www.onvif.org/ver10/network/wsdl">` +
	`t0:Device t1:NetworkVideoTransmitter</d:Types><d:Scopes>onvif://www.onvif.org/type/video_encoder</d:Scopes>` +
	`</d:Probe></soap-env:Body></soap-env:Envelope>`

// The other usual shape: every prefix declared at the root, lines and indents, an
// identifier that is no URN, and a rule for the scopes.
const indentedProbe = `<?xml version="1.0" encoding="utf-8"?>
<e:Envelope xmlns:e="http://www.w3.org/2003/05/soap-envelope"
            xmlns:w="http://schemas.xmlsoap.org/ws/2004/08/addressing"
            xmlns:d="http://schemas.xmlsoap.org/ws/2005/04/discovery"
            xmlns:dn="http://www.onvif.org/ver10/network/wsdl">
  <!-- a comment -->
  <e:Header>
    <w:MessageID>
      uuid:84ede3de-7dec-11d0-c360-f01234567890
    </w:MessageID>
    <w:To e:mustUnderstand="true">urn:schemas-xmlsoap-org:ws:2005:04:discovery</w:To>
    <w:Action e:mustUnderstand="true">http://schemas.xmlsoap.org/ws/2005/04/discovery/Probe</w:Action>
  </e:Header>
  <e:Body>
    <d:Probe>
      <d:Types>dn:NetworkVideoTransmitter</d:Types>
      <d:Scopes MatchBy="http://schemas.xmlsoap.org/ws/2005/04/discovery/strcmp0">
        onvif://www.onvif.org/name/a
        onvif://www.onvif.org/name/b
      </d:Scopes>
    </d:Probe>
  </e:Body>
</e:Envelope>
`

// datagram is a request with this identifier and this body, whose prefixes are
// declared at the root.
func datagram(messageID, body string) string {
	return `<s:Envelope xmlns:s="` + ns.SOAP + `" xmlns:wsa="` + nsAddressing + `" xmlns:d="` + nsDiscovery +
		`" xmlns:dn="` + nsNetwork + `" xmlns:tds="` + ns.Device + `"><s:Header><wsa:MessageID>` + messageID +
		`</wsa:MessageID></s:Header><s:Body>` + body + `</s:Body></s:Envelope>`
}

func resolveOf(address string) string {
	return `<d:Resolve><wsa:EndpointReference><wsa:Address>` + address +
		`</wsa:Address></wsa:EndpointReference></d:Resolve>`
}

func TestParse(t *testing.T) {
	const someone = "urn:uuid:0f0e0d0c-0b0a-4908-8706-3f12abcdef01"
	device := xml.Name{Space: ns.Device, Local: "Device"}
	transmitter := xml.Name{Space: nsNetwork, Local: "NetworkVideoTransmitter"}
	types := func(names string) string { return `<d:Probe><d:Types>` + names + `</d:Types></d:Probe>` }
	for _, tc := range []struct {
		name string
		in   string
		want request
	}{
		{"what go-wsd sends", goWSDProbe, request{
			kind: probe, messageID: probeID, types: []xml.Name{device, transmitter},
			scopes: []string{"onvif://www.onvif.org/type/video_encoder"}}},
		{"indented", indentedProbe, request{
			kind: probe, messageID: "uuid:84ede3de-7dec-11d0-c360-f01234567890", types: []xml.Name{transmitter},
			scopes:  []string{"onvif://www.onvif.org/name/a", "onvif://www.onvif.org/name/b"},
			matchBy: nsDiscovery + "/strcmp0"}},
		{"behind a byte order mark", "\ufeff" + goWSDProbe, request{
			kind: probe, messageID: probeID, types: []xml.Name{device, transmitter},
			scopes: []string{"onvif://www.onvif.org/type/video_encoder"}}},
		{"for nothing", datagram("x", `<d:Probe/>`), request{kind: probe, messageID: "x"}},
		{"between tabs", "\t" + datagram("x", `<d:Probe/>`) + "\t", request{kind: probe, messageID: "x"}},
		{"for empty lists", datagram("x", `<d:Probe><d:Types> </d:Types><d:Scopes/></d:Probe>`),
			request{kind: probe, messageID: "x"}},
		{"an escaped identifier", datagram("&lt;a&gt; &amp; b", `<d:Probe/>`),
			request{kind: probe, messageID: "<a> & b"}},
		{"white space in an identifier", datagram("a&#x9;&#xA;&#xD; b", `<d:Probe/>`),
			request{kind: probe, messageID: "a\t\n\r b"}},
		{"Resolve", datagram("x", resolveOf(" "+someone+"\n")),
			request{kind: resolve, messageID: "x", endpoint: someone}},
		// A type is known by its namespace, wherever its prefix is declared, and by the
		// innermost of the declarations.
		{"the default namespace", datagram("x",
			`<d:Probe><d:Types xmlns="`+ns.Device+`">Device</d:Types></d:Probe>`),
			request{kind: probe, messageID: "x", types: []xml.Name{device}}},
		{"a prefix declared on Probe", datagram("x",
			`<d:Probe xmlns:q="`+ns.Device+`"><d:Types>q:Device</d:Types></d:Probe>`),
			request{kind: probe, messageID: "x", types: []xml.Name{device}}},
		{"a prefix declared on Body", strings.Replace(datagram("x", types("q:Device")),
			`<s:Body>`, `<s:Body xmlns:q="`+ns.Device+`">`, 1),
			request{kind: probe, messageID: "x", types: []xml.Name{device}}},
		{"a prefix declared again", datagram("x",
			`<d:Probe xmlns:tds="urn:other"><d:Types xmlns:tds="`+nsNetwork+`">tds:Device</d:Types></d:Probe>`),
			request{kind: probe, messageID: "x", types: []xml.Name{{Space: nsNetwork, Local: "Device"}}}},
		{"a prefix not declared", datagram("x", types("q:Device")),
			request{kind: probe, messageID: "x", types: []xml.Name{{Local: "Device"}}}},
		{"no prefix nor default namespace", datagram("x", types("Device")),
			request{kind: probe, messageID: "x", types: []xml.Name{{Local: "Device"}}}},
		// What has the name of a part and another namespace is no part of the request.
		{"the Types of another", datagram("x", `<d:Probe><wsa:Types>tds:Device</wsa:Types></d:Probe>`),
			request{kind: probe, messageID: "x"}},
		{"the Scopes of another", datagram("x", `<d:Probe><wsa:Scopes MatchBy="a">a:b</wsa:Scopes></d:Probe>`),
			request{kind: probe, messageID: "x"}},
		{"the EndpointReference of another", datagram("x", `<d:Resolve><d:EndpointReference><wsa:Address>`+someone+
			`</wsa:Address></d:EndpointReference></d:Resolve>`), request{kind: resolve, messageID: "x"}},
		{"the Address of another", datagram("x", `<d:Resolve><wsa:EndpointReference><d:Address>`+someone+
			`</d:Address></wsa:EndpointReference></d:Resolve>`), request{kind: resolve, messageID: "x"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parse([]byte(tc.in))
			if want := fmt.Sprintf("%q", tc.want); !ok || fmt.Sprintf("%q", got) != want {
				t.Fatalf("parse() = %q, %t, want %s", got, ok, want)
			}
		})
	}
}

// White space is that of XML 1.0 section 2.3, space, tab, CR and LF. It is no part of an
// identifier or of an address, and parts the items of a list. Whatever else Unicode has
// for it is text: an answer has to repeat the identifier as its sender wrote it.
func TestParse_WhiteSpace(t *testing.T) {
	tds := func(local string) xml.Name { return xml.Name{Space: ns.Device, Local: local} }
	for _, tc := range []struct {
		space string // as on the wire
		text  string // what it is when it is text
	}{
		{" ", ""}, {"\t", ""}, {"\n", ""}, {"&#x20;", ""}, {"&#x9;", ""}, {"&#xA;", ""}, {"&#xD;", ""},
		{"&#xD;&#xA;\t ", ""},
		{"&#x85;", "\u0085"}, {"\u0085", "\u0085"}, {"\u00a0", "\u00a0"}, {"\u2003", "\u2003"}, {"\u2028", "\u2028"},
		{"\u3000", "\u3000"},
	} {
		list := func(a, b string) string { return tc.space + a + tc.space + b + tc.space }
		types, scopes := []xml.Name{tds("a"), tds("b")}, []string{"a:a", "a:b"}
		if tc.text != "" {
			types = []xml.Name{{Local: "a" + tc.text + "tds:b" + tc.text}} // of a prefix that is not declared
			scopes = []string{tc.text + "a:a" + tc.text + "a:b" + tc.text}
		}
		for _, part := range []struct {
			name, in string
			want     request
		}{
			{"MessageID", datagram(tc.space+"x"+tc.space, `<d:Probe/>`),
				request{kind: probe, messageID: tc.text + "x" + tc.text}},
			{"Types", datagram("x", `<d:Probe><d:Types>`+list("tds:a", "tds:b")+`</d:Types></d:Probe>`),
				request{kind: probe, messageID: "x", types: types}},
			{"Scopes", datagram("x", `<d:Probe><d:Scopes>`+list("a:a", "a:b")+`</d:Scopes></d:Probe>`),
				request{kind: probe, messageID: "x", scopes: scopes}},
			{"Address", datagram("x", resolveOf(tc.space+"urn:x"+tc.space)),
				request{kind: resolve, messageID: "x", endpoint: tc.text + "urn:x" + tc.text}},
		} {
			t.Run(fmt.Sprintf("%s/%+q", part.name, tc.space), func(t *testing.T) {
				got, ok := parse([]byte(part.in))
				if want := fmt.Sprintf("%+q", part.want); !ok || fmt.Sprintf("%+q", got) != want {
					t.Errorf("parse() = %+q, %t, want %s", got, ok, want)
				}
			})
		}
	}
}

// What is no Probe nor Resolve of 2005, or not well formed, or too much, is
// dropped: ONVIF Core section 7.3.6.
func TestParse_Dropped(t *testing.T) {
	good := datagram("x", `<d:Probe/>`)
	if _, ok := parse([]byte(good)); !ok {
		t.Fatal("the datagram that the others are made from is dropped")
	}
	replaced := func(old, new string) string {
		t.Helper()
		changed := strings.Replace(good, old, new, 1)
		if changed == good {
			t.Fatalf("no %q in %s", old, good)
		}
		return changed
	}
	list := func(element, item string, n int) string {
		return datagram("x", `<d:Probe><d:`+element+`>`+strings.Repeat(item+" ", n)+`</d:`+element+`></d:Probe>`)
	}
	for _, tc := range []struct{ name, in string }{
		{"nothing", ""},
		{"no XML", "\x00\x01\x02"},
		{"text", "hello"},
		{"cut short", good[:len(good)-1]},
		{"cut in the middle", good[:len(good)/2]},
		{"OASIS 1.1", strings.NewReplacer(
			nsDiscovery, "http://docs.oasis-open.org/ws-dd/ns/discovery/2009/01",
			nsAddressing, ns.WSA).Replace(good)},
		{"the body of OASIS 1.1 alone",
			strings.Replace(good, nsDiscovery, "http://docs.oasis-open.org/ws-dd/ns/discovery/2009/01", 1)},
		{"the addressing of 2005", strings.Replace(good, nsAddressing, ns.WSA, 1)},
		{"SOAP 1.1", strings.Replace(good, ns.SOAP, "http://schemas.xmlsoap.org/soap/envelope/", 1)},
		{"no envelope", `<d:Probe xmlns:d="` + nsDiscovery + `"/>`},
		{"another root", strings.ReplaceAll(good, "s:Envelope", "s:Letter")},
		{"no MessageID", replaced("wsa:MessageID>x</wsa:MessageID", "wsa:Action>x</wsa:Action")},
		{"an empty MessageID", datagram(" ", `<d:Probe/>`)},
		{"a MessageID too long", datagram(strings.Repeat("x", 129), `<d:Probe/>`)},
		{"a MessageID too long once escaped", datagram(strings.Repeat("&amp;", 25)+"xxxx", `<d:Probe/>`)},
		{"a MessageID that only the answer escapes", datagram(strings.Repeat(`"`, 26), `<d:Probe/>`)},
		{"a MessageID too long with its tabs", datagram("x"+strings.Repeat("&#x9;", 25)+"xxx", `<d:Probe/>`)},
		{"a MessageID too long with its line feeds", datagram("x"+strings.Repeat("\n", 25)+"xxx", `<d:Probe/>`)},
		{"a MessageID too long with its carriage returns", datagram("x"+strings.Repeat("&#xD;", 25)+"xxx", `<d:Probe/>`)},
		{"the MessageID in a Header of another", strings.ReplaceAll(good, "s:Header", "d:Header")},
		{"the Probe in a Body of another", strings.ReplaceAll(good, "s:Body", "d:Body")},
		{"the Resolve of another", strings.ReplaceAll(datagram("x", resolveOf("urn:x")), "d:Resolve", "wsa:Resolve")},
		// The decoder would make one of what is there twice.
		{"two MessageIDs", datagram("x</wsa:MessageID><wsa:MessageID>x", `<d:Probe/>`)},
		{"two MessageIDs, in as many Headers",
			datagram("x</wsa:MessageID></s:Header><s:Header><wsa:MessageID>x", `<d:Probe/>`)},
		{"two Bodies", datagram("x", `<d:Probe/></s:Body><s:Body><d:Probe/>`)},
		{"two Bodies, one of them empty", datagram("x", `<d:Probe/></s:Body><s:Body>`)},
		{"two Probes", datagram("x", `<d:Probe/><d:Probe/>`)},
		{"two Resolves", datagram("x", resolveOf("urn:x")+resolveOf("urn:x"))},
		{"two Types", datagram("x", `<d:Probe><d:Types xmlns:q="`+nsNetwork+
			`"/><d:Types>q:NetworkVideoTransmitter</d:Types></d:Probe>`)},
		{"two Scopes", datagram("x", `<d:Probe><d:Scopes/><d:Scopes/></d:Probe>`)},
		{"an empty body", datagram("x", "")},
		{"a body of another", datagram("x", `<d:Probed/>`)},
		{"a prefix not declared", datagram("x", `<e:Probe/>`)},
		{"Hello", datagram("x", `<d:Hello/>`)},
		{"Bye", datagram("x", `<d:Bye/>`)},
		{"ProbeMatches", datagram("x", `<d:ProbeMatches/>`)},
		{"ResolveMatches", datagram("x", `<d:ResolveMatches/>`)},
		{"a Probe deeper", datagram("x", `<d:Hello><d:Probe/></d:Hello>`)},
		{"both", datagram("x", `<d:Probe/>`+resolveOf("urn:x"))},
		{"too many types", list("Types", "tds:Device", 33)},
		{"too many scopes", list("Scopes", "onvif://www.onvif.org", 33)},
		{"a DTD", `<!DOCTYPE e [<!ENTITY a "b">]>` + good},
		{"an entity of its own", datagram("&a;", `<d:Probe/>`)},
		{"another encoding", `<?xml version="1.0" encoding="UTF-16"?>` + good},
		{"text before the envelope", "x" + good},
		{"text after the envelope", good + "x"},
		{"a space that is not of XML before the envelope", "\u00a0" + good},
		{"a space that is not of XML after the envelope", good + "\u0085"},
		{"a second envelope", good + good},
		{"a comment after the envelope", good + "<!-- -->"},
		{"a zero after the envelope", good + "\x00"},
		{"something never closed after the envelope", good + "<a>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, ok := parse([]byte(tc.in)); ok {
				t.Fatalf("parse() = %+v, want it dropped", got)
			}
		})
	}
}

// longestIDs are the longest identifiers of a request, as they come: each takes 128
// bytes in an answer, which writes a quote as &#34; and a line feed as &#xA;.
var longestIDs = []string{
	strings.Repeat("x", 128),
	strings.Repeat("&amp;", 25) + "xxx",
	strings.Repeat(`"`, 25) + "xxx",
	"x" + strings.Repeat("&#x9;", 25) + "xx",
	"x" + strings.Repeat("&#xA;", 25) + "xx",
	"x" + strings.Repeat("\n", 25) + "xx",
	"x" + strings.Repeat("&#xD;", 25) + "xx",
}

// The limits themselves are accepted.
func TestParse_Limits(t *testing.T) {
	types, scopes := strings.Repeat("tds:Device ", 32), strings.Repeat("a:b ", 32)
	read := strings.NewReplacer("&amp;", "&", "&#x9;", "\t", "&#xA;", "\n", "&#xD;", "\r")
	for _, id := range longestIDs {
		got, ok := parse([]byte(datagram(id, fmt.Sprintf(
			`<d:Probe><d:Types>%s</d:Types><d:Scopes>%s</d:Scopes></d:Probe>`, types, scopes))))
		if !ok || got.messageID != read.Replace(id) || len(got.types) != 32 || len(got.scopes) != 32 {
			t.Errorf("parse() = %+v, %t, for the identifier %s", got, ok, id)
		}
	}
}

// The identifiers of requests are kept, and not the white space that came around
// them, which a client could make a thousand times as large.
func TestParse_KeepsLittle(t *testing.T) {
	const n = 100
	padded := []byte(datagram(strings.Repeat(" ", 60000)+"x", `<d:Probe/>`))
	kept := make([]string, 0, n)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for range n {
		q, ok := parse(padded)
		if !ok {
			t.Fatal("the request is dropped")
		}
		kept = append(kept, q.messageID)
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	if grown := int64(after.HeapAlloc) - int64(before.HeapAlloc); grown > n*60000/10 {
		t.Errorf("%d identifiers keep %d bytes", len(kept), grown)
	}
	runtime.KeepAlive(kept)
}

// What nests as deep as a datagram allows is read, or skipped, without recursion.
func TestParse_Deep(t *testing.T) {
	const depth = maxDatagram / len("<a></a>") * 9 / 10
	nested := strings.Repeat("<a>", depth) + strings.Repeat("</a>", depth)
	for _, body := range []string{nested + `<d:Probe/>`, `<d:Probe>` + nested + `</d:Probe>`} {
		if _, ok := parse([]byte(datagram("x", body))); !ok {
			t.Error("a Probe beside elements it knows nothing of is dropped")
		}
	}
	if _, ok := parse([]byte(strings.Repeat("<a>", maxDatagram/len("<a>")))); ok {
		t.Error("elements never closed are accepted")
	}
}

const (
	cameraID uuid.UUID = "0f0e0d0c-0b0a-4908-8706-3f12abcdef01"
	answerID uuid.UUID = "6ba7b810-9dad-41d1-80b4-00c04fd430c8"
)

// Every message, to the byte: the order of what is in it, and the namespaces.
func TestCompose(t *testing.T) {
	c := &camera{id: cameraID, xaddr: "http://192.0.2.7:8081/onvif/device_service", version: 3,
		scopes: []string{"onvif://www.onvif.org/name/a", "onvif://www.onvif.org/q?a=1&b=<2>"}}
	const (
		head = `<?xml version="1.0" encoding="UTF-8"?>` + "\n" +
			`<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" ` +
			`xmlns:wsa="http://schemas.xmlsoap.org/ws/2004/08/addressing" ` +
			`xmlns:d="http://schemas.xmlsoap.org/ws/2005/04/discovery" ` +
			`xmlns:dn="http://www.onvif.org/ver10/network/wsdl" ` +
			`xmlns:tds="http://www.onvif.org/ver10/device/wsdl"><s:Header>` +
			`<wsa:Action>http://schemas.xmlsoap.org/ws/2005/04/discovery/%s</wsa:Action>` +
			`<wsa:MessageID>urn:uuid:6ba7b810-9dad-41d1-80b4-00c04fd430c8</wsa:MessageID>`
		toAll       = `<wsa:To>urn:schemas-xmlsoap-org:ws:2005:04:discovery</wsa:To>`
		toRequester = `<wsa:RelatesTo>&lt;x&gt;</wsa:RelatesTo>` +
			`<wsa:To>http://schemas.xmlsoap.org/ws/2004/08/addressing/role/anonymous</wsa:To>`
		body = `<d:AppSequence InstanceId="1700000000" MessageNumber="42"></d:AppSequence></s:Header><s:Body>`
		end  = `<wsa:EndpointReference><wsa:Address>urn:uuid:0f0e0d0c-0b0a-4908-8706-3f12abcdef01` +
			`</wsa:Address></wsa:EndpointReference>`
		service = end + `<d:Types>dn:NetworkVideoTransmitter tds:Device</d:Types>` +
			`<d:Scopes>onvif://www.onvif.org/name/a onvif://www.onvif.org/q?a=1&amp;b=&lt;2&gt;</d:Scopes>` +
			`<d:XAddrs>http://192.0.2.7:8081/onvif/device_service</d:XAddrs>` +
			`<d:MetadataVersion>3</d:MetadataVersion>`
		foot = `</s:Body></s:Envelope>`
	)
	for k, want := range map[kind]string{
		hello:        toAll + body + `<d:Hello>` + service + `</d:Hello>`,
		bye:          toAll + body + `<d:Bye>` + end + `</d:Bye>`,
		probeMatches: toRequester + body + `<d:ProbeMatches><d:ProbeMatch>` + service + `</d:ProbeMatch></d:ProbeMatches>`,
		resolveMatches: toRequester + body +
			`<d:ResolveMatches><d:ResolveMatch>` + service + `</d:ResolveMatch></d:ResolveMatches>`,
	} {
		t.Run(string(k), func(t *testing.T) {
			relatesTo := ""
			if k == probeMatches || k == resolveMatches {
				relatesTo = "<x>"
			}
			got, err := compose(k, c, relatesTo, answerID, sequence{InstanceID: 1700000000, MessageNumber: 42})
			if err != nil {
				t.Fatal(err)
			}
			if want := fmt.Sprintf(head, k) + want + foot; string(got) != want {
				t.Fatalf("compose() =\n%s\nwant\n%s", got, want)
			}
		})
	}
}

// changing is a camera whose scopes and address change while it is read, its metadata
// version with them, after that many readings.
type changing struct {
	*camera
	after, readings int
}

func (c *changing) read() {
	if c.readings++; c.readings == c.after {
		c.set(func(c *camera) {
			c.version, c.scopes, c.xaddr = 2, []string{"onvif://www.onvif.org/name/2"}, "http://192.0.2.2/"
		})
	}
}

func (c *changing) ScopeURIs() []string     { defer c.read(); return c.camera.ScopeURIs() }
func (c *changing) XAddr() string           { defer c.read(); return c.camera.XAddr() }
func (c *changing) MetadataVersion() uint32 { defer c.read(); return c.camera.MetadataVersion() }

// A message never says a newer version than what it tells: a client that goes by the
// version would keep the old scopes, or the old address, for good.
func TestCompose_ChangeMeanwhile(t *testing.T) {
	for after := 1; after <= 2; after++ {
		c := &changing{after: after, camera: &camera{id: cameraID, xaddr: "http://192.0.2.1/", version: 1,
			scopes: []string{"onvif://www.onvif.org/name/1"}}}
		data, err := compose(hello, c, "", answerID, sequence{InstanceID: 1, MessageNumber: 1})
		if err != nil {
			t.Fatal(err)
		}
		m := read(t, []packet{{data: string(data)}})[0]
		old := m.scopes == "onvif://www.onvif.org/name/1" || m.xaddr == "http://192.0.2.1/"
		if m.version == 2 && old {
			t.Errorf("a change after %d readings: version %d, scopes %s, address %s", after, m.version, m.scopes, m.xaddr)
		}
	}
}

// The answers of 32 cameras wait together in the socket of a client that does not
// read yet. That of Linux keeps 92 datagrams of 1400 bytes, and fewer of more.
func TestCompose_Size(t *testing.T) {
	// The longest name and address that a camera takes, and its scopes at the start.
	c := &camera{
		id:      cameraID,
		xaddr:   "http://[2001:0db8:ffff:ffff:ffff:ffff:ffff:ffff]:65535/onvif/device_service",
		version: 1<<32 - 1,
		scopes: []string{
			"onvif://www.onvif.org/Profile/Streaming",
			"onvif://www.onvif.org/hardware/cams-mock",
			"onvif://www.onvif.org/name/" + strings.Repeat("n", 63),
			"onvif://www.onvif.org/type/video_encoder",
		},
	}
	for _, k := range []kind{probeMatches, resolveMatches} {
		got, err := compose(k, c, probeID, answerID, sequence{InstanceID: 1<<32 - 1, MessageNumber: 1<<32 - 1})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: %d bytes", k, len(got))
		if len(got) == 0 || len(got) >= maxAnswerSize {
			t.Errorf("%s takes %d bytes, want fewer than %d", k, len(got), maxAnswerSize)
		}
		// A client chooses its identifier, and the answer repeats it.
		for _, id := range longestIDs {
			q, ok := parse([]byte(datagram(id, `<d:Probe/>`)))
			if !ok {
				t.Fatalf("the identifier %s is dropped", id)
			}
			got, err := compose(k, c, q.messageID, answerID, sequence{InstanceID: 1<<32 - 1, MessageNumber: 1<<32 - 1})
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("%s: %d bytes, to %s", k, len(got), id)
			if len(got) >= 1500 {
				t.Errorf("%s takes %d bytes to answer %s, want fewer than 1500", k, len(got), id)
			}
		}
	}
}

// Whatever comes, parse does not panic. It accepts nothing but a Probe or a Resolve
// within the limits, whose answers can be read, and tell which request they are to.
func FuzzParse(f *testing.F) {
	for _, seed := range []string{
		"", "x", "\ufeff", goWSDProbe, indentedProbe,
		datagram("x", resolveOf(cameraID.URN())),
		datagram("&lt;&#13;&amp;&#x10FFFF;", `<d:Probe><d:Types>tds:Device q:x</d:Types></d:Probe>`),
		datagram("x", `<d:Probe><d:Scopes MatchBy="`+nsDiscovery+`/strcmp0">a:b a:%</d:Scopes></d:Probe>`),
		datagram("x", `<d:Hello/>`), datagram("x", `<d:Probe/><d:Resolve/>`),
		datagram("x", `<d:Probe/></s:Body><s:Body><d:Probe/>`), datagram(longestIDs[1], `<d:Probe/>`),
		`<!DOCTYPE a>` + goWSDProbe, goWSDProbe + "<!-- -->",
	} {
		f.Add([]byte(seed))
	}
	c := &camera{id: cameraID, xaddr: "http://192.0.2.7:8081/onvif/device_service", version: 1,
		scopes: []string{"a:b", "onvif://www.onvif.org/name/a"}}
	f.Fuzz(func(t *testing.T, data []byte) {
		q, ok := parse(data)
		if !ok {
			return
		}
		bodies := inBody(data)
		requests := slices.DeleteFunc(slices.Clone(bodies), func(n xml.Name) bool {
			return n != xml.Name{Space: nsDiscovery, Local: "Probe"} && n != xml.Name{Space: nsDiscovery, Local: "Resolve"}
		})
		if len(requests) != 1 || requests[0].Local != string(q.kind) {
			t.Errorf("a %q is found in a body of %q", q.kind, bodies)
		}
		if q.kind != probe && q.kind != resolve || q.messageID == "" || len(q.types) > 32 || len(q.scopes) > 32 {
			t.Errorf("%+q is accepted", q)
		}
		q.matching([]Target{c}, make([]scopeList, 1))
		for _, k := range []kind{probeMatches, resolveMatches} {
			answer, err := compose(k, c, q.messageID, answerID, sequence{InstanceID: 1, MessageNumber: 2})
			if err != nil {
				t.Fatal(err)
			}
			if m := read(t, []packet{{data: string(answer)}})[0]; m.kind != k || m.relatesTo != q.messageID ||
				m.camera != cameraID.URN() {
				t.Errorf("the answer to %q is %+v", q.messageID, m)
			}
			_, id, _ := strings.Cut(string(answer), "<wsa:RelatesTo>")
			if id, _, _ = strings.Cut(id, "</wsa:RelatesTo>"); id == "" || len(id) > 128 {
				t.Errorf("the answer repeats the identifier as %d bytes: %s", len(id), id)
			}
		}
	})
}

// inBody lists the elements in the Body of a datagram, found by another way than
// parse.
func inBody(data []byte) []xml.Name {
	soap := func(local string) xml.Name { return xml.Name{Space: ns.SOAP, Local: local} }
	var path, found []xml.Name
	d := xml.NewDecoder(bytes.NewReader(data))
	for {
		token, err := d.Token()
		if err != nil {
			return found
		}
		switch e := token.(type) {
		case xml.StartElement:
			if slices.Equal(path, []xml.Name{soap("Envelope"), soap("Body")}) {
				found = append(found, e.Name)
			}
			path = append(path, e.Name)
		case xml.EndElement:
			path = path[:len(path)-1]
		}
	}
}
