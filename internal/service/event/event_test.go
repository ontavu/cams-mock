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
	"encoding/xml"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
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
	"github.com/ontavu/cams-mock/internal/scene"
	"github.com/ontavu/cams-mock/internal/service/device"
	"github.com/ontavu/cams-mock/internal/service/event"
	"github.com/ontavu/cams-mock/internal/service/servicetest"
	"github.com/ontavu/cams-mock/internal/soap"
	client "github.com/ontavu/onvif/v2/event"
	"github.com/ontavu/onvif/v2/networking"
	"github.com/ontavu/onvif/v2/sdk"
)

const (
	path         = "/onvif/event_service"
	consumerURL  = "http://consumer.invalid:8080/notify?key=5ecret"
	concrete     = "http://docs.oasis-open.org/wsn/t-1/TopicExpression/Concrete"
	concreteSet  = "http://www.onvif.org/ver10/tev/topicExpression/ConcreteSet"
	itemFilter   = "http://www.onvif.org/ver10/tev/messageContentFilter/ItemFilter"
	faultAction  = "http://www.w3.org/2005/08/addressing/soap/fault"
	notifyAction = "http://docs.oasis-open.org/wsn/bw-2/NotificationConsumer/Notify"

	// A camera's clock is not that of its host: this is what it shows when a bubble begins.
	// Its zone is that of Paris, and what it says of a time is in UTC all the same.
	began = "2010-06-01T12:00:00.000Z"
)

// lab is a camera that is served, in a bubble of testing/synctest. The policy steady has a
// vehicle at each multiple of ten seconds, hence one when the bubble begins: it moves for
// four seconds, and is over the line after two.
type lab struct {
	cam      *camera.Camera
	broker   *events.Broker
	services []soap.Service
	server   *servicetest.Server
	consumer *consumer
}

func start(t testing.TB, policy string) *lab {
	t.Helper()
	l := &lab{cam: servicetest.Camera(t), consumer: &consumer{t: t}}
	l.setClock(t, began)
	l.broker = events.New(l.cam, builtin(t, policy))
	var running sync.WaitGroup
	running.Go(func() { l.cam.Run(t.Context()) })
	running.Go(func() { l.broker.Run(t.Context()) })
	t.Cleanup(running.Wait)
	l.services = event.New(l.cam, l.broker, servicetest.Listen(t, l.consumer))
	l.server = servicetest.Serve(t, l.cam, l.services...)
	return l
}

func builtin(t testing.TB, policy string) *scene.Policy {
	t.Helper()
	p, ok := scene.Builtin(policy, nil)
	if !ok {
		t.Fatalf("no policy %s", policy)
	}
	return p
}

func (l *lab) setClock(t testing.TB, date string) {
	t.Helper()
	at, err := time.Parse(time.RFC3339, date)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.cam.SetClock(at, camera.Clock{Zone: "CET-1CEST,M3.5.0,M10.5.0/3", DaylightSavings: true}); err != nil {
		t.Fatal(err)
	}
}

// inABubble runs a test on a camera whose policy is steady.
func inABubble(t *testing.T, test func(*testing.T, *lab)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) { test(t, start(t, "steady")) })
}

// uuids are what differs from a run to another: the identifiers of the subscriptions and of
// the notifications.
var uuids = regexp.MustCompile(`[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}`)

// treeOf is a tree with ID in the place of a UUID.
func treeOf(reply *servicetest.Reply) string { return uuids.ReplaceAllString(reply.Tree(), "ID") }

func actionOf(reply *servicetest.Reply) string {
	header := (&servicetest.Reply{Body: reply.Body.FindElement("../../Header")}).Tree()
	action, ok := strings.CutPrefix(header, "s:Header\n  wsa:Action \"")
	if action, ends := strings.CutSuffix(action, "\"\n"); ok && ends {
		return action
	}
	return "in " + header
}

