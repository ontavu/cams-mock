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

// Package events makes the ONVIF events of a camera out of its policy, and holds the
// subscriptions to them: pull points, push notifications and the metadata stream, ONVIF
// Core sections 9.1 to 9.3. It writes a message for encoding/xml, and reads the filters
// of clients. The operations that do all this over SOAP are not here.
//
// There are two clocks. What happens, and how long a subscription lives, go by the
// host's. The camera's, which a client may set, only stamps the events.
package events

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/scene"
	"github.com/ontavu/cams-mock/internal/uuid"
)

// What a subscription, or an operation on one, is refused with.
const (
	ErrTooManySubscriptions = utils.ConstError("too many subscriptions")
	ErrBusy                 = utils.ConstError("the events of the subscription are being taken already")
	ErrOutOfRange           = utils.ConstError("out of range")
	ErrClosed               = utils.ConstError("closed")
)

// The limits of a camera and of a client.
const (
	MaxSubscriptions = 10  // of PullPoint and Push together
	MaxQueued        = 100 // events that wait in one subscription

	MaxLife        = time.Hour
	MaxPullTimeout = 5 * time.Minute
)

const (
	// maxLate is how old what is told of the past may be, when the loop wakes up late.
	maxLate = 2 * time.Second

	// maxSleep bounds the sleep of the loop, for the host's clock may be set meanwhile.
	maxSleep = time.Minute
)

// The paths of the topics, and the tokens in their messages that no other part of the
// camera uses.
const (
	motionAlarm  = topicPrefix + "VideoSource/MotionAlarm"
	lineCrossed  = topicPrefix + "RuleEngine/LineDetector/Crossed"
	digitalInput = topicPrefix + "Device/Trigger/DigitalInput"

	lineRule   = "line"
	inputToken = "input"
)

// Broker gives the events of a camera to its subscriptions. All its methods, and those
// of the subscriptions, may be called by several goroutines at once.
type Broker struct {
	cam      *camera.Camera
	policy   *scene.Policy
	line     []Item         // the source of a crossing
	pushes   sync.WaitGroup // the goroutines of Push
	lastStep time.Time      // up to when all is told, by the host's clock; of the loop alone

	// mu guards what follows, here and in every subscription. The camera has a lock of
	// its own, taken with this one held and never the other way round.
	mu            sync.Mutex
	properties    []property
	subscriptions map[string]*Subscription
	stopped       bool // Run has returned, or is about to
	losses        losses
}

// property is a state that events tell of, ONVIF Core section 9.4.2.
type property struct {
	topic  string
	source []Item
	data   string // the name of its one item
	of     func(scene.Kind) bool
	on     bool // as last told
}

// event tells the state of the property.
func (p *property) event(at time.Time, operation string) *Event {
	return &Event{Topic: p.topic, At: at, Operation: operation, Source: p.source,
		Data: []Item{{Name: p.data, Value: strconv.FormatBool(p.on)}}}
}

// isOn tells whether one of the activities under way turns the property on.
func (p *property) isOn(active []scene.Activity) bool {
	return slices.ContainsFunc(active, func(a scene.Activity) bool { return p.of(a.Kind) })
}

func isInput(k scene.Kind) bool  { return k == scene.DigitalInput }
func isMotion(k scene.Kind) bool { return !isInput(k) }
func crosses(k scene.Kind) bool  { return k == scene.Vehicle || k == scene.Person }

// New makes the broker of a camera, whose events follow a policy. It is called before
// the camera runs, as camera.OnChange has it: a reboot closes every subscription.
func New(cam *camera.Camera, policy *scene.Policy) *Broker {
	source, _ := cam.VideoSource()
	config := cam.SourceConfigs(camera.SlotVideoSource)[0].Token
	b := &Broker{
		cam:    cam,
		policy: policy,
		line: []Item{{"VideoSourceConfigurationToken", config}, {"VideoAnalyticsConfigurationToken", ""},
			{"Rule", lineRule}},
		lastStep:      hostDate(time.Now()),
		properties:    []property{{topic: motionAlarm, source: []Item{{"Source", source}}, data: "State", of: isMotion}},
		subscriptions: map[string]*Subscription{},
	}
	if slices.ContainsFunc(policy.Kinds(), isInput) {
		b.properties = append(b.properties,
			property{topic: digitalInput, source: []Item{{"InputToken", inputToken}}, data: "LogicalState", of: isInput})
	}
	active := policy.Active(cam.Name(), b.lastStep)
	for i := range b.properties {
		b.properties[i].on = b.properties[i].isOn(active)
	}
	cam.OnChange(func(change camera.Change) {
		if change.Kind == camera.WentDown {
			b.closeAll(false)
		}
	})
	return b
}

