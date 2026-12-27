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

// Package event is the event service of a camera, as Profile S has it: the pull points of
// ONVIF Core section 9.1, the notifications that it sends of section 9.3, and what it tells
// of its topics, section 9.7. What happens, and who has subscribed, is in the package events.
//
// "Core" in the comments is the ONVIF Core Specification, v19.12, and "WS-BN" is
// WS-BaseNotification 1.3. The names of the elements and their order are those of the
// schemas, event.wsdl, b-2.xsd, t-1.xsd and bf-2.xsd.
package event

import (
	"context"
	"encoding/xml"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/events"
	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/service/device"
	"github.com/ontavu/cams-mock/internal/soap"
)

// What the wsa:Action of a reply starts with, by the port of the WSDL files that its
// operation is in, as in the examples of Core section 9.10; and the whole action of a Notify.
const (
	eventPort = ns.Event + "/EventPortType/"
	pullPoint = ns.Event + "/PullPointSubscription/"
	producer  = "http://docs.oasis-open.org/wsn/bw-2/NotificationProducer/"
	manager   = "http://docs.oasis-open.org/wsn/bw-2/SubscriptionManager/"

	notifyAction = "http://docs.oasis-open.org/wsn/bw-2/NotificationConsumer/Notify"
)

// service answers for one camera.
type service struct {
	cam    *camera.Camera
	broker *events.Broker
	client http.Client // for the consumers of Subscribe
}

// New is the event service of a camera, whose events are those of the broker: a part for the
// operations of ONVIF, and one for those of WS-BaseNotification. A copy of the client calls
// the consumers that are subscribed, wherever a subscriber says that they are: it follows no
// redirect, and how long a call may take is for the broker to say.
func New(cam *camera.Camera, broker *events.Broker, client *http.Client) []soap.Service {
	s := &service{cam: cam, broker: broker, client: *client}
	s.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	s.client.Timeout = 0
	pull := operation(soap.ReadMedia, pullPoint+"PullMessagesResponse", s.pullMessages)
	pull.Waits = true
	paths := []string{camera.ServicePath(eventPath), camera.ServicePath(subscriptionPath)}
	return []soap.Service{
		{Namespace: ns.Event, Paths: paths, Operations: map[string]soap.Operation{
			"GetServiceCapabilities":      operation(soap.PreAuth, eventPort+"GetServiceCapabilitiesResponse", s.getServiceCapabilities),
			"GetEventProperties":          operation(soap.ReadMedia, eventPort+"GetEventPropertiesResponse", s.getEventProperties),
			"CreatePullPointSubscription": operation(soap.ReadMedia, eventPort+"CreatePullPointSubscriptionResponse", s.createPullPoint),
			"PullMessages":                pull,
			"SetSynchronizationPoint":     operation(soap.ReadMedia, pullPoint+"SetSynchronizationPointResponse", s.synchronize),
		}},
		{Namespace: ns.WSNT, Paths: paths, Operations: map[string]soap.Operation{
			"Subscribe":         operation(soap.ReadMedia, producer+"SubscribeResponse", s.subscribe),
			"GetCurrentMessage": operation(soap.ReadMedia, producer+"GetCurrentMessageResponse", s.getCurrentMessage),
			"Renew":             operation(soap.ReadMedia, manager+"RenewResponse", s.renew),
			"Unsubscribe":       operation(soap.ReadMedia, manager+"UnsubscribeResponse", s.unsubscribe),
		}},
	}
}

// operation is one of the tables, with the action of its reply. Whatever is wrong, a fault
// of the event service is of the Receiver, Core section 9.9: those of the package soap,
// which are of the Sender, are made so.
func operation(access soap.Access, action string, handle func(context.Context, *soap.Request) (any, error)) soap.Operation {
	return soap.Operation{Access: access, ReplyAction: action, Handle: func(ctx context.Context, r *soap.Request) (any, error) {
		reply, err := handle(ctx, r)
		var fault *soap.Fault
		if errors.As(err, &fault) {
			fault.Receiver = true
		}
		return reply, err
	}}
}

// Offered is what the device service tells of this one.
func Offered() device.Offered {
	return device.Offered{
		Namespace:    ns.Event,
		Path:         eventPath,
		Category:     "Events",
		Capabilities: offered(),
		Legacy:       func(address string) any { return legacyCapabilities{Address: address, PullPoint: true} },
	}
}