// answers posts a request, and fails the test unless the reply has that action and is that
// tree.
func (l *lab) answers(t testing.TB, path, operation, action, tree string) {
	t.Helper()
	reply := l.server.Post(t, "viewer", path, operation)
	if got := treeOf(reply); got != tree {
		t.Errorf("%s\nis answered\n%swant\n%s", operation, got, tree)
	}
	if reply.Body == nil {
		return
	}
	if got := actionOf(reply); got != action {
		t.Errorf("%s\nis answered with the action %s, want %s", operation, got, action)
	}
	if want := map[bool]int{true: http.StatusInternalServerError, false: http.StatusOK}[action == faultAction]; reply.Status != want {
		t.Errorf("%s\nis answered with the status %d, want %d", operation, reply.Status, want)
	}
}

// refuses is answers for a fault. The tree is that of the one element of its Detail after
// the line of its name, without the timestamp and the description that begin it, or "" for
// a fault that has no Detail; the reason has says in it.
func (l *lab) refuses(t testing.TB, path, operation, subcode, says string, more ...string) {
	t.Helper()
	reply := l.server.Post(t, "viewer", path, operation)
	reason := soap.Text(reply.Body, "Reason/Text")
	if !strings.Contains(reason, says) || reason == "" {
		t.Errorf("%s\nis refused for the reason %q, want %q in it", operation, reason, says)
	}
	want := faultTree(subcode, reason, "")
	if !strings.HasPrefix(subcode, "ter:") {
		want = faultTree(subcode, reason, nest(subcode, append([]string{
			"wsrf-bf:Timestamp \"" + l.date(0) + "\"\n" + fmt.Sprintf("wsrf-bf:Description %q\n", reason)}, more...)...))
	}
	if got := reply.Tree(); got != want {
		t.Errorf("%s\nis answered\n%swant\n%s", operation, got, want)
	}
	if reply.Status != http.StatusInternalServerError || actionOf(reply) != faultAction {
		t.Errorf("%s\nis answered with the status %d, and the action %s", operation, reply.Status, actionOf(reply))
	}
}

// date is what the camera's clock shows after that long.
func (l *lab) date(after time.Duration) string {
	return l.cam.At(time.Now().Add(after)).UTC().Format("2006-01-02T15:04:05.000Z")
}

func faultTree(subcode, reason, detail string) string {
	blocks := []string{
		"s:Code\n  s:Value \"s:Receiver\"\n  s:Subcode\n    s:Value \"" + subcode + "\"\n",
		"s:Reason\n  s:Text xml:lang=\"en\" " + fmt.Sprintf("%q\n", reason),
	}
	if detail != "" {
		blocks = append(blocks, nest("s:Detail", detail))
	}
	return nest("s:Fault", blocks...)
}

// nest is a tree as servicetest writes one: a line, and the blocks that are inside, two
// spaces further in.
func nest(line string, blocks ...string) string {
	var b strings.Builder
	b.WriteString(line + "\n")
	for _, block := range blocks {
		for inside := range strings.Lines(block) {
			b.WriteString("  " + inside)
		}
	}
	return b.String()
}

// subscriptionPath asks for a pull point, and gives the path of its address.
func (l *lab) subscriptionPath(t testing.TB, operation string) string {
	t.Helper()
	reply := l.server.Post(t, "viewer", path, operation)
	address, ok := strings.CutPrefix(soap.Text(reply.Body, "SubscriptionReference/Address"), "http://127.0.0.1:8081/")
	if !ok || !strings.HasPrefix(address, "onvif/subscription/") {
		t.Fatalf("%s\nis answered\n%s", operation, reply.Raw)
	}
	return "/" + address
}

