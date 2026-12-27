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

package media_test

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/events"
	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/scene"
	"github.com/ontavu/cams-mock/internal/service/media"
	"github.com/ontavu/cams-mock/internal/service/servicetest"
	"github.com/ontavu/cams-mock/internal/soap"
)

func TestSetMetadata(t *testing.T) {
	l := start(t)
	get := element("GetMetadataConfiguration", "ConfigurationToken", "metadata")
	has := func(name, events, analytics, timeout string) {
		t.Helper()
		l.answers(t, get, nest("trt:GetMetadataConfigurationResponse", nest(`trt:Configuration token="metadata"`,
			"tt:Name"+name+"\ntt:UseCount \"3\"\n", events, "tt:Analytics \""+analytics+"\"\n",
			`tt:Multicast
  tt:Address
    tt:Type "IPv4"
    tt:IPv4Address "0.0.0.0"
  tt:Port "0"
  tt:TTL "0"
  tt:AutoStart "false"
tt:SessionTimeout "`+timeout+"\"\n")))
	}
	set := func(name, inside, timeout string) string {
		return `<trt:SetMetadataConfiguration><trt:Configuration token="metadata"><tt:Name>` + name + `</tt:Name>` + inside +
			`<tt:SessionTimeout>` + timeout + `</tt:SessionTimeout></trt:Configuration></trt:SetMetadataConfiguration>`
	}
	has(` "metadata"`, "", "true", "PT1M")

	// All that is there, and prefixes that the client gives a meaning of its own.
	const itemFilter = "http://www.onvif.org/ver10/tev/messageContentFilter/ItemFilter"
	l.accepts(t, set("é", `<tt:Events xmlns:t="`+ns.Topics+`" xmlns:tns1="`+ns.Schema+`" xmlns:unused="urn:unused"><tt:Filter>
		<wsnt:TopicExpression Dialect="`+concreteSet+`">t:VideoSource//.|t:Device/Trigger</wsnt:TopicExpression>
		<wsnt:MessageContent Dialect="`+itemFilter+`">boolean(//tns1:SimpleItem[@Name="a"])</wsnt:MessageContent>
		</tt:Filter></tt:Events><tt:Analytics>true</tt:Analytics>`, "PT2M"))
	want := camera.Metadata{Token: "metadata", Name: "é", Analytics: true, Events: true, SessionTimeout: 2 * time.Minute, Filter: camera.FilterSpec{
		Topics: []camera.Expression{{Dialect: concreteSet, Text: "t:VideoSource//.|t:Device/Trigger", Prefixes: map[string]string{"t": ns.Topics}}},
		Contents: []camera.Expression{{Dialect: itemFilter, Text: `boolean(//tns1:SimpleItem[@Name="a"])`,
			Prefixes: map[string]string{"tns1": ns.Schema}}},
	}}
	if got := l.cam.MetadataConfigs(); !reflect.DeepEqual(got, []camera.Metadata{want}) {
		t.Errorf("the configuration is %+v, want %+v", got, want)
	}
	filtered := `tt:Events
  tt:Filter
    wsnt:TopicExpression Dialect="` + concreteSet + `" xmlns:t="` + ns.Topics + `" "t:VideoSource//.|t:Device/Trigger"
    wsnt:MessageContent Dialect="` + itemFilter + `" xmlns:tns1="` + ns.Schema + `" "boolean(//tns1:SimpleItem[@Name=\"a\"])"
`
	has(` "é"`, filtered, "true", "PT2M")

	for _, inside := range []string{
		"<tt:PTZStatus><tt:Status>true</tt:Status><tt:Position>false</tt:Position></tt:PTZStatus>",
		"<tt:PTZStatus><tt:Status>false</tt:Status><tt:Position>1</tt:Position></tt:PTZStatus>",
		"<tt:PTZStatus><tt:Status>false</tt:Status><tt:Position>false</tt:Position><tt:FieldOfView>true</tt:FieldOfView></tt:PTZStatus>",
		`<tt:Events><tt:Filter><wsnt:ProducerProperties Dialect="a%d">b</wsnt:ProducerProperties></tt:Filter></tt:Events>`,
		"<tt:Events><tt:Filter>" + strings.Repeat(`<wsnt:TopicExpression Dialect="a">b</wsnt:TopicExpression>`, 17) + "</tt:Filter></tt:Events>",
	} {
		l.refuses(t, set("other", inside, "PT3M"), configModify)
	}
	// The client would inflate a stream that is plain.
	compressed := func(attribute string) string {
		return put(t, set("", "", "PT0S"), `token="metadata"`, `token="metadata" `+attribute)
	}
	for _, by := range []string{"GZIP", "EXI", "none", "a%d"} {
		l.refuses(t, compressed(`CompressionType="`+by+`"`), configModify)
	}
	reply := l.server.Post(t, "operator", path, set("a", `<tt:Events><tt:Filter><wsnt:ProducerProperties/></tt:Filter></tt:Events>`, "PT0S"))
	if reason := soap.Text(reply.Body, "Reason/Text"); !strings.Contains(reason, `"ProducerProperties"`) {
		t.Errorf("the reason does not say what is refused: %s", reason)
	}
	has(` "é"`, filtered, "true", "PT2M")

	// Under a prefix, it is another attribute.
	for _, attribute := range []string{`CompressionType=""`, `CompressionType="None"`, `tt:CompressionType="GZIP"`} {
		l.accepts(t, compressed(attribute))
		has("", "", "false", "PT0S")
	}

	// Media 5.23.31: with no filter all the events are wanted, without the element none is.
	l.accepts(t, set("", "<tt:Events/>", "PT0S"))
	has("", "tt:Events\n", "false", "PT0S")
	l.accepts(t, set("", "<tt:Events><tt:Filter/></tt:Events>", "PT0S"))
	has("", "tt:Events\n", "false", "PT0S")
	l.accepts(t, set("", "<tt:Events><tt:Filter><wsnt:TopicExpression>a</wsnt:TopicExpression></tt:Filter></tt:Events>", "PT0S"))
	l.accepts(t, set("", "", "PT0S"))
	has("", "", "false", "PT0S")
	if got, want := l.cam.MetadataConfigs()[0], (camera.Metadata{Token: "metadata"}); !reflect.DeepEqual(got, want) {
		t.Errorf("the configuration is %+v, want %+v", got, want)
	}
}

