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

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/beevik/etree"
	"github.com/ontavu/cams-mock/internal/config"
	"github.com/ontavu/cams-mock/internal/events"
	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/scene"
	"github.com/ontavu/onvif/v2/event"
	"github.com/ontavu/onvif/v2/media"
	"github.com/ontavu/onvif/v2/sdk"
	"github.com/ontavu/onvif/v2/xsd/onvif"
)

// The topics of the events.
const (
	alarm    = "tns1:VideoSource/MotionAlarm"
	crossing = "tns1:RuleEngine/LineDetector/Crossed"
	input    = "tns1:Device/Trigger/DigitalInput"
)

// happening is an event as a client is told of it.
type happening struct{ at, topic, operation, data string }

// happenings are those of a Notify, of an answer to PullMessages, or of a document of the
// metadata.
func happenings(t testing.TB, root *etree.Element) (all []happening) {
	t.Helper()
	for _, n := range root.FindElements(".//NotificationMessage") {
		message, item := n.FindElement("Message/Message"), n.FindElement("Message/Message/Data/SimpleItem")
		if message == nil || item == nil {
			t.Fatalf("an event without its data in %s", textOf(t, root))
		}
		all = append(all, happening{at: message.SelectAttrValue("UtcTime", ""), topic: strings.TrimSpace(n.SelectElement("Topic").Text()),
			operation: message.SelectAttrValue("PropertyOperation", ""),
			data:      item.SelectAttrValue("Name", "") + "=" + item.SelectAttrValue("Value", "")})
	}
	return all
}

func textOf(t testing.TB, root *etree.Element) string {
	t.Helper()
	text, err := etree.NewDocumentWithRoot(root.Copy()).WriteToString()
	if err != nil {
		t.Fatal(err)
	}
	return text
}

func parse(t testing.TB, text string) *etree.Element {
	t.Helper()
	document := etree.NewDocument()
	if err := document.ReadFromString(text); err != nil {
		t.Fatalf("%v: %s", err, text)
	}
	return document.Root()
}

// next takes what comes on a channel.
func next[T any](t testing.TB, from <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-from:
		return v
	case <-time.After(patience):
		t.Fatalf("no %s in %v", what, patience)
		panic("unreachable")
	}
}

// consumer is what the notifications of a Subscribe are sent to. It says that it has each,
// unless the test has it do something else.
type consumer struct {
	address  string
	notifies chan string
}

func consume(t testing.TB, answer http.HandlerFunc) *consumer {
	t.Helper()
	c := &consumer{notifies: make(chan string, 1<<10)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		text, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("a notification is cut: %v", err)
		}
		// The client of the program asks for no compression, which the default one does. This
		// stands for the whole client, whose bounds are held by the tests of the event service.
		if asked := r.Header.Values("Accept-Encoding"); len(asked) > 0 {
			t.Errorf("a notification asks for %q: it is not sent by the client of the program", asked)
		}
		select {
		case c.notifies <- string(text):
		default: // the test has seen enough
		}
		if answer != nil {
			answer(w, r)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	c.address = server.URL + "/notify"
	return c
}

// envelope is a request without a login. The prefixes are those of the package ns.
func envelope(operation string) string {
	var b strings.Builder
	b.WriteString("<s:Envelope")
	for _, a := range ns.Declarations() {
		fmt.Fprintf(&b, " %s=%q", a.Name.Local, a.Value)
	}
	b.WriteString("><s:Body>" + operation + "</s:Body></s:Envelope>")
	return b.String()
}

// caller is a client of the cameras that ask for no login, for what the one of onvif/v2 has
// no word for.
type caller struct{ *http.Client }

func newCaller(t testing.TB) caller {
	t.Helper()
	// As many calls at once to a camera as it has subscriptions, each on a connection kept.
	transport := &http.Transport{MaxIdleConnsPerHost: events.MaxSubscriptions}
	t.Cleanup(transport.CloseIdleConnections)
	return caller{&http.Client{Transport: transport, Timeout: patience}}
}

// call gives the element in the Body of the answer.
func (c caller) call(ctx context.Context, address, operation string) (*etree.Element, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, address, strings.NewReader(envelope(operation)))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/soap+xml")
	response, err := c.Do(request)
	if err != nil {
		return nil, err
	}
	document := etree.NewDocument()
	_, err = document.ReadFrom(response.Body)
	if err := errors.Join(err, response.Body.Close()); err != nil {
		return nil, err
	}
	body := document.FindElement("Envelope/Body/*")
	if body == nil {
		return nil, fmt.Errorf("status %d, and no body", response.StatusCode)
	}
	return body, nil
}