const (
	createPullPoint = "<tev:CreatePullPointSubscription/>"
	capabilities    = `tev:Capabilities MaxNotificationProducers="10" MaxPullPoints="10" PersistentNotificationStorage="false" ` +
		"WSPausableSubscriptionManagerInterfaceSupport=\"false\" WSPullPointSupport=\"true\" WSSubscriptionPolicySupport=\"false\"\n"
	// The part of a reply that has the address of a new subscription.
	subscriptionReference = "SubscriptionReference\n    wsa:Address \"http://127.0.0.1:8081/onvif/subscription/ID\"\n"

	// The topics of a wstop:TopicSet, below their roots: what is there is in no namespace.
	alarmTopic = "      {}MotionAlarm wstop:topic=\"true\"\n        tt:MessageDescription IsProperty=\"true\"\n" +
		"          tt:Source\n            tt:SimpleItemDescription Name=\"Source\" Type=\"tt:ReferenceToken\"\n" +
		"          tt:Data\n            tt:SimpleItemDescription Name=\"State\" Type=\"xs:boolean\"\n"
	crossedTopic = "      {}LineDetector\n        {}Crossed wstop:topic=\"true\"\n          tt:MessageDescription\n" +
		"            tt:Source\n" +
		"              tt:SimpleItemDescription Name=\"VideoSourceConfigurationToken\" Type=\"tt:ReferenceToken\"\n" +
		"              tt:SimpleItemDescription Name=\"VideoAnalyticsConfigurationToken\" Type=\"tt:ReferenceToken\"\n" +
		"              tt:SimpleItemDescription Name=\"Rule\" Type=\"xs:string\"\n" +
		"            tt:Data\n              tt:SimpleItemDescription Name=\"ObjectId\" Type=\"xs:integer\"\n"
	inputTopic = "      {}Trigger\n        {}DigitalInput wstop:topic=\"true\"\n          tt:MessageDescription IsProperty=\"true\"\n" +
		"            tt:Source\n              tt:SimpleItemDescription Name=\"InputToken\" Type=\"tt:ReferenceToken\"\n" +
		"            tt:Data\n              tt:SimpleItemDescription Name=\"LogicalState\" Type=\"xs:boolean\"\n"
)

// propertiesTree is the reply to GetEventProperties, with the roots of the topics.
func propertiesTree(roots string) string {
	return "tev:GetEventPropertiesResponse\n" +
		"  tev:TopicNamespaceLocation \"http://www.onvif.org/onvif/ver10/topics/topicns.xml\"\n" +
		"  wsnt:FixedTopicSet \"true\"\n  wstop:TopicSet\n" + roots +
		"  wsnt:TopicExpressionDialect \"" + concrete + "\"\n  wsnt:TopicExpressionDialect \"" + concreteSet + "\"\n" +
		"  tev:MessageContentFilterDialect \"" + itemFilter + "\"\n" +
		"  tev:MessageContentSchemaLocation \"http://www.onvif.org/onvif/ver10/schema/onvif.xsd\"\n"
}

// alarm is the tree of a message on motion, as the property is at a date.
func alarm(date, operation, state string) string {
	return "wsnt:NotificationMessage\n  wsnt:Topic Dialect=\"" + concrete + "\" \"tns1:VideoSource/MotionAlarm\"\n" +
		"  wsnt:Message\n    tt:Message PropertyOperation=\"" + operation + "\" UtcTime=\"" + date + "\"\n" +
		"      tt:Source\n        tt:SimpleItem Name=\"Source\" Value=\"video\"\n" +
		"      tt:Data\n        tt:SimpleItem Name=\"State\" Value=\"" + state + "\"\n"
}

// exchange is a request, and its answer: its action and its tree, and what the client of
// onvif/v2 reads.
type exchange struct {
	manager bool // it is sent to the address of a pull point, and not to the service
	request string
	action  string
	tree    string
	call    func(t *testing.T, c *networking.Client, manager string)
}

// call asks through the client of onvif/v2, and looks at what it reads.
func call[Q, R any](ask func(context.Context, *networking.Client, Q) (R, error), request func(manager string) Q, right func(R) bool) func(*testing.T, *networking.Client, string) {
	return func(t *testing.T, c *networking.Client, manager string) {
		t.Helper()
		reply, err := ask(t.Context(), c, request(manager))
		if err != nil {
			t.Fatal(err)
		}
		if !right(reply) {
			t.Errorf("the client reads %+v", reply)
		}
	}
}

func anything[R any](R) bool { return true }