// Topics are the topics that the policy can give events of, and the motion alarm always.
// Their items are those of ONVIF Core section 9.4.3.1 and of its topic namespace.
func (b *Broker) Topics() []Topic {
	const token, text, integer, boolean = "tt:ReferenceToken", "xs:string", "xs:integer", "xs:boolean"
	topics := []Topic{{Path: motionAlarm, Property: true,
		Source: []ItemType{{"Source", token}}, Data: []ItemType{{"State", boolean}}}}
	if slices.ContainsFunc(b.policy.Kinds(), crosses) {
		topics = append(topics, Topic{Path: lineCrossed,
			Source: []ItemType{{"VideoSourceConfigurationToken", token}, {"VideoAnalyticsConfigurationToken", token},
				{"Rule", text}},
			Data: []ItemType{{"ObjectId", integer}}})
	}
	if slices.ContainsFunc(b.policy.Kinds(), isInput) {
		topics = append(topics, Topic{Path: digitalInput, Property: true,
			Source: []ItemType{{"InputToken", token}}, Data: []ItemType{{"LogicalState", boolean}}})
	}
	return topics
}

// Run publishes the events until ctx ends. It is called once, and returns when every
// subscription is closed and every call to a consumer is over. It takes no subscription
// from then on.
func (b *Broker) Run(ctx context.Context) {
	defer b.pushes.Wait()
	defer b.closeAll(true)
	for {
		next := b.step(time.Now())
		select {
		case <-ctx.Done():
			return
		case <-time.After(min(time.Until(next), maxSleep)):
		}
	}
}

// step tells what happened up to now since the last step, instant by instant, and gives
// the next instant when something does. Of what is over two seconds old it only tells
// how the state of the properties differs: whoever was asleep for hours has no use for
// what it missed.
func (b *Broker) step(now time.Time) (next time.Time) {
	date := hostDate(now)
	at := b.lastStep
	if oldest := date.Add(-maxLate); at.Before(oldest) {
		at = oldest
		b.tell(at, now, true)
	} else if at.After(date) { // the clock was set back
		at = date
		b.tell(at, now, false)
	}
	b.lastStep = date
	defer b.sweep(now)
	for {
		next = b.policy.Next(b.cam.Name(), at)
		if !next.After(at) { // there is no more, at the end of time
			return date.Add(maxSleep)
		}
		if next.After(date) {
			return next
		}
		at = next
		b.tell(at, now, true)
	}
}

// hostDate is a time of the host's clock as the policy goes by it: its date alone. UTC
// leaves out the monotonic reading, which would be compared in its place, and stands still
// while the host sleeps: the loop would then tell of all those hours at once.
func hostDate(now time.Time) time.Time { return now.UTC() }

// tell publishes what changed at an instant of the policy, then what crosses the line at
// that very instant. The present is for the life of the subscriptions.
func (b *Broker) tell(at, now time.Time, crossings bool) {
	active := b.policy.Active(b.cam.Name(), at)
	b.mu.Lock()
	defer b.mu.Unlock()
	stamp := b.stamp(at)
	for i := range b.properties {
		p := &b.properties[i]
		if on := p.isOn(active); on != p.on {
			p.on = on
			b.publish(p.event(stamp, changed), now)
		}
	}
	for _, a := range active {
		if crossings && crosses(a.Kind) && a.Crossing().Equal(at) {
			id := strconv.FormatUint(uint64(a.ID), 10)
			b.publish(&Event{Topic: lineCrossed, At: stamp, Source: b.line, Data: []Item{{"ObjectId", id}}}, now)
		}
	}
}

// stamp is what the camera's clock shows at an instant of the host's. It is in UTC, so
// that no event keeps a time zone that a client has set.
func (b *Broker) stamp(at time.Time) time.Time { return b.cam.At(at).UTC() }

// publish gives an event to the subscriptions it is for, with the lock held.
func (b *Broker) publish(e *Event, now time.Time) {
	for _, s := range b.subscriptions {
		if !s.isOver(now) && s.filter.Match(e) {
			s.put(e)
		}
	}
}