// ask is call for what has an answer, be it a fault.
func (c caller) ask(t testing.TB, address, operation string) *etree.Element {
	t.Helper()
	body, err := c.call(t.Context(), address, operation)
	if err != nil {
		t.Fatalf("%s: %v", operation, err)
	}
	return body
}

// subscribe asks for a pull point, or for notifications, and gives the address to go on with.
func (c caller) subscribe(t testing.TB, address, operation string) string {
	t.Helper()
	reply := c.ask(t, address, operation)
	manager := reply.FindElement("SubscriptionReference/Address")
	if manager == nil {
		t.Fatalf("%s is answered %s", operation, textOf(t, reply))
	}
	return manager.Text()
}

// subcodes are those of a fault, from the general to the particular; none for another answer.
func subcodes(body *etree.Element) (all []string) {
	for _, e := range body.FindElements("Code//Subcode/Value") {
		all = append(all, e.Text())
	}
	return all
}

const createPullPoint = "<tev:CreatePullPointSubscription/>"

func subscribeTo(address string) string {
	return "<wsnt:Subscribe><wsnt:ConsumerReference><wsa:Address>" + address + "</wsa:Address></wsnt:ConsumerReference></wsnt:Subscribe>"
}

func pull(timeout string) string {
	return "<tev:PullMessages><tev:Timeout>" + timeout + "</tev:Timeout><tev:MessageLimit>100</tev:MessageLimit></tev:PullMessages>"
}

// tellEvents has the metadata of a camera tell of its events too, those of a filter if any.
func tellEvents(filter string) string {
	return `<trt:SetMetadataConfiguration><trt:Configuration token="metadata"><tt:Name>metadata</tt:Name><tt:UseCount>3</tt:UseCount>` +
		"<tt:Events>" + filter + "</tt:Events><tt:Analytics>true</tt:Analytics>" +
		"<tt:Multicast><tt:Address><tt:Type>IPv4</tt:Type><tt:IPv4Address>0.0.0.0</tt:IPv4Address></tt:Address><tt:Port>0</tt:Port><tt:TTL>0</tt:TTL>" +
		"<tt:AutoStart>false</tt:AutoStart></tt:Multicast><tt:SessionTimeout>PT60S</tt:SessionTimeout></trt:Configuration>" +
		"<trt:ForcePersistence>true</trt:ForcePersistence></trt:SetMetadataConfiguration>"
}

func onTopic(topic string) string {
	return `<tt:Filter><wsnt:TopicExpression Dialect="http://docs.oasis-open.org/wsn/t-1/TopicExpression/Concrete">` + topic +
		"</wsnt:TopicExpression></tt:Filter>"
}

// crossingOf is what crosses the line of a camera at a time, by its policy alone.
func crossingOf(t testing.TB, policy *scene.Policy, camera, at string) happening {
	t.Helper()
	date, err := time.Parse(time.RFC3339, at)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range policy.Active(camera, date) {
		if a.Crossing().Equal(date) {
			return happening{at, crossing, "", "ObjectId=" + strconv.FormatUint(uint64(a.ID), 10)}
		}
	}
	t.Fatalf("nothing crosses the line of %s at %s", camera, at)
	return happening{}
}