// exchanges has every operation of the two parts, with the prefix of its namespace.
func exchanges() map[string]exchange {
	const (
		eventPort   = "http://www.onvif.org/ver10/events/wsdl/EventPortType/"
		pullPort    = "http://www.onvif.org/ver10/events/wsdl/PullPointSubscription/"
		producer    = "http://docs.oasis-open.org/wsn/bw-2/NotificationProducer/"
		manager     = "http://docs.oasis-open.org/wsn/bw-2/SubscriptionManager/"
		oneMinute   = "2010-06-01T12:01:00.000Z"
		fiveMinutes = "2010-06-01T12:05:00.000Z"
	)
	five := client.AbsoluteOrRelativeTimeType("PT5M")
	return map[string]exchange{
		"tev:GetServiceCapabilities": {
			request: "<tev:GetServiceCapabilities/>",
			action:  eventPort + "GetServiceCapabilitiesResponse",
			tree:    nest("tev:GetServiceCapabilitiesResponse", capabilities),
			call: call(client.Call_GetServiceCapabilities, func(string) client.GetServiceCapabilities { return client.GetServiceCapabilities{} },
				func(r client.GetServiceCapabilitiesResponse) bool {
					return bool(r.Capabilities.WSPullPointSupport) && r.Capabilities.MaxPullPoints == 10
				}),
		},
		"tev:GetEventProperties": {
			request: "<tev:GetEventProperties/>",
			action:  eventPort + "GetEventPropertiesResponse",
			tree:    propertiesTree("    tns1:VideoSource\n" + alarmTopic + "    tns1:RuleEngine\n" + crossedTopic),
			call: call(client.Call_GetEventProperties, func(string) client.GetEventProperties { return client.GetEventProperties{} },
				func(r client.GetEventPropertiesResponse) bool { return bool(r.FixedTopicSet) }),
		},
		"tev:CreatePullPointSubscription": {
			request: `<tev:CreatePullPointSubscription><tev:Filter><wsnt:TopicExpression Dialect="` + concreteSet + `">tns1:VideoSource//.</wsnt:TopicExpression>` +
				`</tev:Filter><tev:InitialTerminationTime>PT5M</tev:InitialTerminationTime><tev:SubscriptionPolicy/></tev:CreatePullPointSubscription>`,
			action: eventPort + "CreatePullPointSubscriptionResponse",
			tree: nest("tev:CreatePullPointSubscriptionResponse", "tev:"+strings.ReplaceAll(subscriptionReference, "    ", "  "),
				"wsnt:CurrentTime \""+began+"\"\nwsnt:TerminationTime \""+fiveMinutes+"\"\n"),
			call: call(client.Call_CreatePullPointSubscription, func(string) client.CreatePullPointSubscription {
				return client.CreatePullPointSubscription{InitialTerminationTime: &five}
			}, func(r client.CreatePullPointSubscriptionResponse) bool {
				return strings.HasPrefix(string(r.SubscriptionReference.Address), "http://127.0.0.1:8081/onvif/subscription/") &&
					r.TerminationTime == fiveMinutes
			}),
		},
		"tev:PullMessages": {
			manager: true,
			request: "<tev:PullMessages><tev:Timeout>PT30S</tev:Timeout><tev:MessageLimit>10</tev:MessageLimit></tev:PullMessages>",
			action:  pullPort + "PullMessagesResponse",
			tree: nest("tev:PullMessagesResponse", "tev:CurrentTime \""+began+"\"\ntev:TerminationTime \""+oneMinute+"\"\n",
				alarm(began, "Initialized", "true")),
			call: call(client.Call_PullMessages, func(manager string) client.PullMessages {
				return client.PullMessages{To: manager, Timeout: "PT30S", MessageLimit: 10}
			}, func(r client.PullMessagesResponse) bool {
				return len(r.NotificationMessage) == 1 && r.NotificationMessage[0].Topic.TopicKinds == "tns1:VideoSource/MotionAlarm"
			}),
		},
		"tev:SetSynchronizationPoint": {
			manager: true,
			request: "<tev:SetSynchronizationPoint/>",
			action:  pullPort + "SetSynchronizationPointResponse",
			tree:    "tev:SetSynchronizationPointResponse\n",
			call: call(client.Call_SetSynchronizationPoint, func(manager string) client.SetSynchronizationPoint {
				return client.SetSynchronizationPoint{To: manager}
			}, anything),
		},
		"wsnt:Subscribe": {
			request: "<wsnt:Subscribe><wsnt:ConsumerReference><wsa:Address>" + consumerURL + "</wsa:Address></wsnt:ConsumerReference></wsnt:Subscribe>",
			action:  producer + "SubscribeResponse",
			tree: nest("wsnt:SubscribeResponse", "wsnt:"+strings.ReplaceAll(subscriptionReference, "    ", "  "),
				"wsnt:CurrentTime \""+began+"\"\nwsnt:TerminationTime \""+oneMinute+"\"\n"),
			call: call(client.Call_Subscribe, func(string) client.Subscribe {
				return client.Subscribe{ConsumerReference: client.EndpointReferenceType{Address: consumerURL}, InitialTerminationTime: "PT1M"}
			}, func(r client.SubscribeResponse) bool { return r.TerminationTime == oneMinute }),
		},
		"wsnt:Renew": {
			manager: true,
			request: "<wsnt:Renew><wsnt:TerminationTime>PT5M</wsnt:TerminationTime></wsnt:Renew>",
			action:  manager + "RenewResponse",
			tree: nest("wsnt:RenewResponse",
				"wsnt:TerminationTime \""+fiveMinutes+"\"\nwsnt:CurrentTime \""+began+"\"\n"),
			call: call(client.Call_Renew, func(manager string) client.Renew { return client.Renew{To: manager, TerminationTime: "PT5M"} },
				func(r client.RenewResponse) bool { return r.TerminationTime == fiveMinutes }),
		},
		"wsnt:Unsubscribe": {
			manager: true,
			request: "<wsnt:Unsubscribe/>",
			action:  manager + "UnsubscribeResponse",
			tree:    "wsnt:UnsubscribeResponse\n",
			call: call(client.Call_Unsubscribe, func(manager string) client.Unsubscribe { return client.Unsubscribe{To: manager} },
				anything),
		},
	}
}

