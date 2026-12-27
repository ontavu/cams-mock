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

package filter_test

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/beevik/etree"
	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/service/filter"
	"github.com/ontavu/cams-mock/internal/service/servicetest"
	"github.com/ontavu/cams-mock/internal/soap"
)

// The dialects that ONVIF Core sections 9.6.3 and 9.4.4 have.
const (
	concreteSet = "http://www.onvif.org/ver10/tev/topicExpression/ConcreteSet"
	itemFilter  = "http://www.onvif.org/ver10/tev/messageContentFilter/ItemFilter"
)

// element gives the one of that local name in a document.
func element(t testing.TB, document, name string) *etree.Element {
	t.Helper()
	doc := etree.NewDocument()
	if err := doc.ReadFromString(document); err != nil {
		t.Fatalf("%v: %s", err, document)
	}
	found := doc.FindElement("//" + name)
	if found == nil {
		t.Fatalf("no %s in %s", name, document)
	}
	return found
}

// around puts the inside of a filter in a request that declares what a client may.
func around(inside string) string {
	return `<e:Envelope xmlns:e="http://www.w3.org/2003/05/soap-envelope" xmlns="urn:default" xmlns:n="http://docs.oasis-open.org/wsn/b-2"
		xmlns:v="http://www.onvif.org/ver10/events/wsdl" xmlns:tns1="http://www.onvif.org/ver10/topics" xmlns:far="urn:far" xmlns:near="urn:of the envelope">
	<e:Body xmlns:near="urn:of the body"><v:CreatePullPointSubscription>
	<v:Filter xmlns:near="urn:of the filter" xmlns:gone="urn:gone">` + inside + `</v:Filter>
	</v:CreatePullPointSubscription></e:Body></e:Envelope>`
}