// A check of the filter that is not given is a mistake of the program, told when it is made
// and not at the first request of a client.
func TestNewWithoutACheckOfTheFilter(t *testing.T) {
	defer func() {
		if got, want := recover(), "media: New with a nil checkFilter"; got != want {
			t.Errorf("New with no check panics with %v, want %q", got, want)
		}
	}()
	media.New(servicetest.Camera(t), &streams{}, nil)
}

// A filter that the stream could not honour is refused, by what the events say of it: here as
// the program is wired.
func TestMetadataFilterIsChecked(t *testing.T) {
	policy, _ := scene.Builtin("steady", nil)
	l := &lab{cam: servicetest.Camera(t), streams: &streams{}}
	broker := events.New(l.cam, policy)
	l.server = servicetest.Serve(t, l.cam, media.New(l.cam, l.streams, func(spec camera.FilterSpec) error {
		_, err := events.ParseFilter(spec, broker.Topics())
		return err
	}))
	set := func(inside string) string {
		return `<trt:SetMetadataConfiguration><trt:Configuration token="metadata"><tt:Name>a</tt:Name>` + inside +
			`<tt:SessionTimeout>PT1M</tt:SessionTimeout></trt:Configuration></trt:SetMetadataConfiguration>`
	}
	filter := func(name, dialect, text string) string {
		return `<tt:Events><tt:Filter><wsnt:` + name + ` Dialect="` + dialect + `">` + text + `</wsnt:` + name + `></tt:Filter></tt:Events>`
	}
	good := filter("TopicExpression", events.DialectConcrete, "tns1:RuleEngine/LineDetector/Crossed")
	l.accepts(t, set(good))
	if got := l.cam.MetadataConfigs()[0].Filter.Topics; len(got) != 1 || got[0].Text != "tns1:RuleEngine/LineDetector/Crossed" {
		t.Errorf("the filter is %+v, want the one that was sent", got)
	}
	for _, bad := range []struct{ filter, says string }{
		{filter("TopicExpression", events.DialectConcrete, "tns1:Device/Trigger/DigitalInput"), `"tns1:Device/Trigger/DigitalInput"`}, // steady has none
		{filter("TopicExpression", "urn:a%d", "tns1:VideoSource/MotionAlarm"), `"urn:a%d"`},
		{filter("MessageContent", events.DialectItemFilter, "boolean(&lt;&amp;"), "message content"},
	} {
		l.refuses(t, set(bad.filter), configModify)
		reply := l.server.Post(t, "operator", path, set(bad.filter))
		if reason := soap.Text(reply.Body, "Reason/Text"); !strings.Contains(reason, bad.says) {
			t.Errorf("the reason does not say %s: %s", bad.says, reason)
		}
	}
	// What is wrong elsewhere is told first, and an empty filter is none.
	l.refuses(t, strings.Replace(set(good), "<tt:Name>a</tt:Name>", "", 1), invalidArgs)
	l.accepts(t, set("<tt:Events><tt:Filter/></tt:Events>"))
	if got := l.cam.MetadataConfigs()[0]; !got.Events || len(got.Filter.Topics) != 0 {
		t.Errorf("the configuration is %+v, want all the events", got)
	}
}

