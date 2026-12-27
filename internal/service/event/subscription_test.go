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

package event_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/beevik/etree"
	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/events"
	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/service/device"
	"github.com/ontavu/cams-mock/internal/service/event"
	"github.com/ontavu/cams-mock/internal/service/servicetest"
	"github.com/ontavu/cams-mock/internal/soap"
	client "github.com/ontavu/onvif/v2/event"
)

const (
	createFailed      = "wsnt:SubscribeCreationFailedFault"
	unknown           = "wsrf-r:ResourceUnknownFault"
	badInitialTime    = "wsnt:UnacceptableInitialTerminationTimeFault"
	badTime           = "wsnt:UnacceptableTerminationTimeFault"
	unsupportedPolicy = "wsnt:UnsupportedPolicyRequestFault"
	unknownPolicy     = "wsnt:UnrecognizedPolicyRequestFault"
	invalidFilter     = "wsnt:InvalidFilterFault"
	noMessage         = "wsnt:NoCurrentMessageOnTopicFault"

	xsi = `xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" `
)

// pull is a PullMessages.
func pull(timeout string, limit int) string {
	return fmt.Sprintf("<tev:PullMessages><tev:Timeout>%s</tev:Timeout><tev:MessageLimit>%d</tev:MessageLimit></tev:PullMessages>", timeout, limit)
}

// create is a CreatePullPointSubscription with that inside.
func create(inside string) string {
	return "<tev:CreatePullPointSubscription>" + inside + "</tev:CreatePullPointSubscription>"
}

func topicFilter(dialect, expression string) string {
	return `<wsnt:TopicExpression Dialect="` + dialect + `">` + expression + `</wsnt:TopicExpression>`
}

func contentFilter(dialect, expression string) string {
	return `<wsnt:MessageContent Dialect="` + dialect + `">` + expression + `</wsnt:MessageContent>`
}

// messagesOf writes what a reply, or a Notify, has of events, each on a line: when, the end
// of its topic, its operation, its data.
func messagesOf(reply *servicetest.Reply) []string {
	var all []string
	for _, n := range reply.Body.SelectElements("NotificationMessage") {
		topic, message := soap.Text(n, "Topic"), n.FindElement("Message/Message")
		words := []string{message.SelectAttrValue("UtcTime", ""), topic[strings.LastIndex(topic, "/")+1:]}
		if operation := message.SelectAttrValue("PropertyOperation", ""); operation != "" {
			words = append(words, operation)
		}
		for _, item := range message.FindElements("Data/SimpleItem") {
			words = append(words, item.SelectAttrValue("Name", "")+"="+item.SelectAttrValue("Value", ""))
		}
		all = append(all, strings.Join(words, " "))
	}
	return all
}

// pulls fails the test unless a pull gives these messages.
func (l *lab) pulls(t testing.TB, manager string, limit int, want ...string) {
	t.Helper()
	reply := l.server.Post(t, "viewer", manager, pull("PT1M", limit))
	if got := messagesOf(reply); reply.Status != http.StatusOK || !slices.Equal(got, want) {
		t.Errorf("a pull gives %d\n\t%s\nwant\n\t%s", reply.Status, strings.Join(got, "\n\t"), strings.Join(want, "\n\t"))
	}
}

// A filter on topics lets through those of the sub-tree that it names, and them alone.
func TestTopicFilter(t *testing.T) {
	inABubble(t, func(t *testing.T, l *lab) {
		c := l.server.Client(t, "viewer")
		created, err := client.Call_CreatePullPointSubscription(t.Context(), c, client.CreatePullPointSubscription{
			Filter: &client.FilterType{TopicExpression: &client.TopicExpressionType{Dialect: concreteSet, TopicKinds: "tns1:RuleEngine//."}},
		})
		if err != nil {
			t.Fatal(err)
		}
		to := string(created.SubscriptionReference.Address)
		for _, want := range []time.Duration{2 * time.Second, 12 * time.Second} {
			reply, err := client.Call_PullMessages(t.Context(), c, client.PullMessages{To: to, Timeout: "PT30S", MessageLimit: 10})
			if err != nil {
				t.Fatal(err)
			}
			got := fmt.Sprintf("%+v", reply.NotificationMessage)
			object := "Name:ObjectId Value:" + l.object(t, want)
			if len(reply.NotificationMessage) != 1 || reply.NotificationMessage[0].Topic.TopicKinds != "tns1:RuleEngine/LineDetector/Crossed" ||
				!strings.Contains(got, object) {
				t.Errorf("after %v a pull gives %s, want a crossing with %s", want, got, object)
			}
		}
	})
}

