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

package event

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/beevik/etree"
	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/events"
	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/service/filter"
	"github.com/ontavu/cams-mock/internal/soap"
)

const (
	// eventPath is that of the service, as camera.ServiceURL takes it.
	eventPath = "event_service"

	// subscriptionPath is that of a subscription, but for its identifier, which comes after.
	subscriptionPath = "subscription/"

	// defaultLife is for a client that does not say how long it wants a subscription for.
	defaultLife = time.Minute

	// maxAddress is how long an address given by a client may be.
	maxAddress = 1024
)

// date is what the camera's clock shows at an instant of the host's: the camera tells of
// its own time alone.
func (s *service) date(host time.Time) string { return events.Time(s.cam.At(host)) }

// find is the subscription that a request is for, by its address, Core section 9.1.1: the
// path of the request or, when that is of no subscription, the path of its wsa:To. Some
// clients send all that is about events to the address of the service, and count on the
// latter.
func (s *service) find(r *soap.Request) (*events.Subscription, error) {
	path := camera.ServicePath(subscriptionPath)
	id, ok := strings.CutPrefix(r.Path, path)
	if !ok && len(r.To) <= maxAddress {
		if to, err := url.Parse(r.To); err == nil { // else it is the address of nothing here
			id, ok = strings.CutPrefix(to.Path, path)
		}
	}
	if ok {
		if subscription, ok := s.broker.Find(id); ok {
			return subscription, nil
		}
	}
	return nil, s.gone()
}

// granted is the reply to a subscription. Those of CreatePullPointSubscription and of
// Subscribe have the same fields, under other names.
type granted struct {
	XMLName     xml.Name
	Address     string
	Current     string
	Termination string
}

// grant makes the subscription that the element of a request asks for: its filter, its
// policy and its life are said alike for a pull point and for a consumer, which add makes.
func (s *service) grant(body *etree.Element, add func(*events.Filter, time.Duration) (*events.Subscription, error)) (granted, error) {
	const unacceptable = "wsnt:UnacceptableInitialTerminationTimeFault"
	if err := s.checkPolicy(body); err != nil {
		return granted{}, err
	}
	f, err := s.filter(body)
	if err != nil {
		return granted{}, err
	}
	// Taken first, so that the life in the reply is no shorter than the one asked for.
	now := time.Now()
	life := defaultLife
	if e := body.FindElement("InitialTerminationTime"); e != nil {
		switch text := soap.Text(e, "."); {
		case isNil(e): // it asks for a life without end, WS-BN section 4.2
			return granted{}, s.unacceptable(unacceptable, now)
		// Empty, it is as none: it is optional, and some clients, as that of onvif/v2, write
		// it so when they have not set it.
		case text != "" || len(e.ChildElements()) > 0:
			if life, err = s.life(text, now); err != nil {
				return granted{}, err
			}
		}
	}
	subscription, err := add(f, life)
	switch {
	case errors.Is(err, events.ErrOutOfRange):
		return granted{}, s.unacceptable(unacceptable, now)
	case errors.Is(err, events.ErrTooManySubscriptions), errors.Is(err, events.ErrClosed):
		return granted{}, s.fault("wsnt:SubscribeCreationFailedFault", err.Error())
	case err != nil:
		return granted{}, err
	}
	return granted{Address: s.cam.ServiceURL(subscriptionPath + subscription.ID()),
		Current: s.date(now), Termination: s.date(subscription.Expires())}, nil
}

// filter reads the filter of a new subscription, nil for none, with the faults of WS-BN
// section 4.2 for one that is refused.
func (s *service) filter(body *etree.Element) (*events.Filter, error) {
	const badContent = "wsnt:InvalidMessageContentExpressionFault"
	spec, err := filter.Read(body.FindElement("Filter"))
	var unknown *filter.Unknown
	if errors.As(err, &unknown) {
		name := unknown.Name
		if !canBeSaid(name) { // the fault has to have one
			name = xml.Name{Space: body.NamespaceURI(), Local: "Filter"}
		}
		return nil, s.fault("wsnt:InvalidFilterFault", unknown.Fault.Reason, qualified("wsnt:UnknownFilter", name))
	}
	if err != nil {
		return nil, err
	}
	// events.ErrDialect is for the topics too, whose fault is another.
	if slices.ContainsFunc(spec.Contents, func(e camera.Expression) bool { return e.Dialect != events.DialectItemFilter }) {
		return nil, s.fault(badContent, "unknown dialect of a message content: want "+events.DialectItemFilter)
	}
	f, err := events.ParseFilter(spec, s.broker.Topics())
	for _, refused := range []struct {
		by   error
		name string
	}{
		{events.ErrDialect, "wsnt:TopicExpressionDialectUnknownFault"},
		{events.ErrTopicExpression, "wsnt:InvalidTopicExpressionFault"},
		{events.ErrTopicNotSupported, "wsnt:TopicNotSupportedFault"},
		{events.ErrContentExpression, badContent},
	} {
		if errors.Is(err, refused.by) {
			return nil, s.fault(refused.name, err.Error())
		}
	}
	return f, err
}