func TestRead(t *testing.T) {
	topic := func(text string, prefixes map[string]string) camera.FilterSpec {
		return camera.FilterSpec{Topics: []camera.Expression{{Dialect: "d", Text: text, Prefixes: prefixes}}}
	}
	for name, test := range map[string]struct {
		inside string
		want   camera.FilterSpec
	}{
		"nothing":            {"", camera.FilterSpec{}},
		"space and comments": {" \n\t<!-- none --><?none?>", camera.FilterSpec{}},
		"both, in both namespaces, in order": {
			`<n:MessageContent Dialect="` + itemFilter + `">boolean(//far:SimpleItem[@Name="a"])</n:MessageContent>
			<n:TopicExpression Dialect="` + concreteSet + `">tns1:VideoSource//.</n:TopicExpression>
			<v:MessageContent Dialect="i">second</v:MessageContent>
			<n:TopicExpression>tns1:Device</n:TopicExpression>`,
			camera.FilterSpec{
				Topics: []camera.Expression{
					{Dialect: concreteSet, Text: "tns1:VideoSource//.", Prefixes: map[string]string{"tns1": ns.Topics}},
					{Text: "tns1:Device", Prefixes: map[string]string{"tns1": ns.Topics}},
				},
				Contents: []camera.Expression{
					{Dialect: itemFilter, Text: `boolean(//far:SimpleItem[@Name="a"])`, Prefixes: map[string]string{"far": "urn:far"}},
					{Dialect: "i", Text: "second"},
				},
			},
		},
		"white space around": {
			"<n:TopicExpression Dialect=\" \n d\t\">\r\n\t tns1:a b \n</n:TopicExpression>",
			topic("tns1:a b", map[string]string{"tns1": ns.Topics}),
		},
		"what is white space elsewhere, and not in XML": {
			`<n:TopicExpression Dialect="&#xA0;d&#x85;">&#xA0;a&#x85;</n:TopicExpression>`,
			camera.FilterSpec{Topics: []camera.Expression{{Dialect: "\u00a0d\u0085", Text: "\u00a0a\u0085"}}},
		},
		"no text": {`<n:TopicExpression Dialect="d"/>`, topic("", nil)},
		"a Dialect in another case is none": {
			`<n:TopicExpression Dialect="d" dialect="x" DIALECT="y">a</n:TopicExpression>`, topic("a", nil),
		},
		"a Dialect of another namespace is none": {
			`<n:TopicExpression Dialect="d" far:Dialect="x">a</n:TopicExpression>`, topic("a", nil),
		},
		"text in pieces": {
			`<n:TopicExpression Dialect="d">tns1:<!-- a -->Ru<![CDATA[le]]><?b?>/x</n:TopicExpression>`,
			topic("tns1:Rule/x", map[string]string{"tns1": ns.Topics}),
		},

		// The nearest declaration is the one in force.
		"of the filter, over the body and the envelope": {
			`<n:TopicExpression Dialect="d">near:a</n:TopicExpression>`,
			topic("near:a", map[string]string{"near": "urn:of the filter"}),
		},
		"of its own, over all": {
			`<n:TopicExpression Dialect="d" xmlns:near="urn:own">near:a</n:TopicExpression>`,
			topic("near:a", map[string]string{"near": "urn:own"}),
		},
		"not those of the one before": {
			`<n:MessageContent xmlns:near="urn:own" xmlns:other="urn:own"/><n:TopicExpression Dialect="d">near:a|other:b</n:TopicExpression>`,
			camera.FilterSpec{
				Topics:   []camera.Expression{{Dialect: "d", Text: "near:a|other:b", Prefixes: map[string]string{"near": "urn:of the filter"}}},
				Contents: []camera.Expression{{}},
			},
		},
		"its own name goes by its own declarations": {
			`<w:TopicExpression xmlns:w="http://docs.oasis-open.org/wsn/b-2" Dialect="d">a</w:TopicExpression>`, topic("a", nil),
		},
		"its own name goes by the default": {
			`<TopicExpression xmlns="http://docs.oasis-open.org/wsn/b-2" Dialect="d">a:b</TopicExpression>`, topic("a:b", nil),
		},

		// Only what the text uses.
		"declared nowhere":    {`<n:TopicExpression Dialect="d">nowhere:a|far:b</n:TopicExpression>`, topic("nowhere:a|far:b", map[string]string{"far": "urn:far"})},
		"declared as nothing": {`<n:TopicExpression Dialect="d" xmlns:gone="">gone:a</n:TopicExpression>`, topic("gone:a", nil)},
		"reserved": {
			`<n:TopicExpression Dialect="d" xmlns:xml="urn:x" xmlns:xmlns="urn:x">xml:a|xmlns:b</n:TopicExpression>`,
			topic("xml:a|xmlns:b", nil),
		},
		"several, next to all that ends a name": {
			`<n:TopicExpression Dialect="d" xmlns:a="A" xmlns:b="B" xmlns:c="C" xmlns:_d.1-é="D" xmlns:e2="E">a:x/b:y|(c:z)[@_d.1-é:t=1-e2:*]</n:TopicExpression>`,
			topic("a:x/b:y|(c:z)[@_d.1-é:t=1-e2:*]", map[string]string{"a": "A", "b": "B", "c": "C", "_d.1-é": "D", "e2": "E"}),
		},
		"names with a mark and a middle dot": {
			"<n:TopicExpression Dialect=\"d\" xmlns:e\u0301t=\"A\" xmlns:t=\"B\" xmlns:a·b=\"C\" xmlns:b=\"D\">e\u0301t:x/a·b:y</n:TopicExpression>",
			topic("e\u0301t:x/a·b:y", map[string]string{"e\u0301t": "A", "a·b": "C"}),
		},
		"a part of a longer name is none": {
			`<n:TopicExpression Dialect="d" xmlns:a="A" xmlns:b="B">x-a:y/xb:y/a-x:y/a/b</n:TopicExpression>`, topic("x-a:y/xb:y/a-x:y/a/b", nil),
		},
		"an axis of XPath is none": {
			`<n:TopicExpression Dialect="d" xmlns:child="A" xmlns:self="B" xmlns:c="C">child::c:x/self::*</n:TopicExpression>`,
			topic("child::c:x/self::*", map[string]string{"c": "C"}),
		},
		"colons alone": {`<n:TopicExpression Dialect="d">: :: ::: a::::</n:TopicExpression>`, topic(": :: ::: a::::", nil)},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := filter.Read(element(t, around(test.inside), "Filter"))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Errorf("read  %+v\nwant  %+v", got, test.want)
			}
		})
	}
}