// A filter on the content lets through the messages that it is true of.
func TestMessageContentFilter(t *testing.T) {
	inABubble(t, func(t *testing.T, l *lab) {
		c := l.server.Client(t, "viewer")
		created, err := client.Call_CreatePullPointSubscription(t.Context(), c, client.CreatePullPointSubscription{
			Filter: &client.FilterType{MessageContent: &client.QueryExpressionType{Dialect: itemFilter,
				MessageKind: `boolean(//tt:SimpleItem[@Name="State" and @Value="false"])`}},
		})
		if err != nil {
			t.Fatal(err)
		}
		reply, err := client.Call_PullMessages(t.Context(), c,
			client.PullMessages{To: string(created.SubscriptionReference.Address), Timeout: "PT30S", MessageLimit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprintf("%+v", reply.NotificationMessage); len(reply.NotificationMessage) != 1 ||
			!strings.Contains(got, "2010-06-01T12:00:04.000Z") || !strings.Contains(got, "Name:State Value:false") {
			t.Errorf("a pull gives %s, want the end of the alarm", got)
		}
	})
}

// Every expression of a filter has to be true, WS-BaseNotification section 4.2: here one
// for the alarm and the crossings, and one for the crossings and what this camera has not.
func TestSeveralExpressions(t *testing.T) {
	inABubble(t, func(t *testing.T, l *lab) {
		both := l.subscriptionPath(t, create("<tev:Filter>"+topicFilter(concreteSet, "tns1:VideoSource//.|tns1:RuleEngine//.")+
			topicFilter(concreteSet, "tns1:RuleEngine//.|tns1:Monitoring//.")+"</tev:Filter>"))
		l.pulls(t, both, 10, "2010-06-01T12:00:02.000Z Crossed ObjectId="+l.object(t, 2*time.Second))
		l.pulls(t, both, 10, "2010-06-01T12:00:12.000Z Crossed ObjectId="+l.object(t, 12*time.Second))
	})
}

// What is wrong is said by the fault that the specification has for it, whole.
func TestFaults(t *testing.T) {
	filter := func(inside string) string { return create("<tev:Filter>" + inside + "</tev:Filter>") }
	policy := func(inside string) string {
		return create("<tev:SubscriptionPolicy" + inside + "</tev:SubscriptionPolicy>")
	}
	offending := func(kind, name string) string { return "wsnt:" + kind + " " + name + "\n" }
	initial := func(text string) string {
		return create("<tev:InitialTerminationTime>" + text + "</tev:InitialTerminationTime>")
	}
	renew := func(text string) string {
		return "<wsnt:Renew><wsnt:TerminationTime>" + text + "</wsnt:TerminationTime></wsnt:Renew>"
	}
	// The present and the default life, and the present and the longest.
	const bounds = "wsnt:MinimumTime \"2010-06-01T12:01:00.000Z\"\nwsnt:MaximumTime \"2010-06-01T13:00:00.000Z\"\n"
	for name, tc := range map[string]struct {
		request       string
		subcode, says string
		more          string // in the Detail
	}{
		"a dialect of topics": {filter(topicFilter("urn:a", "tns1:VideoSource")), "wsnt:TopicExpressionDialectUnknownFault", `"urn:a"`, ""},
		"no dialect at all": {filter(`<wsnt:TopicExpression>tns1:VideoSource</wsnt:TopicExpression>`),
			"wsnt:TopicExpressionDialectUnknownFault", `""`, ""},
		"a topic that is no path": {filter(topicFilter(concrete, "tns1:VideoSource//")), "wsnt:InvalidTopicExpressionFault", "path", ""},
		"a prefix of nothing":     {filter(topicFilter(concrete, "nowhere:VideoSource")), "wsnt:InvalidTopicExpressionFault", "declared", ""},
		"a topic of no event":     {filter(topicFilter(concrete, "tns1:Monitoring/ProcessorUsage")), "wsnt:TopicNotSupportedFault", "Monitoring", ""},
		"too many expressions": {filter(strings.Repeat(topicFilter(concrete, "tns1:VideoSource/MotionAlarm"), 100)),
			"wsnt:InvalidTopicExpressionFault", "", ""},
		"a dialect of contents": {filter(contentFilter("urn:a", "true()")), "wsnt:InvalidMessageContentExpressionFault", itemFilter, ""},
		"a content that is none": {filter(contentFilter(itemFilter, "boolean(")),
			"wsnt:InvalidMessageContentExpressionFault", "", ""},
		"too long a content": {filter(contentFilter(itemFilter, strings.Repeat(" ", 10)+strings.Repeat("a", 5000))),
			"wsnt:InvalidMessageContentExpressionFault", "", ""},

		"a filter of another sort": {filter(`<wsnt:ProducerProperties Dialect="urn:a"/>`), invalidFilter, "ProducerProperties",
			offending("UnknownFilter", `xmlns:q="http://docs.oasis-open.org/wsn/b-2" "q:ProducerProperties"`)},
		"a filter of no namespace": {filter(`<a/>`), invalidFilter, `"a"`, offending("UnknownFilter", `"a"`)},
		"a filter with a text": {filter("tns1:VideoSource"), invalidFilter, "text",
			offending("UnknownFilter", `xmlns:q="http://www.onvif.org/ver10/events/wsdl" "q:Filter"`)},
		"a filter that no name can say": {filter(`<far:0a xmlns:far="urn:far"/>`), invalidFilter, "",
			offending("UnknownFilter", `xmlns:q="http://www.onvif.org/ver10/events/wsdl" "q:Filter"`)},
		"a filter in the namespace of XML": {filter(`<far:a xmlns:far="http://www.w3.org/XML/1998/namespace"/>`), invalidFilter, `"a"`,
			offending("UnknownFilter", `xmlns:q="http://www.onvif.org/ver10/events/wsdl" "q:Filter"`)},
		"a consumer with a filter of another sort": {
			strings.Replace(subscribeTo(consumerURL), "</wsnt:ConsumerReference>", "</wsnt:ConsumerReference><wsnt:Filter>a</wsnt:Filter>", 1),
			invalidFilter, "text", offending("UnknownFilter", `xmlns:q="http://docs.oasis-open.org/wsn/b-2" "q:Filter"`)},

		"what changes alone": {policy("><tev:ChangedOnly>true</tev:ChangedOnly>"), unsupportedPolicy, "ChangedOnly",
			offending("UnsupportedPolicy", `xmlns:q="http://www.onvif.org/ver10/events/wsdl" "q:ChangedOnly"`)},
		"what changes alone, as an attribute": {policy(` ChangedOnly=" true ">`), unsupportedPolicy, "ChangedOnly",
			offending("UnsupportedPolicy", `xmlns:q="http://www.onvif.org/ver10/events/wsdl" "q:ChangedOnly"`)},
		"no Notify around": {policy("> <!-- a --><wsnt:UseRaw/>"), unsupportedPolicy, "UseRaw",
			offending("UnsupportedPolicy", `xmlns:q="http://docs.oasis-open.org/wsn/b-2" "q:UseRaw"`)},
		"another policy": {policy(`><far:a xmlns:far="urn:far"/>`), unknownPolicy, `"a"`,
			offending("UnrecognizedPolicy", `xmlns:q="urn:far" "q:a"`)},
		"UseRaw of another":               {policy("><tev:UseRaw/>"), unknownPolicy, `"UseRaw"`, offending("UnrecognizedPolicy", `xmlns:q="http://www.onvif.org/ver10/events/wsdl" "q:UseRaw"`)},
		"a policy of no namespace":        {policy("><a/>"), unknownPolicy, `"a"`, offending("UnrecognizedPolicy", `"a"`)},
		"a policy that no name can say":   {policy("><tev:/>"), unknownPolicy, `"tev:"`, ""},
		"a policy that has a digit first": {policy("><tev:0a/>"), unknownPolicy, `"0a"`, ""},
		"a policy whose name is too long": {policy("><" + strings.Repeat("a", 257) + "/>"), unknownPolicy, `"aaaa`, ""},
		"a policy whose name is as long as may be": {policy("><" + strings.Repeat("a", 256) + "/>"), unknownPolicy, `"aaaa`,
			offending("UnrecognizedPolicy", `"`+strings.Repeat("a", 256)+`"`)},
		"a policy in a text": {policy(">a"), unknownPolicy, "text", ""},

		"a life for ever":              {create("<tev:InitialTerminationTime " + xsi + `xsi:nil="true"/>`), badInitialTime, "PT1H", bounds},
		"a life for ever, by a number": {create("<tev:InitialTerminationTime " + xsi + `xsi:nil=" 1 ">PT1M</tev:InitialTerminationTime>`), badInitialTime, "PT1H", bounds},
		"a life for ever, after a nil of another": {create("<tev:InitialTerminationTime " + xsi +
			`xmlns:far="urn:far" far:nil="false" xsi:nil="true"/>`), badInitialTime, "PT1H", bounds},
		"a life for ever, its prefix declared above": {`<tev:CreatePullPointSubscription xmlns:i="http://www.w3.org/2001/XMLSchema-instance">` +
			`<tev:InitialTerminationTime i:nil="true"/></tev:CreatePullPointSubscription>`, badInitialTime, "PT1H", bounds},
		"to renew for ever, after a nil of another": {"<wsnt:Renew " + xsi + `xmlns:far="urn:far"><wsnt:TerminationTime far:nil="1" xsi:nil="true"/></wsnt:Renew>`,
			badTime, "PT1H", bounds},
		"a consumer for ever": {strings.Replace(subscribeTo(consumerURL), "</wsnt:ConsumerReference>",
			"</wsnt:ConsumerReference><wsnt:InitialTerminationTime "+xsi+`xsi:nil="true"/>`, 1), badInitialTime, "PT1H", bounds},
		"a life of nothing":             {initial("PT0S"), badInitialTime, "PT1H", bounds},
		"a life below zero":             {initial("-PT1M"), badInitialTime, "PT1H", bounds},
		"a life over the longest":       {initial("PT1H0.001S"), badInitialTime, "PT1H", bounds},
		"a life of a year":              {initial("P1Y"), badInitialTime, "PT1H", bounds},
		"a life of minus a month":       {initial("-P1M"), badInitialTime, "PT1H", bounds},
		"a life of centuries":           {initial("P99999999999999999999D"), badInitialTime, "PT1H", bounds},
		"a date that is past":           {initial("2010-06-01T11:59:59Z"), badInitialTime, "PT1H", bounds},
		"the present":                   {initial(began), badInitialTime, "PT1H", bounds},
		"a date too far":                {initial("2010-06-01T15:00:01+02:00"), badInitialTime, "PT1H", bounds},
		"the host's date":               {initial("2000-01-01T00:01:00Z"), badInitialTime, "PT1H", bounds},
		"a word for a time":             {initial("soon"), "ter:InvalidArgVal", `"soon"`, ""},
		"something else in the element": {initial("<tev:a/>"), "ter:InvalidArgVal", `""`, ""},
		"a duration that is none":       {initial("P1YT"), "ter:InvalidArgVal", `"P1YT"`, ""},
		"a day alone":                   {initial("2010-06-01"), "ter:InvalidArgVal", `"2010-06-01"`, ""},
		"a day that is none":            {initial("2010-06-31T00:00:00Z"), "ter:InvalidArgVal", `"2010-06-31T00:00:00Z"`, ""},
		"to renew for nothing":          {renew("PT0S"), badTime, "PT1H", bounds},
		"to renew for too long":         {renew("P1D"), badTime, "PT1H", bounds},
		"to renew until the past":       {renew("2010-06-01T11:59:59Z"), badTime, "PT1H", bounds},
		"to renew for ever":             {"<wsnt:Renew " + xsi + `><wsnt:TerminationTime xsi:nil="true"/></wsnt:Renew>`, badTime, "PT1H", bounds},
		"to renew until a word":         {renew("soon"), "ter:InvalidArgVal", `"soon"`, ""},
		"to renew until nothing":        {renew(""), "ter:InvalidArgVal", `""`, ""},
		"to renew without a time":       {"<wsnt:Renew/>", "ter:InvalidArgs", "TerminationTime", ""},
		"a pull without a Timeout":      {"<tev:PullMessages><tev:MessageLimit>1</tev:MessageLimit></tev:PullMessages>", "ter:InvalidArgs", "Timeout", ""},
		"a pull without a MessageLimit": {"<tev:PullMessages><tev:Timeout>PT1M</tev:Timeout></tev:PullMessages>", "ter:InvalidArgs", "MessageLimit", ""},
		"a pull for a word":             {pull("soon", 1), "ter:InvalidArgs", `"soon"`, ""},
		"a pull of a word":              {strings.Replace(pull("PT1M", 1), ">1<", ">all<", 1), "ter:InvalidArgs", `"all"`, ""},
		"a pull of more than an xs:int": {strings.Replace(pull("PT1M", 1), ">1<", ">2147483648<", 1), "ter:InvalidArgs", `"2147483648"`, ""},
		"a pull for less than nothing":  {pull("-PT0.001S", 1), "ter:InvalidArgVal", "Timeout", ""},
		"a pull for less by a year":     {pull("-P1Y", 1), "ter:InvalidArgVal", "Timeout", ""},
		"a pull of nothing":             {pull("PT1M", 0), "ter:InvalidArgVal", "MessageLimit", ""},
		"a pull of less than nothing":   {pull("PT1M", -1), "ter:InvalidArgVal", "MessageLimit", ""},
		// Whatever is asked, there is none.
		"a current message of nothing": {"<wsnt:GetCurrentMessage/>", noMessage, noCurrent, ""},
		"a current message of a dialect that is none": {
			`<wsnt:GetCurrentMessage><wsnt:Topic Dialect="urn:a">nowhere:X</wsnt:Topic></wsnt:GetCurrentMessage>`, noMessage, noCurrent, ""},
		"a consumer without a reference":  {"<wsnt:Subscribe/>", createFailed, "ConsumerReference", ""},
		"a consumer without an address":   {"<wsnt:Subscribe><wsnt:ConsumerReference/></wsnt:Subscribe>", createFailed, "address", ""},
		"a consumer that wants something": {strings.Replace(subscribeTo(consumerURL), "</wsa:Address>", "</wsa:Address><wsa:ReferenceParameters><a/></wsa:ReferenceParameters>", 1), createFailed, "ReferenceParameters", ""},
		"a consumer for no time":          {strings.Replace(subscribeTo(consumerURL), "</wsnt:ConsumerReference>", "</wsnt:ConsumerReference><wsnt:InitialTerminationTime>PT0S</wsnt:InitialTerminationTime>", 1), badInitialTime, "PT1H", bounds},
	} {
		t.Run(name, func(t *testing.T) {
			inABubble(t, func(t *testing.T, l *lab) {
				// All but those about a new subscription are for one that is there, and which
				// they change in nothing.
				manager := l.subscriptionPath(t, createPullPoint)
				to := manager
				if strings.HasPrefix(tc.request, "<tev:Create") || strings.HasPrefix(tc.request, "<wsnt:Subscribe") ||
					strings.HasPrefix(tc.request, "<wsnt:GetCurrent") {
					to = path
				}
				l.refuses(t, to, tc.request, tc.subcode, tc.says, tc.more)
				l.pulls(t, manager, 1, began+" MotionAlarm Initialized State=true")
				if n := l.room(t); n != events.MaxSubscriptions-1 {
					t.Errorf("there is room for %d subscriptions", n)
				}
			})
		})
	}
}

// room is how many subscriptions more the camera takes, which it then has.
func (l *lab) room(t testing.TB) int {
	t.Helper()
	for n := 0; ; n++ {
		switch _, err := l.broker.PullPoint(nil, time.Minute); {
		case errors.Is(err, events.ErrTooManySubscriptions):
			return n
		case err != nil:
			t.Fatal(err)
		}
	}
}

// The fault of a pull that wants to wait for too long has both limits, and is of a type of
// its own, ONVIF Core section 9.1.2. The longest is taken, and any number of messages.
func TestPullLimits(t *testing.T) {
	inABubble(t, func(t *testing.T, l *lab) {
		manager := l.subscriptionPath(t, createPullPoint)
		for _, timeout := range []string{"PT5M0.001S", "P1Y"} {
			reply := l.server.Post(t, "viewer", manager, pull(timeout, 1))
			want := faultTree("ter:InvalidArgVal", "the Timeout is over the longest, PT5M",
				nest("tev:PullMessagesFaultResponse", "tev:MaxTimeout \"PT5M\"\ntev:MaxMessageLimit \"100\"\n"))
			if got := reply.Tree(); got != want || reply.Status != http.StatusInternalServerError || actionOf(reply) != faultAction {
				t.Errorf("%s is answered %d, %s\n%swant\n%s", timeout, reply.Status, actionOf(reply), got, want)
			}
		}
		reply := l.server.Post(t, "viewer", manager, pull("PT5M", 2147483647))
		if got := messagesOf(reply); len(got) != 1 {
			t.Errorf("the longest pull gives %q", got)
		}
	})
}

// What a fault says of a subscription that is there or not is the same for every operation
// on one.
func TestAddress(t *testing.T) {
	requests := map[string]string{
		"PullMessages":            pull("PT0S", 1),
		"SetSynchronizationPoint": "<tev:SetSynchronizationPoint/>",
		"Renew":                   "<wsnt:Renew><wsnt:TerminationTime>PT1M</wsnt:TerminationTime></wsnt:Renew>",
		"Unsubscribe":             "<wsnt:Unsubscribe/>",
	}
	for operation, request := range requests {
		t.Run(operation, func(t *testing.T) {
			inABubble(t, func(t *testing.T, l *lab) {
				one := l.subscriptionPath(t, createPullPoint)
				host := "http://127.0.0.1:8081"
				if operation == "Unsubscribe" { // the only one that a subscription outlives not
					other := l.subscriptionPath(t, createPullPoint)
					l.asks(t, operation, request, path, "http://other.invalid"+other, "")
				}
				for _, tc := range []struct{ path, to, subcode string }{
					{path, "", unknown},
					{path, host + path, unknown},
					{path, host + "/onvif/subscription/", unknown},
					{path, host + "/onvif/subscription/none", unknown},
					{path, host + one + "/more", unknown},
					{path, "http://%zz" + one, unknown},
					{path, "http://" + strings.Repeat("a", 1024) + one, unknown},
					// The address that the request is sent to is the one that counts.
					{"/onvif/subscription/none", host + one, unknown},
					{path, host + one, ""},
					{path, one, ""},
					{one, host + "/onvif/subscription/none", ""},
				} {
					if operation == "Unsubscribe" && tc.subcode == "" && tc.path == path && tc.to == one {
						break // it is over
					}
					l.asks(t, operation, request, tc.path, tc.to, tc.subcode)
				}
			})
		})
	}
}

// asks calls an operation with a path and a wsa:To, which Post does not send, and wants that
// fault, or none for "".
func (l *lab) asks(t testing.TB, operation, request, path, to, subcode string) {
	t.Helper()
	_, err := handleOf(l.services, operation)(t.Context(), &soap.Request{Body: elementOf(t, request), Path: path, To: to})
	var fault *soap.Fault
	if errors.As(err, &fault) != (subcode != "") || err != nil && (fault == nil || !slices.Equal(fault.Subcodes, []string{subcode})) {
		t.Errorf("%s at %.80s, to %.80s: %v, want %q", operation, path, to, err, subcode)
	}
}

// envelopeStart is the start of the envelope of a request, but for the '>' of its tag, with
// the declarations of the prefixes of ns.
func envelopeStart() string {
	start := "<s:Envelope"
	for _, a := range ns.Declarations() {
		start += fmt.Sprintf(" %s=%q", a.Name.Local, a.Value)
	}
	return start
}

// elementOf reads the element of a request, for a call without HTTP.
func elementOf(t testing.TB, request string) *etree.Element {
	t.Helper()
	doc := etree.NewDocument()
	if err := doc.ReadFromString(envelopeStart() + ">" + request + "</s:Envelope>"); err != nil {
		t.Fatal(err)
	}
	return doc.Root().ChildElements()[0]
}

// handleOf is what an operation of the services does.
func handleOf(services []soap.Service, operation string) func(context.Context, *soap.Request) (any, error) {
	for _, service := range services {
		if o, ok := service.Operations[operation]; ok {
			return o.Handle
		}
	}
	return nil
}

// A pull leaves its subscription for its Timeout at least after the CurrentTime that it
// says, ONVIF Core section 9.1.1, at a present that is between two milliseconds too: that
// one is cut to a millisecond, and the TerminationTime is rounded up to one. The dates of a
// fault are cut: a MaximumTime that is later than the longest life would be refused.
func TestPullBetweenTwoMilliseconds(t *testing.T) {
	// On each side of the middle, where the nearest millisecond is the one before or the next.
	for _, after := range []time.Duration{1200 * time.Microsecond, 1700 * time.Microsecond} {
		t.Run(after.String(), func(t *testing.T) {
			inABubble(t, func(t *testing.T, l *lab) {
				manager := l.subscriptionPath(t, createPullPoint)
				time.Sleep(after)
				reply := l.server.Post(t, "viewer", manager, pull("PT1M", 1))
				current, end := soap.Text(reply.Body, "CurrentTime"), soap.Text(reply.Body, "TerminationTime")
				if current != "2010-06-01T12:00:00.001Z" || end != "2010-06-01T12:01:00.002Z" {
					t.Errorf("the times are %q and %q: %s", current, end, reply.Raw)
				}
				refused := l.server.Post(t, "viewer", manager, "<wsnt:Renew><wsnt:TerminationTime>PT0S</wsnt:TerminationTime></wsnt:Renew>")
				if got := soap.Text(refused.Body, ".//MaximumTime"); got != "2010-06-01T13:00:00.001Z" {
					t.Errorf("the MaximumTime is %q: %s", got, refused.Raw)
				}
			})
		})
	}
}

// How long a subscription lives is what the client says, by a duration or by a date of the
// camera's clock, and is told in UTC; a minute when it says nothing.
func TestTerminationTime(t *testing.T) {
	const element = "tev:InitialTerminationTime"
	time := func(text string) string { return "<" + element + ">" + text + "</" + element + ">" }
	for name, tc := range map[string]struct{ inside, end string }{
		"nothing":           {"", "12:01:00.000Z"},
		"an empty element":  {time(""), "12:01:00.000Z"},
		"white space alone": {time(" \t\r\n "), "12:01:00.000Z"},
		"not nil":           {"<" + element + " " + xsi + `xsi:nil="false">PT2M</` + element + ">", "12:02:00.000Z"},
		"nil of another":    {"<" + element + ` xmlns:far="urn:far" far:nil="true">PT2M</` + element + ">", "12:02:00.000Z"},
		// The nearest declaration of a prefix is the one that counts.
		"nil of another, by a prefix that is declared again": {`<tev:CreatePullPointSubscription xmlns:p="http://www.w3.org/2001/XMLSchema-instance">` +
			"<" + element + ` xmlns:p="urn:far" p:nil="true">PT2M</` + element + "></tev:CreatePullPointSubscription>", "12:02:00.000Z"},
		"nil of no namespace":            {"<" + element + ` nil="true">PT2M</` + element + ">", "12:02:00.000Z"},
		"a policy that asks for nothing": {`<tev:SubscriptionPolicy ChangedOnly="0"/>`, "12:01:00.000Z"},
		"a duration":                     {time("PT10M"), "12:10:00.000Z"},
		"the longest":                    {time(" PT1H\n"), "13:00:00.000Z"},
		"a millisecond":                  {time("PT0.001S"), "12:00:00.001Z"},
		"months of none":                 {time("P0Y0M0DT90S"), "12:01:30.000Z"},
		"a date":                         {time("2010-06-01T12:10:00Z"), "12:10:00.000Z"},
		"a date with a fraction":         {time("2010-06-01T12:10:00.25Z"), "12:10:00.250Z"},
		"a date of another zone":         {time("2010-06-01T14:10:00+02:00"), "12:10:00.000Z"},
		"a date without a zone":          {time("2010-06-01T12:10:00"), "12:10:00.000Z"},
		"the farthest that it is":        {time("2010-06-01T13:00:00Z"), "13:00:00.000Z"},
	} {
		t.Run(name, func(t *testing.T) {
			inABubble(t, func(t *testing.T, l *lab) {
				request := tc.inside
				if !strings.HasPrefix(request, "<tev:Create") {
					request = create(request)
				}
				reply := l.server.Post(t, "viewer", path, request)
				current, end := soap.Text(reply.Body, "CurrentTime"), soap.Text(reply.Body, "TerminationTime")
				if current != began || end != "2010-06-01T"+tc.end {
					t.Errorf("the times are %q and %q, want %s: %s", current, end, tc.end, reply.Raw)
				}
			})
		})
	}
}

// Core section 9.3.2 wants in this fault a time that is taken: a client may send back
// either of the two as it is, a few seconds later.
func TestTimesOfAFault(t *testing.T) {
	for _, which := range []string{"MinimumTime", "MaximumTime"} {
		t.Run(which, func(t *testing.T) {
			inABubble(t, func(t *testing.T, l *lab) {
				manager := l.subscriptionPath(t, createPullPoint)
				for _, ask := range []struct{ path, request string }{
					{path, create("<tev:InitialTerminationTime>%s</tev:InitialTerminationTime>")},
					{manager, "<wsnt:Renew><wsnt:TerminationTime>%s</wsnt:TerminationTime></wsnt:Renew>"},
				} {
					refused := l.server.Post(t, "viewer", ask.path, fmt.Sprintf(ask.request, "PT0S"))
					given := soap.Text(refused.Body, ".//"+which)
					time.Sleep(5 * time.Second)
					reply := l.server.Post(t, "viewer", ask.path, fmt.Sprintf(ask.request, given))
					if end := soap.Text(reply.Body, "TerminationTime"); given == "" || end != given {
						t.Errorf("the %s of\n%s\nis %q, and to send it back gives\n%s", which, refused.Raw, given, reply.Raw)
					}
				}
			})
		})
	}
}

// A subscription lives until it is said to, by the clock that said so, whatever a client
// makes of that clock.
func TestLife(t *testing.T) {
	inABubble(t, func(t *testing.T, l *lab) {
		const (
			renewed = "http://docs.oasis-open.org/wsn/bw-2/SubscriptionManager/RenewResponse"
			sync    = "<tev:SetSynchronizationPoint/>"
			synced  = "http://www.onvif.org/ver10/events/wsdl/PullPointSubscription/SetSynchronizationPointResponse"
		)
		tree := func(end, current string) string {
			return "wsnt:RenewResponse\n  wsnt:TerminationTime \"" + end + "\"\n  wsnt:CurrentTime \"" + current + "\"\n"
		}
		renew := func(until string) string {
			return "<wsnt:Renew><wsnt:TerminationTime>" + until + "</wsnt:TerminationTime></wsnt:Renew>"
		}
		manager := l.subscriptionPath(t, create("<tev:InitialTerminationTime>PT10S</tev:InitialTerminationTime>"))
		time.Sleep(9 * time.Second)
		l.answers(t, manager, renew("PT20S"), renewed, tree("2010-06-01T12:00:29.000Z", "2010-06-01T12:00:09.000Z"))
		time.Sleep(19 * time.Second)
		l.answers(t, manager, renew("2010-06-01T12:01:00Z"), renewed, tree("2010-06-01T12:01:00.000Z", "2010-06-01T12:00:28.000Z"))
		// It has 32 seconds more, when the clock is set to another year.
		l.setClock(t, "2024-02-29T00:00:00Z")
		time.Sleep(31 * time.Second)
		l.answers(t, manager, sync, synced, "tev:SetSynchronizationPointResponse\n")
		l.answers(t, manager, renew("2024-02-29T00:00:33Z"), renewed, tree("2024-02-29T00:00:33.000Z", "2024-02-29T00:00:31.000Z"))
		time.Sleep(2 * time.Second)
		l.refuses(t, manager, sync, unknown, "expired")
		l.refuses(t, manager, renew("PT20S"), unknown, "expired")
		l.refuses(t, manager, pull("PT0S", 1), unknown, "expired")
		l.refuses(t, manager, "<wsnt:Unsubscribe/>", unknown, "expired")
	})
}

// A pull gives what waits at once, up to its limit, and the rest is for the next; else it
// waits for something, or for its time.
func TestPull(t *testing.T) {
	inABubble(t, func(t *testing.T, l *lab) {
		const pulled = "http://www.onvif.org/ver10/events/wsdl/PullPointSubscription/PullMessagesResponse"
		took := func(want time.Duration, what string, f func()) {
			t.Helper()
			before := time.Now()
			f()
			if got := time.Since(before); got != want {
				t.Errorf("%s took %v, want %v", what, got, want)
			}
		}
		manager := l.subscriptionPath(t, createPullPoint)
		crossed := "2010-06-01T12:00:02.000Z Crossed ObjectId=" + l.object(t, 2*time.Second)
		time.Sleep(5 * time.Second)
		took(0, "what waits", func() {
			l.pulls(t, manager, 2, began+" MotionAlarm Initialized State=true", crossed)
			l.pulls(t, manager, 2, "2010-06-01T12:00:04.000Z MotionAlarm Changed State=false")
		})
		took(5*time.Second, "what comes", func() {
			l.pulls(t, manager, 2, "2010-06-01T12:00:10.000Z MotionAlarm Changed State=true")
		})
		// It has nothing for a second and a half, and lives for as long as the pull wanted.
		took(1500*time.Millisecond, "nothing", func() {
			l.answers(t, manager, pull("PT1.5S", 2), pulled,
				"tev:PullMessagesResponse\n  tev:CurrentTime \"2010-06-01T12:00:11.500Z\"\n  tev:TerminationTime \"2010-06-01T12:01:10.000Z\"\n")
		})
		took(500*time.Millisecond, "the longest wait", func() {
			reply := l.server.Post(t, "viewer", manager, pull("PT5M", 100))
			if end := soap.Text(reply.Body, "TerminationTime"); end != "2010-06-01T12:05:12.000Z" {
				t.Errorf("a pull of five minutes leaves the subscription until %s", end)
			}
		})
		// The state of the alarm once more, where nothing else is.
		l.answers(t, manager, "<tev:SetSynchronizationPoint/>",
			"http://www.onvif.org/ver10/events/wsdl/PullPointSubscription/SetSynchronizationPointResponse", "tev:SetSynchronizationPointResponse\n")
		took(0, "a synchronization", func() { l.pulls(t, manager, 100, "2010-06-01T12:00:12.000Z MotionAlarm Initialized State=true") })
	})
}

// A pull that waits is let go when its subscription ends, or its camera goes down.
func TestPullIsCutShort(t *testing.T) {
	const quiet = `<tev:Filter><wsnt:MessageContent Dialect="` + itemFilter + `">boolean(//tt:SimpleItem[@Name="None"])</wsnt:MessageContent></tev:Filter>`
	for name, tc := range map[string]struct {
		end  func(testing.TB, *lab, string)
		down bool
	}{
		"unsubscribed": {func(t testing.TB, l *lab, manager string) {
			if reply := l.server.Post(t, "viewer", manager, "<wsnt:Unsubscribe/>"); reply.Status != http.StatusOK {
				t.Errorf("Unsubscribe is answered %s", reply.Raw)
			}
		}, false},
		"rebooted": {func(_ testing.TB, l *lab, _ string) { l.cam.Reboot() }, true},
	} {
		t.Run(name, func(t *testing.T) {
			inABubble(t, func(t *testing.T, l *lab) {
				manager := l.subscriptionPath(t, create(quiet))
				c, over := l.server.Client(t, "viewer"), make(chan error, 1)
				go func() {
					_, err := client.Call_PullMessages(t.Context(), c, client.PullMessages{To: "http://a.invalid" + manager, Timeout: "PT5M", MessageLimit: 1})
					over <- err
				}()
				time.Sleep(3 * time.Second)
				before := time.Now()
				tc.end(t, l, manager)
				if err := <-over; err == nil || !tc.down && !strings.Contains(err.Error(), "ResourceUnknownFault") {
					t.Errorf("the pull gives %v", err)
				}
				if took := time.Since(before); took != 0 {
					t.Errorf("the pull ended after %v", took)
				}
				if tc.down {
					if reply := l.server.Post(t, "viewer", path, createPullPoint); reply.Status != http.StatusServiceUnavailable {
						t.Errorf("a camera that is down answers %d", reply.Status)
					}
					time.Sleep(camera.RebootTime)
				}
				l.refuses(t, manager, pull("PT0S", 1), unknown, "closed")
				if n := l.room(t); n != events.MaxSubscriptions {
					t.Errorf("there is room for %d subscriptions", n)
				}
			})
		})
	}
}

// Two pulls of one subscription would share its events by chance: the second is refused,
// ONVIF Core section 9.1.2, and the first goes on.
func TestTwoPullsAtOnce(t *testing.T) {
	inABubble(t, func(t *testing.T, l *lab) {
		manager := l.subscriptionPath(t, createPullPoint)
		l.pulls(t, manager, 1, began+" MotionAlarm Initialized State=true")
		c, got := l.server.Client(t, "viewer"), make(chan int, 1)
		go func() {
			reply, err := client.Call_PullMessages(t.Context(), c, client.PullMessages{To: "http://a.invalid" + manager, Timeout: "PT1M", MessageLimit: 9})
			if err != nil {
				t.Error(err)
			}
			got <- len(reply.NotificationMessage)
		}()
		time.Sleep(time.Second)
		l.refuses(t, manager, pull("PT1M", 1), "wsnt:UnableToGetMessagesFault", "taken already")
		if n := <-got; n != 1 {
			t.Errorf("the first pull gives %d messages", n)
		}
	})
}

// A client that leaves while its pull waits loses nothing: the next pull has it all. And
// it is not in the way of that one.
func TestPullOfAClientThatLeaves(t *testing.T) {
	inABubble(t, func(t *testing.T, l *lab) {
		manager := l.subscriptionPath(t, createPullPoint)
		l.pulls(t, manager, 1, began+" MotionAlarm Initialized State=true")
		ctx, leave := context.WithTimeout(t.Context(), time.Second)
		defer leave()
		request := client.PullMessages{To: "http://a.invalid" + manager, Timeout: "PT1M", MessageLimit: 9}
		if _, err := client.Call_PullMessages(ctx, l.server.Client(t, "viewer"), request); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("the client that leaves has %v", err)
		}
		synctest.Wait()
		time.Sleep(4 * time.Second)
		l.pulls(t, manager, 9, "2010-06-01T12:00:02.000Z Crossed ObjectId="+l.object(t, 2*time.Second),
			"2010-06-01T12:00:04.000Z MotionAlarm Changed State=false")
	})
}

// A camera has ten subscriptions, pull points and consumers together, and room again once
// one is over.
func TestTooManySubscriptions(t *testing.T) {
	inABubble(t, func(t *testing.T, l *lab) {
		var last string
		for i := range events.MaxSubscriptions {
			if i%2 == 0 {
				last = l.subscriptionPath(t, createPullPoint)
			} else {
				last = l.subscriptionPath(t, subscribeTo(consumerURL))
			}
		}
		l.refuses(t, path, createPullPoint, createFailed, "at most 10")
		l.refuses(t, path, subscribeTo(consumerURL), createFailed, "at most 10")
		if reply := l.server.Post(t, "viewer", last, "<wsnt:Unsubscribe/>"); reply.Status != http.StatusOK {
			t.Fatalf("Unsubscribe is answered %s", reply.Raw)
		}
		l.subscriptionPath(t, createPullPoint)
		l.refuses(t, path, createPullPoint, createFailed, "at most 10")
		time.Sleep(time.Minute)
		l.subscriptionPath(t, createPullPoint)
	})
}

// The program opens its ports before its parts run: a pull that comes before the broker has
// begun waits for what happens, as any other.
func TestPullBeforeTheBrokerRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cam := servicetest.Camera(t)
		l := &lab{cam: cam, broker: events.New(cam, builtin(t, "steady"))}
		l.setClock(t, began)
		l.server = servicetest.Serve(t, cam, event.New(cam, l.broker, event.NewClient(1))...)
		manager := l.subscriptionPath(t, createPullPoint)
		l.pulls(t, manager, 9, began+" MotionAlarm Initialized State=true")
		var running sync.WaitGroup
		running.Go(func() {
			time.Sleep(time.Second)
			l.broker.Run(t.Context())
		})
		t.Cleanup(running.Wait)
		l.pulls(t, manager, 9, "2010-06-01T12:00:02.000Z Crossed ObjectId="+l.object(t, 2*time.Second))
	})
}

