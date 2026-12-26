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
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/ns"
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
	reply := l.server.Post(t, "operator", path, set("a", `<tt:Events><tt:Filter><wsnt:ProducerProperties/></tt:Filter></tt:Events>`, "PT0S"))
	if reason := soap.Text(reply.Body, "Reason/Text"); !strings.Contains(reason, `"ProducerProperties"`) {
		t.Errorf("the reason does not say what is refused: %s", reason)
	}
	has(` "é"`, filtered, "true", "PT2M")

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