// Every operation, whole.
func TestReplies(t *testing.T) {
	all := exchanges()
	if got, want := slices.Sorted(maps.Keys(all)), operations(t); !slices.Equal(got, want) {
		t.Fatalf("the exchanges are %q, and the operations %q", got, want)
	}
	for name, x := range all {
		t.Run(name, func(t *testing.T) {
			inABubble(t, func(t *testing.T, l *lab) {
				to := path
				if x.manager {
					to = l.subscriptionPath(t, createPullPoint)
				}
				l.answers(t, to, x.request, x.action, x.tree)
				// Again on a subscription of its own: one is closed once.
				manager := l.subscriptionPath(t, createPullPoint)
				x.call(t, l.server.Client(t, "viewer"), "http://127.0.0.1:8081"+manager)
			})
		})
	}
}

// operations are those of the two tables, sorted, each with the prefix of its namespace.
func operations(t testing.TB) []string {
	t.Helper()
	cam := servicetest.Camera(t)
	prefixes := map[string]string{ns.Event: "tev:", ns.WSNT: "wsnt:"}
	var all []string
	for _, service := range event.New(cam, events.New(cam, builtin(t, "steady")), http.DefaultClient) {
		for name := range service.Operations {
			all = append(all, prefixes[service.Namespace]+name)
		}
	}
	slices.Sort(all)
	return all
}