// way is one of those in which a client is told of the events of a camera.
type way struct {
	next func(testing.TB) []happening // those that come next, one at least
	all  []happening                  // those that have come
}

// until gives the first event that is one, among those that have come and those to come.
func (w *way) until(t testing.TB, is func(happening) bool) happening {
	t.Helper()
	for i, begun := 0, time.Now(); time.Since(begun) < patience; i++ {
		if i == len(w.all) {
			w.all = append(w.all, w.next(t)...)
		}
		if is(w.all[i]) {
			return w.all[i]
		}
	}
	t.Fatalf("not after %v, and these have come: %v", patience, w.all)
	return happening{}
}

// byPull, byNotify and byMetadata are the ways that there are.
func byPull(pulls *sdk.PullPoint) *way {
	return &way{next: func(t testing.TB) (all []happening) {
		t.Helper()
		for begun := time.Now(); len(all) == 0; {
			if time.Since(begun) > patience {
				t.Fatalf("nothing to pull in %v", patience)
			}
			messages, err := pulls.Pull(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			for _, n := range messages {
				all = append(all, happening{n.UtcTime, n.Topic, n.Operation, n.Data[0].Name + "=" + n.Data[0].Value})
			}
		}
		return all
	}}
}

func byNotify(c *consumer) *way {
	return &way{next: func(t testing.TB) []happening {
		t.Helper()
		return happenings(t, parse(t, next(t, c.notifies, "notification")))
	}}
}

// byMetadata keeps in objects, if it is not nil, those of the document that it has read last.
func byMetadata(v *viewer, objects *[]string) *way {
	return &way{next: func(t testing.TB) (all []happening) {
		t.Helper()
		for len(all) == 0 {
			document := parse(t, next(t, v.documents, "document"))
			if objects != nil {
				*objects = nil
				for _, object := range document.FindElements(".//Object") {
					*objects = append(*objects, object.SelectAttrValue("ObjectId", ""))
				}
			}
			all = happenings(t, document)
		}
		return all
	}}
}

// What happens in front of a camera is what each way tells of it, down to the identifier of
// who crosses the line, which the metadata have the object of. It is of this camera alone,
// though another has the same policy.
func TestSameSceneEveryWay(t *testing.T) {
	cfg := configure(t, "", "front,events=steady", "back,events=steady", "hall,events=quiet")
	addresses := start(t, cfg)
	type witness struct {
		camera                 string
		pulls                  *sdk.PullPoint
		consumer               *consumer
		viewer                 *viewer
		pulled, notified, seen *way
		objects                []string // of the last document
	}
	var all []*witness
	for i, address := range addresses {
		c := connect(t, address)
		w := &witness{camera: cfg.Cameras[i].Name, pulls: c.NewPullPoint(patience/2, 100), consumer: consume(t, nil)}
		if err := w.pulls.Subscribe(t.Context()); err != nil {
			t.Fatal(err)
		}
		reply, err := event.Call_Subscribe(t.Context(), c.calls,
			event.Subscribe{ConsumerReference: event.EndpointReferenceType{Address: event.AttributedURIType(w.consumer.address)}})
		if err != nil {
			t.Fatal(err)
		}
		own := fmt.Sprintf("http://127.0.0.1:%d/onvif/subscription/", cfg.Cameras[i].HTTPPort)
		for _, manager := range []string{w.pulls.Manager(), string(reply.SubscriptionReference.Address)} {
			if !strings.HasPrefix(manager, own) {
				t.Errorf("%s: the address of a subscription is %q, want one below %s", w.camera, manager, own)
			}
		}
		told := onvif.MetadataConfiguration{ConfigurationEntity: onvif.ConfigurationEntity{Token: "metadata", Name: "metadata"},
			Analytics: true, SessionTimeout: "PT60S"} // with its Events, which are all of them
		if _, err := media.Call_SetMetadataConfiguration(t.Context(), c.calls, media.SetMetadataConfiguration{Configuration: told}); err != nil {
			t.Fatal(err)
		}
		w.viewer = view(t, streamURL(cfg, w.camera, "main"))
		w.pulled, w.notified, w.seen = byPull(w.pulls), byNotify(w.consumer), byMetadata(w.viewer, &w.objects)
		all = append(all, w)
	}

	// The state of the alarm comes first, whatever the way.
	for _, w := range all {
		for name, way := range map[string]*way{"a pull": w.pulled, "a Notify": w.notified, "the metadata": w.seen} {
			first := way.until(t, func(happening) bool { return true })
			if first.topic != alarm || first.operation != "Initialized" || w.camera == "hall" && first.data != "State=false" {
				t.Errorf("%s: %s begins with %+v", w.camera, name, first)
			}
		}
	}

	// The metadata came last, so the others have had what it tells.
	steady, _ := scene.Builtin("steady", time.UTC)
	for _, w := range all[:2] {
		seen := w.seen.until(t, func(h happening) bool { return h.topic == crossing })
		if want := crossingOf(t, steady, w.camera, seen.at); seen != want {
			t.Errorf("%s: the metadata tell %+v, want %+v", w.camera, seen, want)
		}
		if len(w.objects) != 1 || "ObjectId="+w.objects[0] != seen.data {
			t.Errorf("%s: %s crosses the line, and the metadata have the objects %q", w.camera, seen.data, w.objects)
		}
		for name, way := range map[string]*way{"a pull": w.pulled, "a Notify": w.notified} {
			if got := way.until(t, func(h happening) bool { return h.topic == crossing && h.at >= seen.at }); got != seen {
				t.Errorf("%s: %s has %+v, and the metadata %+v", w.camera, name, got, seen)
			}
		}
	}

	// Meanwhile nothing has happened to the third. The metadata may have the state again, for
	// the viewer that came.
	hall := all[2]
	if n := len(hall.consumer.notifies); n > 0 {
		t.Errorf("%d notifications come from a camera where nothing happens", n)
	}
	for n := len(hall.viewer.documents); n > 0; n-- {
		document := parse(t, <-hall.viewer.documents)
		happens := func(h happening) bool { return h.operation != "Initialized" || h.data != "State=false" }
		if slices.ContainsFunc(happenings(t, document), happens) || document.FindElement(".//Object") != nil {
			t.Errorf("a camera where nothing happens has %s", textOf(t, document))
		}
	}
	reply, err := event.Call_PullMessages(t.Context(), connect(t, addresses[2]).calls,
		event.PullMessages{To: hall.pulls.Manager(), Timeout: "PT0S", MessageLimit: 100})
	if err != nil || len(reply.NotificationMessage) > 0 {
		t.Errorf("a camera where nothing happens has %d events, %v", len(reply.NotificationMessage), err)
	}
}

// The connections to the consumers are kept from one notification to the next, as many as the
// cameras together have subscriptions. Here the consumer answers once it is called for all of
// them, so that each needs a connection of its own, however busy the machine is.
func TestConnectionsToConsumers(t *testing.T) {
	const cameras, all, times = 2, 2 * events.MaxSubscriptions, 3
	cfg := withoutLogin(t, "", fmt.Sprintf("lab,count=%d,events=quiet", cameras))
	start(t, cfg)
	type call struct {
		from   string // the address of its connection
		answer chan struct{}
	}
	calls := make(chan call)
	c := consume(t, func(w http.ResponseWriter, r *http.Request) {
		one := call{r.RemoteAddr, make(chan struct{})}
		select {
		case calls <- one:
		case <-r.Context().Done():
			return
		}
		select {
		case <-one.answer:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusNoContent)
	})
	ask := newCaller(t)
	var subscriptions []string
	for i := range all {
		at := fmt.Sprintf("http://127.0.0.1:%d/onvif/event_service", cfg.Cameras[i%cameras].HTTPPort)
		subscriptions = append(subscriptions, ask.subscribe(t, at, subscribeTo(c.address)))
	}
	connections := map[string]bool{}
	for i := range times {
		if i > 0 { // the first notifications come with the subscriptions
			for _, s := range subscriptions {
				ask.ask(t, s, "<tev:SetSynchronizationPoint/>")
			}
		}
		var under []call
		for range all {
			under = append(under, next(t, calls, "notification"))
		}
		for _, one := range under {
			connections[one.from] = true
			close(one.answer)
		}
	}
	// Were they counted for one camera, half would be closed each time, and others opened.
	if n, most := len(connections), all+all/2; n > most {
		t.Errorf("%d subscriptions, notified %d times, take %d connections, want about %d and at most %d", all, times, n, all, most)
	}
}

// policies are those of the file: gate has every topic, and busy a crossing each second.
const policies = `{"policies": {
	"gate": {"activities": [
		{"kind": "vehicle", "lasts": "4s", "when": [{"per_hour": 10}]},
		{"kind": "digital-input", "lasts": "1s", "when": [{"every": "30m"}]}]},
	"busy": {"activities": [{"kind": "vehicle", "lasts": "400ms", "when": [{"every": "1s"}]}]}}}`

// withoutLogin is configure for cameras that ask for no login.
func withoutLogin(t testing.TB, file string, cameras ...string) *config.Config {
	t.Helper()
	cfg := configure(t, file, cameras...)
	cfg.InsecureNoAuth, cfg.Password = true, ""
	return cfg
}

// The hours of a policy are those of the zone of the cameras, for one built in as for one of
// the file, unless it names a zone of its own.
func TestPoliciesZone(t *testing.T) {
	const noon = `"activities": [{"kind": "vehicle", "lasts": "1m", "when": [{"from": "12:00", "to": "13:00", "every": "10m"}]}]`
	cfg := configure(t, `{"policies": {"noon": {`+noon+`}, "japan": {"timezone": "Asia/Tokyo", `+noon+`}}}`,
		"a,events=front-door", "b,events=noon", "c,events=japan")
	cfg.Zone = time.FixedZone("UTC+12", 12*3600)
	policies, err := policiesOf(cfg)
	if err != nil {
		t.Fatal(err)
	}
	week := time.Date(2026, time.January, 5, 0, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		zone     *time.Location
		from, to int // the hours in which all starts, in that zone
	}{
		"front-door": {cfg.Zone, 8, 20},
		"noon":       {cfg.Zone, 12, 13},
		"japan":      {time.FixedZone("UTC+9", 9*3600), 12, 13},
	} {
		policy, seen := policies[name], 0
	days:
		for at := week; at.Before(week.AddDate(0, 0, 7)); at = policy.Next("a", at) {
			for _, a := range policy.Active("a", at) {
				seen++
				if start := a.Start.In(tc.zone); start.Hour() < tc.from || start.Hour() >= tc.to {
					t.Errorf("%s: something starts at %v, want between %d and %d h", name, start, tc.from, tc.to)
					break days
				}
			}
		}
		if seen == 0 {
			t.Errorf("%s: nothing happens in a week", name)
		}
	}
}

// Each camera tells of the topics of its own policy, takes a filter on them alone, and has
// its subscriptions to itself. Its addresses are on the host that is advertised.
func TestEventsOfEachPolicy(t *testing.T) {
	cfg := withoutLogin(t, policies, "gate,events=gate", "road,events=steady", "hall,events=quiet")
	cfg.Advertise = "2001:db8::7"
	addresses, ask := start(t, cfg), newCaller(t)
	topics := [][]string{{alarm, crossing, input}, {alarm, crossing}, {alarm}}
	var managers []string // the path of a pull point of each
	for i, c := range cfg.Cameras {
		here := fmt.Sprintf("http://127.0.0.1:%d", c.HTTPPort)
		advertised := fmt.Sprintf("http://[2001:db8::7]:%d", c.HTTPPort)
		if want := advertised + "/onvif/device_service"; addresses[i] != want {
			t.Errorf("%s is at %s, want %s", c.Name, addresses[i], want)
		}
		offered := map[string]string{} // the address of each service, by its namespace
		for _, s := range ask.ask(t, here+"/onvif/device_service", "<tds:GetServices><tds:IncludeCapability>false</tds:IncludeCapability></tds:GetServices>").FindElements("Service") {
			offered[s.FindElement("Namespace").Text()] = s.FindElement("XAddr").Text()
		}
		if want := advertised + "/onvif/event_service"; offered[ns.Event] != want {
			t.Errorf("%s has the services %v, want that of the events at %s", c.Name, offered, want)
		}

		var tells []string
		properties := ask.ask(t, here+"/onvif/event_service", "<tev:GetEventProperties/>")
		for _, topic := range properties.FindElements("TopicSet//[@wstop:topic='true']") {
			path := topic.Tag
			for e := topic.Parent(); e.Tag != "TopicSet"; e = e.Parent() {
				path = e.Tag + "/" + path
			}
			tells = append(tells, "tns1:"+path)
		}
		slices.Sort(tells)
		if want := slices.Sorted(slices.Values(topics[i])); !slices.Equal(tells, want) {
			t.Errorf("%s tells of the topics %q, want %q", c.Name, tells, want)
		}
		for _, topic := range topics[0] {
			reply := ask.ask(t, here+"/onvif/media_service", tellEvents(onTopic(topic)))
			var want []string
			if !slices.Contains(topics[i], topic) {
				want = []string{"ter:InvalidArgVal", "ter:ConfigModify"}
			}
			if got := subcodes(reply); !slices.Equal(got, want) {
				t.Errorf("%s: a filter on %s in its metadata is answered %q, want %q: %s", c.Name, topic, got, want, textOf(t, reply))
			}
		}

		manager := ask.subscribe(t, here+"/onvif/event_service", createPullPoint)
		path, ok := strings.CutPrefix(manager, advertised)
		if !ok {
			t.Errorf("%s: the address of a subscription is %s, want it on %s", c.Name, manager, advertised)
		}
		managers = append(managers, path)
	}
	for i, c := range cfg.Cameras {
		for j, path := range managers {
			reply := ask.ask(t, fmt.Sprintf("http://127.0.0.1:%d%s", c.HTTPPort, path), pull("PT0S"))
			if there := reply.Tag == "PullMessagesResponse"; there != (i == j) {
				t.Errorf("a pull at %s of a subscription to %s is answered %s", c.Name, cfg.Cameras[j].Name, textOf(t, reply))
			}
		}
	}
}

// The synchronization point of the event service is for one subscription, and that of the
// media service for one stream: the state is told there alone.
func TestSynchronizationPoints(t *testing.T) {
	cfg := withoutLogin(t, "", "hall")
	ask := newCaller(t)
	at := strings.TrimSuffix(start(t, cfg)[0], "device_service")
	if reply := ask.ask(t, at+"media_service", tellEvents("")); len(subcodes(reply)) > 0 {
		t.Fatalf("SetMetadataConfiguration is answered %s", textOf(t, reply))
	}
	one, other := ask.subscribe(t, at+"event_service", createPullPoint), ask.subscribe(t, at+"event_service", createPullPoint)
	documents := view(t, streamURL(cfg, "hall", "main")).documents
	told := func(when string, inOne, inOther int) {
		t.Helper()
		for manager, want := range map[string]int{one: inOne, other: inOther} {
			if got := happenings(t, ask.ask(t, manager, pull("PT0S"))); len(got) != want {
				t.Errorf("%s, a pull point has %v, want the state %d times", when, got, want)
			}
		}
	}
	told("at first", 1, 1)
	inNext := func() []happening { return happenings(t, parse(t, next(t, documents, "document"))) }
	for len(inNext()) == 0 { // up to the state
	}
	for len(inNext()) > 0 { // which may come again, for the viewer that came
	}

	ask.ask(t, one, "<tev:SetSynchronizationPoint/>")
	told("after that of a pull point", 1, 0)
	if got := inNext(); len(got) > 0 {
		t.Errorf("after that of a pull point, the metadata tell %v", got)
	}
	ask.ask(t, at+"media_service", "<trt:SetSynchronizationPoint><trt:ProfileToken>main</trt:ProfileToken></trt:SetSynchronizationPoint>")
	got := inNext()
	for len(got) == 0 { // that which was on its way
		got = inNext()
	}
	if len(got) != 1 || got[0].topic != alarm || got[0].operation != "Initialized" {
		t.Errorf("after that of the stream, the metadata tell %v", got)
	}
	told("after that of the stream", 0, 0)
}

// hangs is a consumer that never answers: it waits until it is let go.
func hangs(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }

// isPulled tells whether a pull is refused because another of the same subscription waits.
func isPulled(reply *etree.Element) bool {
	return slices.Contains(subcodes(reply), "wsnt:UnableToGetMessagesFault")
}

// A camera that restarts lets go whoever waits for its events, in every way, and none of its
// subscriptions is left. It takes others when it is back.
func TestRebootWithSubscribers(t *testing.T) {
	cfg := withoutLogin(t, "", "hall")
	ask := newCaller(t)
	at := strings.TrimSuffix(start(t, cfg)[0], "device_service")
	manager := ask.subscribe(t, at+"event_service", createPullPoint)
	ask.ask(t, manager, pull("PT0S"))
	let := make(chan string, 3) // who is let go
	c := consume(t, func(w http.ResponseWriter, r *http.Request) {
		hangs(w, r)
		let <- "the push"
	})
	ask.subscribe(t, at+"event_service", subscribeTo(c.address))
	next(t, c.notifies, "notification")
	viewer := view(t, streamURL(cfg, "hall", "main"))
	next(t, viewer.documents, "document")
	go func() {
		if err := viewer.Wait(); err == nil {
			t.Error("the viewer has left by itself")
		}
		let <- "the viewer"
	}()
	go func() {
		reply, err := ask.call(t.Context(), manager, pull("PT5M"))
		for err == nil && isPulled(reply) { // by the pulls that look for this one, below
			reply, err = ask.call(t.Context(), manager, pull("PT5M"))
		}
		// Its fault, or no answer: the camera goes down meanwhile.
		if err == nil && len(subcodes(reply)) == 0 {
			t.Errorf("the pull is answered %s", reply.Tag)
		}
		let <- "the pull"
	}()
	eventually(t, "the pull waits", func() bool { return isPulled(ask.ask(t, manager, pull("PT0S"))) })

	begun := time.Now()
	ask.ask(t, at+"device_service", "<tds:SystemReboot/>")
	for range cap(let) {
		who := next(t, let, "end of who waited")
		if took := time.Since(begun); took > 3*time.Second { // in five the call is over, and the camera back
			t.Errorf("%s is let go after %v", who, took)
		}
	}
	eventually(t, "a camera that is back", func() bool {
		reply, err := ask.call(t.Context(), at+"event_service", createPullPoint)
		if err != nil || reply.Tag != "CreatePullPointSubscriptionResponse" {
			time.Sleep(20 * time.Millisecond) // each call opens a connection, for five seconds
			return false
		}
		manager, again := reply.FindElement("SubscriptionReference/Address").Text(), manager
		if got := happenings(t, ask.ask(t, manager, pull("PT0S"))); len(got) != 1 {
			t.Errorf("a new pull point has %v, want the state", got)
		}
		if reply := ask.ask(t, again, pull("PT0S")); len(subcodes(reply)) == 0 {
			t.Errorf("a pull point of before is answered %s", textOf(t, reply))
		}
		return true
	})
}

// Told to stop, run ends at once, with a pull that waits in each place that the web of the
// process has, and with consumers of each kind: one that never answers, one whose connection
// is kept for the next time, one that does not go on with TLS, and a camera itself.
func TestStopsWithSubscribers(t *testing.T) {
	const pulls = 8 // of each of 32 cameras, which have two more subscriptions
	silent, good := consume(t, hangs), consume(t, nil)
	mute, err := net.Listen("tcp", "127.0.0.1:0") // the system connects, and nobody answers
	if err != nil {
		t.Fatal(err)
	}
	defer mute.Close()
	cfg := withoutLogin(t, "", "lab,count=32")
	r := launch(t, cfg)

	ask := newCaller(t)
	var managers []string
	for i, c := range cfg.Cameras {
		at := fmt.Sprintf("http://127.0.0.1:%d/onvif/event_service", c.HTTPPort)
		for range pulls {
			manager := ask.subscribe(t, at, createPullPoint)
			ask.ask(t, manager, pull("PT0S")) // the state
			managers = append(managers, manager)
		}
		ask.subscribe(t, at, subscribeTo(silent.address))
		ask.subscribe(t, at, subscribeTo([]string{good.address, "https://" + mute.Addr().String(), at}[i%3]))
	}
	next(t, silent.notifies, "notification")
	next(t, good.notifies, "notification")
	ask.CloseIdleConnections()
	stopping := make(chan struct{})
	var waiting sync.WaitGroup
	for _, manager := range managers {
		waiting.Go(func() {
			for {
				reply, err := ask.call(t.Context(), manager, pull("PT5M"))
				select {
				case <-stopping:
					// Its fault, or no answer: the program ends meanwhile.
					if err == nil && len(subcodes(reply)) == 0 {
						t.Errorf("a pull is answered %s", reply.Tag)
					}
					return
				default:
				}
				if err == nil {
					t.Errorf("a pull is answered %s before the end", reply.Tag)
					return
				}
				time.Sleep(time.Millisecond) // it had its place, and lost it before it said a word
			}
		})
	}
	// Who comes then waits for a place, which no pull gives.
	eventually(t, "a pull in every place, and none for another client", func() bool {
		_, err := saidWithin(t, dial(t, cfg.Cameras[0].HTTPPort), post("<GetSystemDateAndTime/>", ""), 500*time.Millisecond)
		return errors.Is(err, os.ErrDeadlineExceeded)
	})

	begun := time.Now()
	close(stopping)
	r.stop()
	if err := r.end(t); err != nil {
		t.Errorf("run gives %v", err)
	}
	took := time.Since(begun)
	t.Logf("it ends after %v", took)
	if took >= 3*time.Second { // as TestStops
		t.Errorf("it ends after %v", took)
	}
	waiting.Wait()
	allFree(t, cfg)
	noneLeft(t, r.before)
}

// The regular beat of a policy is the same for all its cameras: 32 have a crossing at the
// same instants, and no viewer loses a packet by it.
func TestCrossingsTogether(t *testing.T) {
	cfg := withoutLogin(t, policies, "lab,count=32,events=busy")
	ask := newCaller(t)
	var all []*viewer
	for i, address := range start(t, cfg) {
		ask.ask(t, strings.Replace(address, "device", "media", 1), tellEvents(""))
		all = append(all, view(t, streamURL(cfg, cfg.Cameras[i].Name, "main")))
	}
	from := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	instants, ids := map[string]int{}, map[string]bool{}
	for _, v := range all {
		seen, last := byMetadata(v, nil), from
		for range 2 {
			h := seen.until(t, func(h happening) bool { return h.topic == crossing && h.at > last })
			last = h.at
			instants[h.at]++
			ids[h.data] = true
		}
	}
	if len(instants) != 2 || len(ids) != 2*len(all) {
		t.Errorf("%d cameras have two crossings, of %d objects, at %v", len(all), len(ids), instants)
	}
	for i, v := range all {
		if n := v.lost.Load(); n != 0 {
			t.Errorf("viewer %d has lost %d packets", i, n)
		}
	}
}