// sweep closes the subscriptions that have expired, which nobody may ever ask for again,
// logs what the others have dropped, each once a minute at most, and tells of those lost to
// their consumers that no line has told of yet.
func (b *Broker) sweep(now time.Time) {
	dropped := map[string]int{}
	b.mu.Lock()
	for id, s := range b.subscriptions {
		if s.isOver(now) { // which closes it, if it has expired
			continue
		}
		if s.dropped > 0 && now.Sub(s.logged) >= time.Minute {
			dropped[id] = s.dropped
			s.dropped, s.logged = 0, now
		}
	}
	b.mu.Unlock()
	for id, n := range dropped {
		utils.Logger.Warn().Str("camera", b.cam.Name()).Str("subscription", id).Int("dropped", n).
			Msg("events dropped, the oldest first: the client is too slow to take them")
	}
	b.tellLosses(now)
}

// closeAll closes every subscription, for good when the broker stops. It waits for no
// consumer: the camera calls it on its way down.
func (b *Broker) closeAll(stop bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stopped = b.stopped || stop
	for _, s := range b.subscriptions {
		s.close()
	}
}

// PullPoint makes a subscription whose events are taken with Pull, ONVIF Core section
// 9.1. It first gets the state of the properties, then all that the filter lets through,
// nil for everything.
func (b *Broker) PullPoint(f *Filter, life time.Duration) (*Subscription, error) {
	return b.subscribe(f, life, nil)
}

// Push makes a subscription whose events are given to deliver, ONVIF Core section 9.3:
// the same as those of a PullPoint. One goroutine calls it, with all that waits. It has
// five seconds, and has to return when its context ends, which it does with the
// subscription too. What it fails to deliver is not given again, and five failures in a
// row close the subscription.
//
// The first call to deliver may come before Push has returned. Push panics if deliver is
// nil, as http.HandleFunc does for a handler: it is a mistake of the program.
func (b *Broker) Push(f *Filter, life time.Duration, deliver func(context.Context, []*Event) error) (*Subscription, error) {
	if deliver == nil {
		panic("events: Push with a nil deliver")
	}
	return b.subscribe(f, life, deliver)
}

func (b *Broker) subscribe(f *Filter, life time.Duration, deliver func(context.Context, []*Event) error) (*Subscription, error) {
	if err := checkLife(life); err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.isOpen() {
		return nil, fmt.Errorf("camera %s: %w", b.cam.Name(), ErrClosed)
	}
	now := time.Now()
	counted := 0
	for _, s := range b.subscriptions {
		if !s.isOver(now) && !s.endless() {
			counted++
		}
	}
	if counted >= MaxSubscriptions {
		return nil, fmt.Errorf("%w: want at most %d", ErrTooManySubscriptions, MaxSubscriptions)
	}
	s := b.add(f, now)
	s.expires = now.Add(life)
	if deliver != nil {
		s.pushed = true
		b.pushes.Go(func() { s.push(deliver) })
	}
	return s, nil
}

// Watch makes a subscription for the metadata stream, ONVIF Core section 9.2. It is as a
// PullPoint, but has no end of its own, and is not counted: whoever makes it closes it.
// It is closed already when the camera is down or the broker has stopped.
func (b *Broker) Watch(f *Filter) *Subscription {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.add(f, time.Now())
	if !b.isOpen() {
		s.close()
	}
	return s
}

// isOpen tells whether there may be a new subscription, with the lock held: whatever
// closes them all does it after, with the lock too, and so closes that one as well.
func (b *Broker) isOpen() bool { return !b.stopped && !b.cam.Down() }

// add makes a subscription and gives it the state of the properties, in one hold of the
// lock: it then misses no change, and gets none twice.
func (b *Broker) add(f *Filter, now time.Time) *Subscription {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Subscription{broker: b, id: string(uuid.V4()), filter: f, ctx: ctx, cancel: cancel,
		wake: make(chan struct{}, wakeUps)}
	b.subscriptions[s.id] = s
	s.synchronize(now)
	return s
}

// Find gives a subscription by its identifier, if it is not over.
func (b *Broker) Find(id string) (*Subscription, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s, ok := b.subscriptions[id]
	if !ok || s.isOver(time.Now()) {
		return nil, false
	}
	return s, true
}