// The functions of the event service that Profile S v1.3 wants of a device, section 7.7.3.
// Three of them are no operation of ours: the tests that show them are named beside.
func TestMandatoryFunctions(t *testing.T) {
	mandatory := map[string]string{
		"Notify":                      "TestNotify",
		"Subscribe":                   "wsnt:Subscribe",
		"Renew":                       "wsnt:Renew",
		"Unsubscribe":                 "wsnt:Unsubscribe",
		"SetSynchronizationPoint":     "tev:SetSynchronizationPoint",
		"CreatePullPointSubscription": "tev:CreatePullPointSubscription",
		"PullMessages":                "tev:PullMessages",
		"GetEventProperties":          "tev:GetEventProperties",
		"TopicFilter":                 "TestTopicFilter",
		"MessageContentFilter":        "TestMessageContentFilter",
	}
	tests := map[string]func(*testing.T){
		"TestNotify": TestNotify, "TestTopicFilter": TestTopicFilter, "TestMessageContentFilter": TestMessageContentFilter,
	}
	wanted := []string{"tev:GetServiceCapabilities"} // of ONVIF Core section 8.1.2.3
	for function, by := range mandatory {
		if _, isTest := tests[by]; !isTest {
			if _, name, _ := strings.Cut(by, ":"); name != function {
				t.Errorf("%s is said to be shown by %s", function, by)
			}
			wanted = append(wanted, by)
		}
	}
	slices.Sort(wanted)
	if have := operations(t); !slices.Equal(have, wanted) {
		t.Errorf("the operations are %q, want %q", have, wanted)
	}
}

// Who may ask for what: all is READ_MEDIA in ONVIF Core sections 9.1 to 9.7, which a User
// has and a client without a login has not, but for the capabilities, PRE_AUTH in 9.8. No
// level is below that of a User, so the one below is that of nobody.
func TestAccess(t *testing.T) {
	inABubble(t, func(t *testing.T, l *lab) {
		for _, name := range operations(t) {
			// Without what it needs, or without its subscription.
			ask := func(user string) *servicetest.Reply { return l.server.Post(t, user, path, "<"+name+"/>") }
			reply := ask("viewer")
			if _, subcodes := reply.Fault(); reply.Body == nil || slices.Contains(subcodes, "ter:NotAuthorized") {
				t.Errorf("%s: a user is refused: %s", name, reply.Raw)
			}
			if reply := ask("stranger"); reply.Status == http.StatusOK && name != "tev:GetServiceCapabilities" {
				t.Errorf("%s: a stranger is answered %s", name, reply.Raw)
			}
			want := http.StatusUnauthorized
			if name == "tev:GetServiceCapabilities" {
				want = http.StatusOK
			}
			if reply := ask(""); reply.Status != want {
				t.Errorf("%s: without a login, the status is %d: %s", name, reply.Status, reply.Raw)
			}
		}
	})
}

// What is said of the service elsewhere is what it says of itself, and the two parts go in
// one handler with another service.
func TestOffered(t *testing.T) {
	inABubble(t, func(t *testing.T, l *lab) {
		offered := event.Offered()
		if offered.Namespace != ns.Event || offered.Path != "event_service" || offered.Category != "Events" {
			t.Errorf("the service is %+v", offered)
		}
		type legacyReply struct {
			XMLName xml.Name              `xml:"tds:GetCapabilitiesResponse"`
			Events  struct{ Content any } `xml:"tds:Capabilities"`
		}
		type servicesReply struct {
			XMLName xml.Name `xml:"tds:GetServicesResponse"`
			Service struct {
				Namespace    string                `xml:"tds:Namespace"`
				Address      string                `xml:"tds:XAddr"`
				Capabilities struct{ Content any } `xml:"tds:Capabilities"`
				Version      struct {
					Major int `xml:"tt:Major"`
					Minor int `xml:"tt:Minor"`
				} `xml:"tds:Version"`
			} `xml:"tds:Service"`
		}
		address := l.cam.ServiceURL(offered.Path)
		var legacy legacyReply
		legacy.Events.Content = offered.Legacy(address)
		var services servicesReply
		services.Service.Namespace, services.Service.Address = offered.Namespace, address
		services.Service.Capabilities.Content = offered.Capabilities
		server := servicetest.Serve(t, l.cam, append(l.services, soap.Service{Namespace: ns.Device, Operations: map[string]soap.Operation{
			"GetCapabilities": {Access: soap.PreAuth, Handle: func(context.Context, *soap.Request) (any, error) { return legacy, nil }},
			"GetServices":     {Access: soap.PreAuth, Handle: func(context.Context, *soap.Request) (any, error) { return services, nil }},
		}})...)
		if got, want := server.Post(t, "", path, "<tds:GetCapabilities/>").Tree(), `tds:GetCapabilitiesResponse
  tds:Capabilities
    tt:Events
      tt:XAddr "http://127.0.0.1:8081/onvif/event_service"
      tt:WSSubscriptionPolicySupport "false"
      tt:WSPullPointSupport "true"
      tt:WSPausableSubscriptionManagerInterfaceSupport "false"
`; got != want {
			t.Errorf("the legacy capabilities are\n%swant\n%s", got, want)
		}
		if got, want := server.Post(t, "", path, "<tds:GetServices/>").Tree(), nest("tds:GetServicesResponse", nest("tds:Service",
			"tds:Namespace \"http://www.onvif.org/ver10/events/wsdl\"\ntds:XAddr \"http://127.0.0.1:8081/onvif/event_service\"\n",
			nest("tds:Capabilities", capabilities), "tds:Version\n  tt:Major \"0\"\n  tt:Minor \"0\"\n")); got != want {
			t.Errorf("the services are\n%swant\n%s", got, want)
		}
	})
}