// What a client sets is given back to whoever asks, once for each profile: a request of a
// few KB is not to be answered with many MB. A quotation mark is what grows most, to the
// five bytes of "&#34;".
func TestLargestFilter(t *testing.T) {
	l := start(t)
	for len(l.cam.Profiles()) < camera.MaxProfiles {
		if _, err := l.cam.CreateProfile("a", ""); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range l.cam.Profiles() {
		if err := l.cam.Attach(p.Token, camera.SlotMetadata, "metadata"); err != nil {
			t.Fatal(err)
		}
	}
	const expressions, most = 16, 2 << 20
	largest := 0
	for size := 4 << 10; ; size *= 2 {
		part := strings.Repeat(`"`, size/expressions/2)
		request := `<trt:SetMetadataConfiguration><trt:Configuration token="metadata"><tt:Name/><tt:Events><tt:Filter>` +
			strings.Repeat(`<wsnt:TopicExpression Dialect='`+part+`'>`+part+`</wsnt:TopicExpression>`, expressions) +
			`</tt:Filter></tt:Events><tt:SessionTimeout>PT0S</tt:SessionTimeout></trt:Configuration></trt:SetMetadataConfiguration>`
		if l.server.Post(t, "operator", path, request).Status != http.StatusOK {
			break
		}
		largest = size
		reply := l.server.Post(t, "viewer", path, "<trt:GetProfiles/>")
		if got, want := strings.Count(string(reply.Raw), "&#34;"), size*camera.MaxProfiles; got != want {
			t.Fatalf("the reply has %d quotation marks, want %d", got, want)
		}
		t.Logf("a filter of %d bytes makes a reply of %d", size, len(reply.Raw))
		if len(reply.Raw) > most {
			t.Fatalf("with a filter of %d bytes, GetProfiles is answered %d bytes: want at most %d", size, len(reply.Raw), most)
		}
	}
	if want := 8 << 10; largest != want {
		t.Errorf("the largest filter is of %d bytes, want %d", largest, want)
	}
}