// A camera whose broker has stopped takes no subscription.
func TestSubscribeAtTheEnd(t *testing.T) {
	inABubble(t, func(t *testing.T, l *lab) {
		stopped, stop := context.WithCancel(t.Context())
		stop()
		broker := events.New(l.cam, builtin(t, "steady"))
		broker.Run(stopped)
		l.server = servicetest.Serve(t, l.cam, event.New(l.cam, broker, http.DefaultClient)...)
		l.refuses(t, path, createPullPoint, createFailed, "closed")
		l.refuses(t, path, subscribeTo(consumerURL), createFailed, "closed")
	})
}

// inUse is the memory that something holds. It is signed: a test may hold less than what
// those before it leave to be freed.
func inUse() int64 {
	var stats runtime.MemStats
	runtime.GC()
	runtime.GC() // a sync.Pool lets go of what it has at the second
	runtime.ReadMemStats(&stats)
	return int64(stats.HeapAlloc)
}

// sent is a body that is gone once it is read, as one that comes by a connection.
type sent struct{ text string }

func (s *sent) Read(p []byte) (int, error) {
	n := copy(p, s.text)
	if s.text = s.text[n:]; s.text == "" {
		s.text = "" // which leads to nothing, when the end of a string leads to all of it
		return n, io.EOF
	}
	return n, nil
}