// A camera tells of the topics that its policy can give events of, and of no other.
func TestTopicsOfAPolicy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start(t, "front-door").answers(t, path, "<tev:GetEventProperties/>",
			"http://www.onvif.org/ver10/events/wsdl/EventPortType/GetEventPropertiesResponse", propertiesTree(
				"    tns1:VideoSource\n"+alarmTopic+"    tns1:RuleEngine\n"+crossedTopic+"    tns1:Device\n"+inputTopic))
	})
}

// Topics share the elements that their paths have alike, whatever their order. No policy has
// two of one root yet.
func TestTopicSet(t *testing.T) {
	document, err := soap.WriteMessage(soap.Addressing{}, event.TopicSet([]events.Topic{
		{Path: "tns1:A/B/C", Property: true}, {Path: "tns1:B"}, {Path: "tns1:A/B/D"}, {Path: "tns1:A/B"},
	}))
	if err != nil {
		t.Fatal(err)
	}
	topic := func(line, property string) string {
		return nest(line+" wstop:topic=\"true\"", nest("tt:MessageDescription"+property, "tt:Source\ntt:Data\n"))
	}
	want := nest("wstop:TopicSet",
		nest("tns1:A", topic("{}B", "")+nest("", topic("{}C", " IsProperty=\"true\""), topic("{}D", ""))[1:]),
		topic("tns1:B", ""))
	if got := (notification{raw: document}).envelope(t).Tree(); got != want {
		t.Errorf("the topics are\n%swant\n%s", got, want)
	}
}