// checkPolicy refuses whatever a new subscription has in its SubscriptionPolicy, for none is
// offered, WS-BN section 4.2 and Core section 9.1.1. An empty one is as none, and so is a
// ChangedOnly that is false: some clients always send them.
func (s *service) checkPolicy(body *etree.Element) error {
	policy := body.FindElement("SubscriptionPolicy")
	if policy == nil {
		return nil
	}
	unsupported := func(name xml.Name) error {
		return s.fault("wsnt:UnsupportedPolicyRequestFault", "the policy "+name.Local+" is not supported",
			qualified("wsnt:UnsupportedPolicy", name))
	}
	changedOnly := xml.Name{Space: ns.Event, Local: "ChangedOnly"}
	// Its other attributes are no policy: they are of XML, as xmlns and xsi:type.
	switch strings.TrimSpace(policy.SelectAttrValue(changedOnly.Local, "")) {
	case "", "false", "0":
	default:
		return unsupported(changedOnly)
	}
	for _, token := range policy.Child {
		switch token := token.(type) {
		case *etree.CharData:
			if !token.IsWhitespace() {
				return s.fault("wsnt:UnrecognizedPolicyRequestFault", "the policy has a text")
			}
		case *etree.Element:
			name := xml.Name{Space: token.NamespaceURI(), Local: token.Tag}
			if name == changedOnly || name == (xml.Name{Space: ns.WSNT, Local: "UseRaw"}) {
				return unsupported(name)
			}
			var more []element
			if canBeSaid(name) {
				more = append(more, qualified("wsnt:UnrecognizedPolicy", name))
			}
			return s.fault("wsnt:UnrecognizedPolicyRequestFault", fmt.Sprintf("unknown policy %.64q", name.Local), more...)
		}
	}
	return nil
}

// life is how long a termination time leaves from now, WS-BN section 4.2: it is a duration,
// or a date of the camera's clock.
func (s *service) life(text string, now time.Time) (time.Duration, error) {
	for _, zone := range []string{"", "Z"} { // a date without a zone is in UTC
		var date time.Time
		if err := date.UnmarshalText([]byte(text + zone)); err == nil {
			return date.Sub(s.cam.At(now)), nil
		}
	}
	if life, ok := duration(text); ok {
		return life, nil
	}
	return 0, invalid("%.64q is neither a duration nor a date, as PT1M or 2030-01-01T00:00:00Z", text)
}

// duration reads an xs:duration, and tells whether it is one. One that soap.Duration refuses
// for being in years or months, or over 292 years, is right in its form, and is given as the
// longest there is: it is over every limit here.
func duration(text string) (time.Duration, bool) {
	if d, err := soap.Duration(text); err == nil {
		return d, true
	}
	form := strings.Map(func(r rune) rune {
		if '0' <= r && r <= '9' {
			return '0'
		}
		return r
	}, text)
	if _, err := soap.Duration(form); err != nil {
		return 0, false
	}
	if strings.HasPrefix(text, "-") {
		return math.MinInt64, true
	}
	return math.MaxInt64, true
}

// isNil tells whether an element says that it has no value, XML Schema part 1 section
// 2.6.2: an attribute nil of another namespace says nothing of it. What the prefixes stand
// for is gathered once: etree would look for each among all the attributes around it, which
// takes long in a request that has thousands.
func isNil(e *etree.Element) bool {
	declared := map[string]string{} // by prefix, as they are at e
	for at := e; at != nil; at = at.Parent() {
		for _, a := range at.Attr {
			if _, nearer := declared[a.Key]; a.Space == "xmlns" && !nearer {
				declared[a.Key] = a.Value
			}
		}
	}
	return slices.ContainsFunc(e.Attr, func(a etree.Attr) bool {
		value := strings.TrimSpace(a.Value)
		return a.Key == "nil" && declared[a.Space] == "http://www.w3.org/2001/XMLSchema-instance" &&
			(value == "true" || value == "1")
	})
}

func (s *service) createPullPoint(_ context.Context, r *soap.Request) (any, error) {
	reply, err := s.grant(r.Body, s.broker.PullPoint)
	return struct {
		XMLName     xml.Name `xml:"tev:CreatePullPointSubscriptionResponse"`
		Address     string   `xml:"tev:SubscriptionReference>wsa:Address"`
		Current     string   `xml:"wsnt:CurrentTime"`
		Termination string   `xml:"wsnt:TerminationTime"`
	}(reply), err
}