// largestPull is as much as a request may be, 256 KB with 4096 elements and as many
// attributes. Its wsa:To has the address: most of its bytes are white space around that.
func largestPull(t testing.TB, manager string) string {
	t.Helper()
	const maxBody, maxTokens = 256 << 10, 4096
	envelope := func(to, more string) string {
		return envelopeStart() + "><s:Header><wsa:To>" + to + "</wsa:To></s:Header><s:Body>" +
			strings.Replace(pull("PT5M", 1), "</tev:PullMessages>", more+"</tev:PullMessages>", 1) + "</s:Body></s:Envelope>"
	}
	bare := envelope(manager, "")
	elements, attributes := maxTokens-strings.Count(bare, "<"), maxTokens-strings.Count(bare, "=")
	var more strings.Builder
	more.WriteString("<x")
	for i := range attributes - (elements - 2) {
		fmt.Fprintf(&more, " a%d=''", i)
	}
	more.WriteString(">" + strings.Repeat("<x b=''/>c", elements-2) + "</x>")
	padding := strings.Repeat(" ", maxBody-len(envelope(manager, more.String())))
	body := envelope(padding+manager, more.String())
	if len(body) != maxBody || strings.Count(body, "<") != maxTokens || strings.Count(body, "=") != maxTokens {
		t.Fatalf("the largest pull has %d bytes, %d elements and %d attributes", len(body), strings.Count(body, "<"), strings.Count(body, "="))
	}
	return body
}