// The pull point of the sdk of onvif/v2, which is what cams-agent has.
func TestSDK(t *testing.T) {
	inABubble(t, func(t *testing.T, l *lab) {
		profile, ok := sdk.NewProfileS(l.server.Client(t, "viewer"))
		if !ok {
			t.Fatal("no Profile S")
		}
		pullPoint := profile.NewPullPoint(30*time.Second, 10)
		if err := pullPoint.Subscribe(t.Context()); err != nil {
			t.Fatal(err)
		}
		var got []string
		for range 3 {
			all, err := pullPoint.Pull(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			for _, n := range all {
				got = append(got, fmt.Sprintf("%s %s %s %v", n.UtcTime, n.Topic, n.Operation, n.Data))
			}
		}
		if err := pullPoint.Unsubscribe(t.Context()); err != nil {
			t.Fatal(err)
		}
		want := []string{
			"2010-06-01T12:00:00.000Z tns1:VideoSource/MotionAlarm Initialized [{State true}]",
			"2010-06-01T12:00:02.000Z tns1:RuleEngine/LineDetector/Crossed  [{ObjectId " + l.object(t, 2*time.Second) + "}]",
			"2010-06-01T12:00:04.000Z tns1:VideoSource/MotionAlarm Changed [{State false}]",
		}
		if !slices.Equal(got, want) {
			t.Errorf("the sdk pulls\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	})
}

// object is the identifier of what crosses the line that long after the bubble began.
func (l *lab) object(t testing.TB, since time.Duration) string {
	t.Helper()
	p := builtin(t, "steady")
	at := time.Date(2000, time.January, 1, 0, 0, 0, 0, time.UTC).Add(since)
	for _, a := range p.Active(l.cam.Name(), at) {
		if a.Crossing().Equal(at) {
			return fmt.Sprint(a.ID)
		}
	}
	t.Fatalf("nothing crosses after %v", since)
	return ""
}

// What makes of a request whatever a client likes is answered, and leaves no more than it
// may. Each run asks for one thing twice, for the service then for a subscription.
func FuzzRequest(f *testing.F) {
	names := operations(f)
	for name, x := range exchanges() {
		_, inside, _ := strings.Cut(strings.TrimSuffix(x.request, "</"+name+">"), ">")
		f.Add(uint(slices.Index(names, name)), inside)
	}
	create, subscribe := uint(slices.Index(names, "tev:CreatePullPointSubscription")), uint(slices.Index(names, "wsnt:Subscribe"))
	f.Add(create, `<tev:Filter><far:a xmlns:far="urn:far"/></tev:Filter>`)
	f.Add(create, `<tev:Filter><wsnt:MessageContent Dialect="`+itemFilter+`">boolean(//tt:SimpleItem[@Name="State"])</wsnt:MessageContent></tev:Filter>`)
	f.Add(create, `<tev:SubscriptionPolicy><far:a xmlns:far="urn:far"/></tev:SubscriptionPolicy>`)
	f.Add(create, `<tev:InitialTerminationTime xmlns:i="http://www.w3.org/2001/XMLSchema-instance" i:nil="1"/>`)
	f.Add(subscribe, `<wsnt:ConsumerReference><wsa:Address>https://a.invalid</wsa:Address><wsa:ReferenceParameters/></wsnt:ConsumerReference>`)
	f.Add(uint(slices.Index(names, "wsnt:Renew")), `<wsnt:TerminationTime>2030-01-01T00:00:00Z</wsnt:TerminationTime>`)
	p := builtin(f, "steady")
	f.Fuzz(func(t *testing.T, n uint, inside string) {
		cam := servicetest.Camera(t)
		broker := events.New(cam, p)
		handler := soap.NewHandler(device.Guard(cam), true, event.New(cam, broker, servicetest.Listen(t, &consumer{t: t}))...)
		subscription, err := broker.PullPoint(nil, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		envelope := `<s:Envelope`
		for _, a := range ns.Declarations() {
			envelope += fmt.Sprintf(" %s=%q", a.Name.Local, a.Value)
		}
		name := names[n%uint(len(names))]
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond) // for a pull that waits
		defer cancel()
		for _, path := range []string{path, "/onvif/subscription/" + subscription.ID()} {
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, path,
				strings.NewReader(envelope+"><s:Body><"+name+">"+inside+"</"+name+"></s:Body></s:Envelope>"))
			r.Header.Set("Content-Type", "application/soap+xml")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			doc := etree.NewDocument()
			if err := doc.ReadFromBytes(w.Body.Bytes()); err != nil || doc.Root() == nil {
				if w.Code == http.StatusRequestEntityTooLarge || ctx.Err() != nil {
					continue
				}
				t.Fatalf("%v: status %d, %s", err, w.Code, w.Body)
			}
			// What panics, or fails, is answered so, and no refusal of the service is.
			reply := &servicetest.Reply{Status: w.Code, Body: doc.FindElement("Envelope/Body/*")}
			if role, subcodes := reply.Fault(); role == "Receiver" && slices.Equal(subcodes, []string{"ter:Action"}) && ctx.Err() == nil {
				t.Fatalf("%s with %q\nis answered %s", name, inside, w.Body)
			}
		}
		left := 0
		for left <= events.MaxSubscriptions {
			if _, err := broker.PullPoint(nil, time.Minute); err != nil {
				break
			}
			left++
		}
		if least := events.MaxSubscriptions - 3; left < least || left > events.MaxSubscriptions {
			t.Errorf("after %s with %q, there is room for %d subscriptions", name, inside, left)
		}
		stopped, stop := context.WithCancel(t.Context())
		stop()
		broker.Run(stopped) // which ends the pushes
	})
}