func TestReadNone(t *testing.T) {
	if got, err := filter.Read(nil); err != nil || !reflect.DeepEqual(got, camera.FilterSpec{}) {
		t.Errorf("Read(nil) = %+v, %v", got, err)
	}
}

// The client of gSOAP declares every namespace it knows, more than the model takes
// for one expression.
func TestReadKeepsWhatIsUsedAmongMany(t *testing.T) {
	var declarations strings.Builder
	for i := range 60 {
		fmt.Fprintf(&declarations, ` xmlns:ns%d="urn:%d"`, i, i)
	}
	spec, err := filter.Read(element(t, `<Envelope`+declarations.String()+`><n:Filter xmlns:n="`+ns.WSNT+
		`"><n:TopicExpression>ns7:a/ns42:b</n:TopicExpression></n:Filter></Envelope>`, "Filter"))
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"ns7": "urn:7", "ns42": "urn:42"}; !reflect.DeepEqual(spec.Topics[0].Prefixes, want) {
		t.Errorf("the prefixes are %v, want %v", spec.Topics[0].Prefixes, want)
	}
}

// What cannot be honoured is refused, and said by its name.
func TestReadRefuses(t *testing.T) {
	const good = `<n:TopicExpression Dialect="d">tns1:a</n:TopicExpression>`
	// named is an element whose name has that many bytes, with its namespace.
	named := func(size int) (string, xml.Name) {
		name := xml.Name{Space: "urn:" + strings.Repeat("n", 100), Local: strings.Repeat("a", size-104)}
		return `<` + name.Local + ` xmlns="` + name.Space + `"/>`, name
	}
	longest, itsName := named(256)
	tooLong, _ := named(257)
	// They are bytes, and not characters: a letter of this alphabet is two of them.
	greek := func(size int) (string, xml.Name) {
		name := xml.Name{Local: strings.Repeat("λ", size/2)}
		return `<` + name.Local + ` xmlns=""/>`, name
	}
	longestGreek, itsGreekName := greek(256)
	tooLongGreek, _ := greek(258)
	for name, test := range map[string]struct {
		inside string
		want   xml.Name
		says   []string
	}{
		"an expression of WS-BaseNotification that is not offered": {
			good + `<n:ProducerProperties Dialect="d">a</n:ProducerProperties>`,
			xml.Name{Space: ns.WSNT, Local: "ProducerProperties"}, []string{`"ProducerProperties"`, ns.WSNT}},
		"a topic of another namespace": {`<v:TopicExpression>tns1:a</v:TopicExpression>`,
			xml.Name{Space: ns.Event, Local: "TopicExpression"}, []string{`"TopicExpression"`, ns.Event}},
		"a topic of the default": {`<TopicExpression>tns1:a</TopicExpression>`,
			xml.Name{Space: "urn:default", Local: "TopicExpression"}, []string{`"TopicExpression"`, "urn:default"}},
		"a topic of none": {`<x:TopicExpression>tns1:a</x:TopicExpression>`,
			xml.Name{Local: "TopicExpression"}, []string{`"TopicExpression"`, `""`}},
		"a content of another namespace": {`<far:MessageContent>a</far:MessageContent>`,
			xml.Name{Space: "urn:far", Local: "MessageContent"}, []string{`"MessageContent"`, "urn:far"}},
		"the longest name":      {longest, itsName, []string{`"aaaa`}},
		"a name that is longer": {tooLong, xml.Name{}, []string{`"aaaa`}},
		"the longest in Greek":  {longestGreek, itsGreekName, []string{`"λλλλ`}},
		"one letter more":       {tooLongGreek, xml.Name{}, []string{`"λλλλ`}},
		// What has a colon in its local part, or a digit first, is the name of nothing: it
		// cannot be said as a QName.
		"a prefix alone":            {`<far:/>`, xml.Name{}, []string{`"far:"`}},
		"a name without its prefix": {`<:a/>`, xml.Name{}, []string{`":a"`}},
		"a digit after the prefix":  {`<far:0a/>`, xml.Name{}, []string{`"0a"`, "urn:far"}},
		"a colon in an expression": {`<n:TopicExpression>tns1:a<far:/></n:TopicExpression>`,
			xml.Name{}, []string{`"far:"`, "TopicExpression"}},
		"a name of 200 KB":          {`<` + strings.Repeat("a", 200<<10) + `/>`, xml.Name{}, []string{`"aaaa`}},
		"a namespace of 200 KB":     {`<a xmlns="` + strings.Repeat("n", 200<<10) + `"/>`, xml.Name{}, []string{`"a"`, `"nnnn`}},
		"text before an expression": {`tns1:b` + good, xml.Name{Space: ns.Event, Local: "Filter"}, []string{"text"}},
		"text beside an expression": {good + `tns1:b`, xml.Name{Space: ns.Event, Local: "Filter"}, []string{"text"}},
		"an element in an expression": {`<n:TopicExpression>tns1:a<b/>/c</n:TopicExpression>`,
			xml.Name{Space: "urn:default", Local: "b"}, []string{`"b"`, "TopicExpression"}},
		"one that the expression declares": {`<n:MessageContent xmlns:near="urn:expression"><near:b/></n:MessageContent>`,
			xml.Name{Space: "urn:expression", Local: "b"}, []string{`"b"`, "MessageContent"}},
		"one that declares itself": {`<n:MessageContent xmlns:near="urn:expression"><near:b xmlns:near="urn:own"/></n:MessageContent>`,
			xml.Name{Space: "urn:own", Local: "b"}, []string{`"b"`, "MessageContent"}},
		"one of 200 KB in an expression": {`<n:TopicExpression><` + strings.Repeat("a", 200<<10) + `/></n:TopicExpression>`,
			xml.Name{}, []string{`"aaaa`, "TopicExpression"}},
	} {
		t.Run(name, func(t *testing.T) {
			spec, err := filter.Read(element(t, around(test.inside), "Filter"))
			var unknown *filter.Unknown
			var fault *soap.Fault
			if !errors.As(err, &unknown) || !errors.As(err, &fault) {
				t.Fatalf("read %+v, %v, want an Unknown and a fault", spec, err)
			}
			if !reflect.DeepEqual(spec, camera.FilterSpec{}) {
				t.Errorf("read %+v beside the fault", spec)
			}
			if unknown.Name != test.want {
				t.Errorf("the name is %.300v, want %v", unknown.Name, test.want)
			}
			if fault != unknown.Fault || err.Error() != fault.Error() {
				t.Errorf("the error is %v, and its fault %v", err, fault)
			}
			if fault.Receiver || !slices.Equal(fault.Subcodes, []string{"ter:InvalidArgVal"}) {
				t.Errorf("the fault is %v", fault)
			}
			for _, want := range test.says {
				if !strings.Contains(fault.Reason, want) {
					t.Errorf("the reason has no %s: %s", want, fault.Reason)
				}
			}
			if len(fault.Reason) > 500 {
				t.Errorf("the reason has %d bytes", len(fault.Reason))
			}
		})
	}
}