// capabilities are those of Core section 9.8.
type capabilities struct {
	XMLName       xml.Name `xml:"tev:Capabilities"`
	Policy        bool     `xml:"WSSubscriptionPolicySupport,attr"`
	PullPoint     bool     `xml:"WSPullPointSupport,attr"`
	Pausable      bool     `xml:"WSPausableSubscriptionManagerInterfaceSupport,attr"`
	MaxProducers  int      `xml:"MaxNotificationProducers,attr"`
	MaxPullPoints int      `xml:"MaxPullPoints,attr"`
	Persistent    bool     `xml:"PersistentNotificationStorage,attr"`
}

// offered says that there are pull points. To the letter, WSPullPointSupport is about the
// PullPoint interface of WS-BaseNotification, which Core section 9.3.2 leaves optional and
// which is not here. But clients read it as the leave to use the pull points of section 9.1,
// and some do not pull when it is false.
func offered() capabilities {
	return capabilities{PullPoint: true, MaxProducers: events.MaxSubscriptions, MaxPullPoints: events.MaxSubscriptions}
}

// legacyCapabilities is the tt:EventCapabilities of GetCapabilities, Core Annex A. Its
// PullPoint is as that of offered.
type legacyCapabilities struct {
	XMLName   xml.Name `xml:"tt:Events"`
	Address   string   `xml:"tt:XAddr"`
	Policy    bool     `xml:"tt:WSSubscriptionPolicySupport"`
	PullPoint bool     `xml:"tt:WSPullPointSupport"`
	Pausable  bool     `xml:"tt:WSPausableSubscriptionManagerInterfaceSupport"`
}

func (s *service) getServiceCapabilities(context.Context, *soap.Request) (any, error) {
	return struct {
		XMLName      xml.Name `xml:"tev:GetServiceCapabilitiesResponse"`
		Capabilities capabilities
	}{Capabilities: offered()}, nil
}

// getEventProperties gives what may happen on this camera, Core section 9.7, and the
// dialects that a filter may be in.
func (s *service) getEventProperties(context.Context, *soap.Request) (any, error) {
	return struct {
		XMLName         xml.Name `xml:"tev:GetEventPropertiesResponse"`
		Namespaces      string   `xml:"tev:TopicNamespaceLocation"`
		Fixed           bool     `xml:"wsnt:FixedTopicSet"`
		Topics          *topic
		TopicDialects   []string `xml:"wsnt:TopicExpressionDialect"`
		ContentDialects []string `xml:"tev:MessageContentFilterDialect"`
		Schemas         string   `xml:"tev:MessageContentSchemaLocation"`
	}{
		Namespaces:      "http://www.onvif.org/onvif/ver10/topics/topicns.xml",
		Fixed:           true,
		Topics:          topicSet(s.broker.Topics()),
		TopicDialects:   []string{events.DialectConcrete, events.DialectConcreteSet},
		ContentDialects: []string{events.DialectItemFilter},
		Schemas:         "http://www.onvif.org/onvif/ver10/schema/onvif.xsd",
	}, nil
}

// topic is an element of a wstop:TopicSet, or the set itself: a topic, or what topics are
// below.
type topic struct {
	XMLName xml.Name
	IsTopic bool         `xml:"wstop:topic,attr,omitempty"`
	Message *description // of a topic
	Below   []*topic
}

// description is the tt:MessageDescription of the events of a topic, Core section 9.4.3.
type description struct {
	XMLName  xml.Name          `xml:"tt:MessageDescription"`
	Property bool              `xml:"IsProperty,attr,omitempty"`
	Source   []itemDescription `xml:"tt:Source>tt:SimpleItemDescription"`
	Data     []itemDescription `xml:"tt:Data>tt:SimpleItemDescription"`
}

type itemDescription struct {
	Name string `xml:"Name,attr"`
	Type string `xml:"Type,attr"`
}

// topicSet is the topics as a tree, where those of one root share its element. The names of
// their paths are written as they are: that of a root has the prefix of its namespace, and
// what is below is in none, Core section 9.6.2.
func topicSet(topics []events.Topic) *topic {
	set := &topic{XMLName: xml.Name{Local: "wstop:TopicSet"}}
	for _, t := range topics {
		at := set
		for name := range strings.SplitSeq(t.Path, "/") {
			i := slices.IndexFunc(at.Below, func(below *topic) bool { return below.XMLName.Local == name })
			if i < 0 {
				i = len(at.Below)
				at.Below = append(at.Below, &topic{XMLName: xml.Name{Local: name}})
			}
			at = at.Below[i]
		}
		at.IsTopic = true
		at.Message = &description{Property: t.Property, Source: describe(t.Source), Data: describe(t.Data)}
	}
	return set
}

func describe(items []events.ItemType) []itemDescription {
	var all []itemDescription
	for _, item := range items {
		all = append(all, itemDescription(item))
	}
	return all
}