// pullMessages waits for events, Core section 9.1.2. It keeps nothing of the request while
// it does: see soap.Operation. What it has taken when its client leaves, before the reply
// is written, is lost and not counted, as with a camera.
func (s *service) pullMessages(ctx context.Context, r *soap.Request) (any, error) {
	subscription, timeout, limit, err := s.readPull(r)
	if err != nil {
		return nil, err
	}
	// A client that leaves ends ctx, and what it would have had stays for its next pull.
	all, err := subscription.Pull(ctx, timeout, limit)
	switch {
	case errors.Is(err, events.ErrBusy):
		return nil, s.fault("wsnt:UnableToGetMessagesFault", err.Error())
	case errors.Is(err, events.ErrClosed):
		return nil, s.gone()
	case err != nil:
		return nil, err
	}
	// A Renew may have brought the end nearer since Pull set it: the present is told as it
	// is all the same, lest it go back from a reply to the next. The end is rounded up to a
	// millisecond, where the present is cut to one, so that the Timeout at least is between
	// the two, unless a millisecond went by since Pull set it, which does no harm.
	end := subscription.Expires()
	return struct {
		XMLName     xml.Name `xml:"tev:PullMessagesResponse"`
		Current     string   `xml:"tev:CurrentTime"`
		Termination string   `xml:"tev:TerminationTime"`
		Messages    []any
	}{Current: s.date(time.Now()), Termination: s.date(end.Add(time.Millisecond - time.Nanosecond)),
		Messages: messages(all)}, nil
}

// readPull gives what a PullMessages asks for, in values that lead to nothing of the request.
func (s *service) readPull(r *soap.Request) (subscription *events.Subscription, timeout time.Duration, limit int, err error) {
	if subscription, err = s.find(r); err != nil {
		return nil, 0, 0, err
	}
	text := soap.Text(r.Body, "Timeout")
	timeout, ok := duration(text)
	if !ok {
		return nil, 0, 0, soap.InvalidArgs("Timeout is %.64q, want a duration, as PT1M", text)
	}
	text = soap.Text(r.Body, "MessageLimit")
	n, err := strconv.ParseInt(text, 10, 32) // it is an xs:int
	if err != nil {
		return nil, 0, 0, soap.InvalidArgs("MessageLimit is %.64q, want a whole number of 32 bits", text)
	}
	switch {
	case timeout > events.MaxPullTimeout:
		return nil, 0, 0, pullLimits()
	case timeout < 0:
		return nil, 0, 0, invalid("the Timeout is below zero")
	case n < 1:
		return nil, 0, 0, invalid("MessageLimit is %d, want 1 or more", n)
	}
	return subscription, timeout, int(n), nil
}

// messages is what events are in a PullMessagesResponse and in a Notify.
func messages(all []*events.Event) []any {
	var elements []any
	for _, e := range all {
		elements = append(elements, events.Message(e))
	}
	return elements
}

func (s *service) synchronize(_ context.Context, r *soap.Request) (any, error) {
	subscription, err := s.find(r)
	if err != nil {
		return nil, err
	}
	subscription.Synchronize()
	return struct {
		XMLName xml.Name `xml:"tev:SetSynchronizationPointResponse"`
	}{}, nil
}

// getCurrentMessage has no message to give, whatever the topic, as Core section 9.3.2
// allows: the operation is of the NotificationProducer interface, which is here.
func (s *service) getCurrentMessage(context.Context, *soap.Request) (any, error) {
	return nil, s.fault("wsnt:NoCurrentMessageOnTopicFault", "no current message is kept of any topic")
}

func (s *service) renew(_ context.Context, r *soap.Request) (any, error) {
	const unacceptable = "wsnt:UnacceptableTerminationTimeFault"
	subscription, err := s.find(r)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	e := r.Body.FindElement("TerminationTime")
	if e == nil {
		return nil, soap.InvalidArgs("there is no TerminationTime")
	}
	if isNil(e) { // no end at all, WS-BN section 6.1.1
		return nil, s.unacceptable(unacceptable, now)
	}
	life, err := s.life(soap.Text(r.Body, "TerminationTime"), now)
	if err != nil {
		return nil, err
	}
	end, err := subscription.Renew(life)
	switch {
	case errors.Is(err, events.ErrOutOfRange):
		return nil, s.unacceptable(unacceptable, now)
	case errors.Is(err, events.ErrClosed):
		return nil, s.gone()
	case err != nil:
		return nil, err
	}
	return struct {
		XMLName     xml.Name `xml:"wsnt:RenewResponse"`
		Termination string   `xml:"wsnt:TerminationTime"`
		Current     string   `xml:"wsnt:CurrentTime"`
	}{Termination: s.date(end), Current: s.date(now)}, nil
}

func (s *service) unsubscribe(_ context.Context, r *soap.Request) (any, error) {
	subscription, err := s.find(r)
	if err != nil {
		return nil, err
	}
	subscription.Close()
	return struct {
		XMLName xml.Name `xml:"wsnt:UnsubscribeResponse"`
	}{}, nil
}