// What Read gives is kept for as long as a subscription is, and keeps nothing else of the
// request, as the white space that was around a text.
func TestReadHoldsNothingOfTheRequest(t *testing.T) {
	const size, times = 128 << 10, 8
	inUse := func() uint64 {
		var stats runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&stats)
		return stats.HeapAlloc
	}
	before := inUse()
	var kept []camera.FilterSpec
	for range times {
		space := strings.Repeat(" ", size)
		spec, err := filter.Read(element(t, around(
			`<n:TopicExpression Dialect="d`+space+`">tns1:a`+space+`</n:TopicExpression>`), "Filter"))
		if err != nil {
			t.Fatal(err)
		}
		kept = append(kept, spec)
	}
	if after := inUse(); after > before+times*size/2 { // of the two that each came with
		t.Errorf("%d filters of ten bytes hold %d bytes", times, after-before)
	}
	runtime.KeepAlive(kept)
}

// The name of what is refused is kept by who asks for the error, and alone: the prefix that
// it came with may be as long as a request.
func TestUnknownHoldsNothingOfTheRequest(t *testing.T) {
	const size, times = 128 << 10, 8
	inUse := func() uint64 {
		var stats runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&stats)
		return stats.HeapAlloc
	}
	before := inUse()
	var kept []xml.Name
	for range times {
		prefix := strings.Repeat("p", size)
		for _, inside := range []string{"%s", "<n:TopicExpression>%s</n:TopicExpression>"} {
			_, err := filter.Read(element(t, around(fmt.Sprintf(inside, `<`+prefix+`:a xmlns:`+prefix+`="urn:p"/>`)), "Filter"))
			var unknown *filter.Unknown
			if !errors.As(err, &unknown) || unknown.Name != (xml.Name{Space: "urn:p", Local: "a"}) {
				t.Fatalf("the error is %.300v", err)
			}
			kept = append(kept, unknown.Name)
		}
	}
	if after := inUse(); after > before+times*size/2 {
		t.Errorf("%d names of six bytes hold %d bytes", len(kept), after-before)
	}
	runtime.KeepAlive(kept)
}