// All the pull points of a process, 32 cameras with ten each, may be waited on at once, by
// clients that send the largest request there is: none of it is held while they wait.
func TestWaitingPullsHoldNoRequest(t *testing.T) {
	const cameras, pulls = 32, 32 * events.MaxSubscriptions
	synctest.Test(t, func(t *testing.T) {
		limits, p := soap.NewLimits(), builtin(t, "steady")
		type waiting struct {
			handler http.Handler
			manager string
		}
		var all []waiting
		for range cameras {
			cam := servicetest.Camera(t)
			broker := events.New(cam, p) // which does not run: nothing comes but the state
			handler := limits.NewHandler(device.Guard(cam), true, event.New(cam, broker, http.DefaultClient)...)
			for range events.MaxSubscriptions {
				subscription, err := broker.PullPoint(nil, time.Hour)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := subscription.Pull(t.Context(), 0, 1); err != nil {
					t.Fatal(err)
				}
				all = append(all, waiting{handler, "/onvif/subscription/" + subscription.ID()})
			}
		}
		const nobody = "/onvif/subscription/00000000-0000-0000-0000-000000000000"
		request := largestPull(t, nobody)
		ctx, leave := context.WithCancel(t.Context())
		over := make(chan struct{}, pulls)
		before := inUse()
		for some := range slices.Chunk(all, 8) { // as many as are read at once
			for _, w := range some {
				go func() {
					body := &sent{strings.Replace(request, nobody, w.manager, 1)}
					r := httptest.NewRequestWithContext(ctx, http.MethodPost, path, body)
					r.Header.Set("Content-Type", "application/soap+xml")
					w.handler.ServeHTTP(httptest.NewRecorder(), r)
					over <- struct{}{}
				}()
			}
			synctest.Wait()
		}
		held := inUse() - before
		if n := len(over); n > 0 {
			t.Fatalf("%d pulls do not wait", n)
		}
		t.Logf("%d pulls that wait hold %d KB", pulls, held>>10)
		if held > 8<<20 {
			t.Errorf("%d pulls that wait hold %d KB, want 8 MB at most", pulls, held>>10)
		}
		leave()
		for range all {
			<-over
		}
		// What was there before has to be there still, or its end would hide what is held.
		runtime.KeepAlive(all)
		runtime.KeepAlive(request)
	})
}

