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

package events_test

import (
	"encoding/xml"
	"testing"
	"time"

	"github.com/ontavu/cams-mock/internal/events"
	"github.com/ontavu/cams-mock/internal/ns"
)

// reply is a root as the services write it, around messages.
type reply struct {
	XMLName  xml.Name   `xml:"tev:PullMessagesResponse"`
	Attrs    []xml.Attr `xml:",any,attr"`
	Messages []any
}

func marshal(t *testing.T, all ...*events.Event) string {
	t.Helper()
	root := reply{Attrs: ns.Declarations()}
	for _, e := range all {
		root.Messages = append(root.Messages, events.Message(e))
	}
	text, err := xml.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

func TestMessage(t *testing.T) {
	at := time.Date(2026, 7, 1, 14, 30, 5, 678_900_000, time.FixedZone("CEST", 2*60*60))
	const topic = `<wsnt:Topic Dialect="http://docs.oasis-open.org/wsn/t-1/TopicExpression/Concrete">`
	for _, tc := range []struct {
		name  string
		event events.Event
		want  string
	}{
		{"a property", events.Event{Topic: "tns1:VideoSource/MotionAlarm", At: at, Operation: "Initialized",
			Source: []events.Item{{Name: "Source", Value: "video"}}, Data: []events.Item{{Name: "State", Value: "true"}}},
			`<wsnt:NotificationMessage>` + topic + `tns1:VideoSource/MotionAlarm</wsnt:Topic><wsnt:Message>` +
				`<tt:Message UtcTime="2026-07-01T12:30:05.678Z" PropertyOperation="Initialized">` +
				`<tt:Source><tt:SimpleItem Name="Source" Value="video"></tt:SimpleItem></tt:Source>` +
				`<tt:Data><tt:SimpleItem Name="State" Value="true"></tt:SimpleItem></tt:Data>` +
				`</tt:Message></wsnt:Message></wsnt:NotificationMessage>`},
		// No operation when it is no property, and an empty value is written.
		{"no property", events.Event{Topic: "tns1:RuleEngine/LineDetector/Crossed", At: at.Truncate(time.Second),
			Source: []events.Item{{Name: "VideoAnalyticsConfigurationToken"}, {Name: "Rule", Value: `<"line">`}},
			Data:   []events.Item{{Name: "ObjectId", Value: "15"}}},
			`<wsnt:NotificationMessage>` + topic + `tns1:RuleEngine/LineDetector/Crossed</wsnt:Topic><wsnt:Message>` +
				`<tt:Message UtcTime="2026-07-01T12:30:05.000Z">` +
				`<tt:Source><tt:SimpleItem Name="VideoAnalyticsConfigurationToken" Value=""></tt:SimpleItem>` +
				`<tt:SimpleItem Name="Rule" Value="&lt;&#34;line&#34;&gt;"></tt:SimpleItem></tt:Source>` +
				`<tt:Data><tt:SimpleItem Name="ObjectId" Value="15"></tt:SimpleItem></tt:Data>` +
				`</tt:Message></wsnt:Message></wsnt:NotificationMessage>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := xml.Marshal(events.Message(&tc.event))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Errorf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}

// Within the declarations of ns, every name is in its namespace, as a client that
// looks at namespaces and not at prefixes reads it.
func TestMessage_Namespaces(t *testing.T) {
	text := marshal(t, crossing("1", "2"), crossing("3", "4"))
	type item struct {
		Name  string `xml:"Name,attr"`
		Value string `xml:"Value,attr"`
	}
	var got struct {
		Messages []struct {
			Topic struct {
				Dialect string `xml:"Dialect,attr"`
				Text    string `xml:",chardata"`
			} `xml:"http://docs.oasis-open.org/wsn/b-2 Topic"`
			Message struct {
				Message struct {
					Source struct {
						Items []item `xml:"http://www.onvif.org/ver10/schema SimpleItem"`
					} `xml:"http://www.onvif.org/ver10/schema Source"`
					Data struct {
						Items []item `xml:"http://www.onvif.org/ver10/schema SimpleItem"`
					} `xml:"http://www.onvif.org/ver10/schema Data"`
				} `xml:"http://www.onvif.org/ver10/schema Message"`
			} `xml:"http://docs.oasis-open.org/wsn/b-2 Message"`
		} `xml:"http://docs.oasis-open.org/wsn/b-2 NotificationMessage"`
	}
	if err := xml.Unmarshal([]byte(text), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Messages) != 2 {
		t.Fatalf("%d messages, want 2, in %s", len(got.Messages), text)
	}
	m := got.Messages[1]
	if m.Topic.Dialect != concrete || m.Topic.Text != "tns1:RuleEngine/LineDetector/Crossed" {
		t.Errorf("topic %+v, in %s", m.Topic, text)
	}
	if source, data := m.Message.Message.Source.Items, m.Message.Message.Data.Items; len(source) != 3 ||
		source[0] != (item{"VideoSourceConfigurationToken", "3"}) || len(data) != 2 || data[0] != (item{"ObjectId", "15"}) {
		t.Errorf("source %v and data %v, in %s", source, data, text)
	}
}