type wrapped struct {
	XMLName xml.Name   `xml:"tt:Events"`
	Outer   []xml.Attr `xml:",any,attr"`
	Filter  any        `xml:"tt:Unnamed"`
}

// write puts a filter in an element whose prefixes are those given, beside those of a
// reply, and gives the document.
func write(t testing.TB, name string, spec camera.FilterSpec, prefixes ...xml.Attr) string {
	t.Helper()
	type reply struct {
		XMLName xml.Name   `xml:"s:Envelope"`
		All     []xml.Attr `xml:",any,attr"`
		Events  wrapped
	}
	text, err := xml.Marshal(reply{All: ns.Declarations(), Events: wrapped{Outer: prefixes, Filter: filter.Element(name, spec)}})
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

func TestElement(t *testing.T) {
	spec := camera.FilterSpec{
		Topics: []camera.Expression{
			{Dialect: concreteSet, Text: "tns1:a|b:c", Prefixes: map[string]string{"tns1": ns.Topics, "b": `urn:"<&>`}},
			{Text: "<d> & \"e\"\n"},
		},
		Contents: []camera.Expression{{Dialect: "i", Text: "f"}},
	}
	got := write(t, "tt:Filter", spec)
	const own = ` xmlns="http://docs.oasis-open.org/wsn/b-2"`
	want := `<tt:Filter>` +
		`<TopicExpression` + own + ` xmlns:b="urn:&#34;&lt;&amp;&gt;" xmlns:tns1="` + ns.Topics + `" Dialect="` + concreteSet + `">tns1:a|b:c</TopicExpression>` +
		`<TopicExpression` + own + ` Dialect="">&lt;d&gt; &amp; &#34;e&#34;&#xA;</TopicExpression>` +
		`<MessageContent` + own + ` Dialect="i">f</MessageContent>` +
		`</tt:Filter>`
	if !strings.Contains(got, want) {
		t.Errorf("wrote %s\nwant  %s", got, want)
	}
	if e := element(t, got, "Filter"); e.NamespaceURI() != ns.Schema {
		t.Errorf("the filter is in %q", e.NamespaceURI())
	}
}

func TestElementOfNothing(t *testing.T) {
	for _, spec := range []camera.FilterSpec{{}, {Topics: []camera.Expression{}, Contents: []camera.Expression{}}} {
		if got := filter.Element("tt:Filter", spec); got != nil {
			t.Errorf("Element(%+v) = %+v, want nil", spec, got)
		}
		if got := write(t, "tt:Filter", spec); strings.Contains(got, "Filter") {
			t.Errorf("an empty filter is written: %s", got)
		}
	}
}

// A client is free in its prefixes: they may be ours, for another namespace. They mean
// what it meant, and the elements stay what they are, whatever is declared around.
func TestElementReadsBackTheSame(t *testing.T) {
	for name, prefixes := range map[string]map[string]string{
		"that of the topics":       {"tns1": ns.Topics},
		"ours for another":         {"wsnt": "urn:x", "tt": "urn:y", "tev": "urn:z", "s": "urn:s"},
		"another for ours":         {"mine": ns.WSNT, "tt": ns.WSNT},
		"none":                     nil,
		"those that are around it": {"outer": "urn:not outer"},
	} {
		t.Run(name, func(t *testing.T) {
			var names []string
			for prefix := range prefixes {
				names = append(names, prefix+":a")
			}
			slices.Sort(names)
			text := strings.Join(names, "|") + "|undeclared"
			spec := camera.FilterSpec{
				Topics:   []camera.Expression{{Dialect: concreteSet, Text: text, Prefixes: prefixes}},
				Contents: []camera.Expression{{Dialect: itemFilter, Text: text, Prefixes: prefixes}, {Text: text, Prefixes: prefixes}},
			}
			document := write(t, "tt:Filter", spec, xml.Attr{Name: xml.Name{Local: "xmlns:outer"}, Value: "urn:outer"},
				xml.Attr{Name: xml.Name{Local: "xmlns"}, Value: "urn:default"})
			got, err := filter.Read(element(t, document, "Filter"))
			if err != nil {
				t.Fatalf("%v: %s", err, document)
			}
			if !reflect.DeepEqual(got, spec) {
				t.Errorf("read  %+v\nwant  %+v\nfrom  %s", got, spec, document)
			}
		})
	}
}

// configuration is the reply of a media service, as far as the schema wants it.
type configuration struct {
	XMLName       xml.Name `xml:"trt:GetMetadataConfigurationResponse"`
	Configuration struct {
		Token    string `xml:"token,attr"`
		Name     string `xml:"tt:Name"`
		UseCount int    `xml:"tt:UseCount"`
		Events   struct {
			Filter any
		} `xml:"tt:Events"`
		Multicast struct {
			Type      string `xml:"tt:Address>tt:Type"`
			Port      int    `xml:"tt:Port"`
			TTL       int    `xml:"tt:TTL"`
			AutoStart bool   `xml:"tt:AutoStart"`
		} `xml:"tt:Multicast"`
		SessionTimeout string `xml:"tt:SessionTimeout"`
	} `xml:"trt:Configuration"`
}

// From a request to a reply, through a camera, as the media service has it.
func TestThroughAService(t *testing.T) {
	cam := servicetest.Camera(t)
	server := servicetest.Serve(t, cam, soap.Service{Namespace: ns.Media, Operations: map[string]soap.Operation{
		"SetMetadataConfiguration": {Access: soap.Actuate, Handle: func(_ context.Context, r *soap.Request) (any, error) {
			m := cam.MetadataConfigs()[0]
			var err error
			if m.Filter, err = filter.Read(r.Body.FindElement("Configuration/Events/Filter")); err != nil {
				return nil, err
			}
			return struct {
				XMLName xml.Name `xml:"trt:SetMetadataConfigurationResponse"`
			}{}, cam.SetMetadata(m)
		}},
		"GetMetadataConfiguration": {Access: soap.ReadMedia, Handle: func(context.Context, *soap.Request) (any, error) {
			m := cam.MetadataConfigs()[0]
			var c configuration
			c.Configuration.Token, c.Configuration.Name = m.Token, m.Name
			c.Configuration.Events.Filter = filter.Element("tt:Filter", m.Filter)
			c.Configuration.Multicast.Type, c.Configuration.SessionTimeout = "IPv4", soap.FormatDuration(m.SessionTimeout)
			return c, nil
		}},
	}})
	get := func() string {
		t.Helper()
		return server.Post(t, "viewer", "/onvif/media_service", "<trt:GetMetadataConfiguration/>").Tree()
	}
	set := func(inside string) *servicetest.Reply {
		t.Helper()
		return server.Post(t, "operator", "/onvif/media_service", `<trt:SetMetadataConfiguration xmlns:f="`+ns.WSNT+`" xmlns:wsnt="`+ns.Topics+`">
			<trt:Configuration token="metadata"><tt:Events><tt:Filter>`+inside+`</tt:Filter></tt:Events></trt:Configuration>
			</trt:SetMetadataConfiguration>`)
	}
	tree := func(filter string) string {
		return `trt:GetMetadataConfigurationResponse
  trt:Configuration token="metadata"
    tt:Name "metadata"
    tt:UseCount "0"
    tt:Events
` + filter + `    tt:Multicast
      tt:Address
        tt:Type "IPv4"
      tt:Port "0"
      tt:TTL "0"
      tt:AutoStart "false"
    tt:SessionTimeout "PT1M"
`
	}
	if got, want := get(), tree(""); got != want {
		t.Errorf("without a filter, the tree is\n%swant\n%s", got, want)
	}
	if reply := set(`<f:TopicExpression Dialect="` + concreteSet + `"> wsnt:VideoSource//. </f:TopicExpression>
		<f:MessageContent Dialect="` + itemFilter + `">boolean(//tt:SimpleItem[@Name="a"])</f:MessageContent>`); reply.Status != http.StatusOK {
		t.Fatalf("the filter is refused: %s", reply.Raw)
	}
	want := tree(`      tt:Filter
        wsnt:TopicExpression Dialect="` + concreteSet + `" xmlns:wsnt="` + ns.Topics + `" "wsnt:VideoSource//."
        wsnt:MessageContent Dialect="` + itemFilter + `" xmlns:tt="` + ns.Schema + `" "boolean(//tt:SimpleItem[@Name=\"a\"])"
`)
	if got := get(); got != want {
		t.Errorf("the tree is\n%swant\n%s", got, want)
	}
	// The schema wants a Dialect, which this client did not send.
	if reply := set("<f:TopicExpression>wsnt:Device</f:TopicExpression>"); reply.Status != http.StatusOK {
		t.Fatalf("the filter is refused: %s", reply.Raw)
	}
	want = tree(`      tt:Filter
        wsnt:TopicExpression Dialect="" xmlns:wsnt="` + ns.Topics + `" "wsnt:Device"
`)
	if got := get(); got != want {
		t.Errorf("without a Dialect, the tree is\n%swant\n%s", got, want)
	}
	role, subcodes := set("<f:ProducerProperties/>").Fault()
	if role != "Sender" || !slices.Equal(subcodes, []string{"ter:InvalidArgVal"}) {
		t.Errorf("the fault is %q, %q", role, subcodes)
	}
	if got := get(); got != want {
		t.Errorf("after a filter that is refused, the tree is\n%swant\n%s", got, want)
	}
}

// FuzzRead: no filter does harm, and what one is read as is written, and read again
// the same.
func FuzzRead(f *testing.F) {
	for _, inside := range []string{
		"", "a", "<a/>", `<n:TopicExpression Dialect="` + concreteSet + `">tns1:a/near:b//.|far:c</n:TopicExpression>`,
		`<n:TopicExpression xmlns:n="` + ns.WSNT + `" xmlns:wsnt="urn:x">wsnt:a</n:TopicExpression>`,
		`<TopicExpression xmlns="` + ns.WSNT + `" xmlns:-="urn:x">-:a:b::c:</TopicExpression>`,
		`<v:MessageContent Dialect="` + itemFilter + `">boolean(//far:SimpleItem[@Name="a" and @Value="b:c"])</v:MessageContent>`,
		`<n:TopicExpression xmlns:xml="urn:x" xmlns:xmlns="urn:y" xmlns:gone="">xml:a xmlns:b gone:c</n:TopicExpression>`,
		`<n:TopicExpression>wsnt:0</n:TopicExpression>`,
	} {
		f.Add(inside)
	}
	f.Fuzz(func(t *testing.T, inside string) {
		doc := etree.NewDocument()
		if err := doc.ReadFromString(around(inside)); err != nil {
			return
		}
		e := doc.FindElement("//Filter")
		if e == nil {
			return
		}
		spec, err := filter.Read(e)
		if err != nil {
			var unknown *filter.Unknown
			if !errors.As(err, &unknown) || len(unknown.Name.Space)+len(unknown.Name.Local) > 256 {
				t.Fatalf("the error is %v", err)
			}
			return
		}
		if len(spec.Topics)+len(spec.Contents) == 0 {
			return // which is not written
		}
		// Alone, for a prefix that is declared nowhere to stay so.
		document, err := xml.Marshal(filter.Element("Filter", spec))
		if err != nil {
			t.Fatal(err)
		}
		again, err := filter.Read(element(t, string(document), "Filter"))
		if err != nil || !reflect.DeepEqual(again, spec) {
			t.Errorf("read  %+v\nthen  %+v, %v\nfrom  %s", spec, again, err, document)
		}
	})
}