// What a subscription keeps of its request is a copy: it keeps it for up to an hour, and a
// process has 320. Each is asked here with a request of 250 KB, which is white space around
// the two expressions of a filter and, for a consumer, around its address.
func TestSubscriptionsHoldNoRequest(t *testing.T) {
	const cameras, subscriptions, size = 32, 32 * events.MaxSubscriptions, 250 << 10
	synctest.Test(t, func(t *testing.T) {
		limits, p := soap.NewLimits(), builtin(t, "steady")
		answering := &http.Client{Transport: transport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
		})}
		// Each %[1]s is where white space goes.
		filter := topicFilter(concrete, "%[1]stns1:VideoSource/MotionAlarm") +
			contentFilter(itemFilter, `%[1]sboolean(//tt:SimpleItem[@Name="State"])`)
		request := func(body string, parts int) string {
			with := func(space string) string {
				return envelopeStart() + "><s:Body>" + fmt.Sprintf(body, space) + "</s:Body></s:Envelope>"
			}
			return with(strings.Repeat(" ", (size-len(with("")))/parts))
		}
		requests := []string{
			request(create("<tev:Filter>"+filter+"</tev:Filter>"), 2),
			request("<wsnt:Subscribe><wsnt:ConsumerReference><wsa:Address>%[1]s"+consumerURL+"</wsa:Address></wsnt:ConsumerReference>"+
				"<wsnt:Filter>"+filter+"</wsnt:Filter></wsnt:Subscribe>", 3),
		}
		var brokers []*events.Broker
		var handlers []http.Handler
		for range cameras {
			cam := servicetest.Camera(t)
			broker := events.New(cam, p) // which does not run: nothing comes but the state
			brokers = append(brokers, broker)
			handlers = append(handlers, limits.NewHandler(device.Guard(cam), true, event.New(cam, broker, answering)...))
		}
		before := inUse()
		var asked sync.WaitGroup
		for i := range subscriptions {
			asked.Go(func() {
				r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, &sent{requests[i%2]})
				r.Header.Set("Content-Type", "application/soap+xml")
				w := httptest.NewRecorder()
				handlers[i/events.MaxSubscriptions].ServeHTTP(w, r)
				if w.Code != http.StatusOK {
					t.Errorf("a subscription is answered %d, %.2000s", w.Code, w.Body)
				}
			})
			if i%8 == 7 { // as many as are read at once
				asked.Wait()
			}
		}
		asked.Wait()
		synctest.Wait() // for each consumer to have the state
		held := inUse() - before
		// What was there before has to be there still, or its end would hide what is held.
		runtime.KeepAlive(requests)
		runtime.KeepAlive(handlers)
		t.Logf("%d subscriptions hold %d KB", subscriptions, held>>10)
		if held > 8<<20 {
			t.Errorf("%d subscriptions hold %d KB, want 8 MB at most", subscriptions, held>>10)
		}
		stopped, stop := context.WithCancel(t.Context())
		stop()
		for _, broker := range brokers {
			broker.Run(stopped) // which ends the pushes
		}
	})
}

// The largest reply that there is has all that a subscription may hold, of the longest
// messages, for one who has not pulled for long. The oldest are gone.
func TestLargestReply(t *testing.T) {
	inABubble(t, func(t *testing.T, l *lab) {
		manager := l.subscriptionPath(t, create("<tev:Filter>"+topicFilter(concrete, "tns1:RuleEngine/LineDetector/Crossed")+
			"</tev:Filter><tev:InitialTerminationTime>PT1H</tev:InitialTerminationTime>"))
		time.Sleep(20 * time.Minute) // one every ten seconds
		reply := l.server.Post(t, "viewer", manager, pull("PT1M", 2147483647))
		if got := messagesOf(reply); len(got) != events.MaxQueued || !strings.HasPrefix(got[len(got)-1], "2010-06-01T12:19:52.000Z Crossed") {
			t.Errorf("a pull gives %d messages, want the last %d: %q", len(got), events.MaxQueued, got)
		}
		t.Logf("the largest reply has %d bytes", len(reply.Raw))
		if len(reply.Raw) > 100<<10 {
			t.Errorf("the largest reply has %d bytes, want 100 KB at most", len(reply.Raw))
		}
	})
}
