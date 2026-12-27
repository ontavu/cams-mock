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

package stream

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/events"
	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/scene"
	"github.com/pion/rtp"
)

const (
	// lookPeriod is how often the player looks at what is in front of the camera, and at
	// its events. While there is an object, that is the pace of the documents.
	lookPeriod = 200 * time.Millisecond

	// idlePeriod is the longest from one document to the next, be there nothing to tell:
	// clients take a track that is silent for one that is dead. ONVIF Streaming section
	// 5.1.2.1.1 recommends a second.
	idlePeriod = time.Second

	// maxObjects is the most objects in a document.
	maxObjects = 16

	// maxMetadataPayload is the most bytes of a document in one packet, as the packers of
	// the clips have it.
	maxMetadataPayload = 1450
)

// metadata is the track that tells what is in front of a camera, and its events: one XML
// document after the other, ONVIF Streaming section 5.1.2.1.1. As that of a clip, it
// belongs to the goroutine of the player, which may ask the camera and the broker, since
// it holds no lock.
type metadata struct {
	media  *description.Media
	clock  clock
	src    Source
	config string     // the token of its configuration
	names  []xml.Attr // the namespaces of a document
	number uint16     // of the next packet

	// text is where a document is written. It keeps the room that the longest one has taken,
	// about 80 KB with 100 events.
	text bytes.Buffer

	next  time.Duration // when to look again
	sent  time.Duration // when the last document was due
	shown bool          // that one had an object
	asked bool          // the next look has to give one, with the state of the properties

	// The events:
	spec   *camera.FilterSpec   // the last filter that was read, nil before the first
	filter *events.Filter       // what was read, nil when it was refused
	watch  *events.Subscription // nil when none is wanted
	over   bool                 // somebody else has closed watch
}

// newMetadata makes the track of a configuration of the metadata.
func newMetadata(src Source, config string, c clock) (*metadata, error) {
	f := &format.Generic{PayloadTyp: metadataPayload, RTPMa: "vnd.onvif.metadata/90000"}
	if err := f.Init(); err != nil {
		return nil, fmt.Errorf("format of the metadata: %w", err)
	}
	return &metadata{
		media:  &description.Media{Type: description.MediaTypeApplication, Formats: []format.Format{f}},
		clock:  c,
		src:    src,
		config: config,
		names:  ns.Declarations(),
	}, nil
}

// metadataConfig is a configuration of the metadata as it is now. For one that is not
// there, nothing is wanted.
func metadataConfig(c *camera.Camera, token string) camera.Metadata {
	for _, config := range c.MetadataConfigs() {
		if config.Token == token {
			return config
		}
	}
	return camera.Metadata{}
}

func (m *metadata) describe() *description.Media { return m.media }

func (m *metadata) String() string { return "metadata" }

func (m *metadata) begin(at time.Duration) { m.next = at }

func (m *metadata) due() time.Duration { return m.next }

// show passes over what was due before, since a document tells how things are.
func (m *metadata) show(at time.Duration) { m.next = at }

// synchronize sends a document at once, with the state of the properties, jump or not. When
// the last one has just gone it waits for lookPeriod, so that however many are asked for,
// nothing is sent faster.
func (m *metadata) synchronize(now time.Duration, _ bool) {
	m.next, m.asked = max(now, m.sent+lookPeriod), true
}

// close ends the subscription, which nothing else does.
func (m *metadata) close() { m.unwatch() }

func (m *metadata) unwatch() {
	if m.watch != nil {
		m.watch.Close()
	}
	m.watch, m.over = nil, false
}

// take looks at what is in front of the camera, and gives the packets of a document when
// there is something to tell, or when the last one is a second old.
func (m *metadata) take() ([]*rtp.Packet, error) {
	due := m.next
	m.next += lookPeriod
	config := metadataConfig(m.src.Camera, m.config)
	var doc document
	full := false
	if config.Analytics {
		// The time of the host when this was due, by its date alone, as events has it.
		now := time.Now()
		doc.Frame = m.look(now.Add(due - m.clock.at(now)).UTC())
		full = len(doc.Frame.Objects) > 0
	}
	// A frame without an object is told at once after one that had some.
	wanted := m.asked || full || m.shown && config.Analytics || due-m.sent >= idlePeriod
	all, err := m.pull(config, wanted)
	if err != nil {
		return nil, err
	}
	if len(all) > 0 {
		doc.Event = &eventStream{all}
	} else if !wanted {
		return nil, nil
	}
	m.sent, m.shown, m.asked = due, full, false
	return m.pack(doc, due)
}

// look gives the frame of an instant of the host. When there are too many objects, those
// that started last are in it: a client has not seen them yet.
func (m *metadata) look(at time.Time) *frame {
	f := &frame{Time: m.src.Camera.At(at).UTC().Format("2006-01-02T15:04:05.000Z")}
	for _, a := range m.src.Policy.Active(m.src.Camera.Name(), at) {
		candidate, class := classOf(a.Kind)
		if class == "" {
			continue
		}
		left, top, right, bottom := a.Box(at)
		o := object{ID: a.ID}
		o.Box.Left, o.Box.Top, o.Box.Right, o.Box.Bottom = float32(left), float32(top), float32(right), float32(bottom)
		o.Center.X, o.Center.Y = float32((left+right)/2), float32((top+bottom)/2)
		o.Candidate.Type, o.Candidate.Likelihood = candidate, 1
		o.Class.Name, o.Class.Likelihood = class, 1
		f.Objects = append(f.Objects, o)
	}
	f.Objects = f.Objects[max(0, len(f.Objects)-maxObjects):] // Active has them in their order
	return f
}

// classOf gives the class of an object in the two forms of a tt:ClassDescriptor, for a
// client reads one or the other: that of tt:ClassType, where the schema has Vehical and no
// Vehicle, and that of tt:ObjectType. Both are empty for what is no object.
func classOf(kind scene.Kind) (candidate, class string) {
	switch kind {
	case scene.Vehicle:
		return "Vehical", "Vehicle"
	case scene.Person:
		return "Human", "Human"
	case scene.Animal:
		return "Animal", "Animal"
	}
	return "", ""
}

// pull gives the events that wait, if the configuration wants them, up to the most that a
// subscription holds: it leaves none for later. Another subscription is made when the
// filter has changed, for it begins with the state of the properties. The events that the
// one before still had, those since the last look, lookPeriod at most, are not told.
func (m *metadata) pull(config camera.Metadata, wanted bool) ([]any, error) {
	if !config.Events {
		m.unwatch()
		return nil, nil
	}
	if m.spec == nil || !reflect.DeepEqual(*m.spec, config.Filter) {
		m.unwatch()
		m.spec = &config.Filter
		var err error
		if m.filter, err = events.ParseFilter(config.Filter, m.src.Events.Topics()); err != nil {
			utils.Logger.Warn().Err(err).Str("camera", m.src.Camera.Name()).
				Msg("no event is in the metadata stream: its filter is refused")
		}
	}
	if m.filter == nil { // which would let everything through
		return nil, nil
	}
	if m.over && wanted {
		m.unwatch()
	}
	if m.watch == nil {
		m.watch = m.src.Events.Watch(m.filter)
	} else if m.asked { // once for all who ask, else the state would push the events out
		m.watch.Synchronize()
	}
	all, err := m.watch.Pull(context.Background(), 0, events.MaxQueued)
	if errors.Is(err, events.ErrClosed) { // the camera is down, or its broker has ended
		m.over = true
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("events of the metadata: %w", err)
	}
	var messages []any
	for _, e := range all {
		messages = append(messages, events.Message(e))
	}
	return messages, nil
}

// pack writes a document, and cuts it into packets that have the timestamp of when it was
// due. The last one has the marker.
func (m *metadata) pack(doc document, due time.Duration) ([]*rtp.Packet, error) {
	doc.Names = m.names
	m.text.Reset()
	m.text.WriteString(xml.Header)
	if err := xml.NewEncoder(&m.text).Encode(doc); err != nil {
		return nil, fmt.Errorf("document of the metadata: %w", err)
	}
	timestamp := uint32(ticks(due, m.media.Formats[0].ClockRate(), 0)) // modulo 2^32, as in track.take
	var packets []*rtp.Packet
	// Of a copy, since the packets may wait in the queue of a viewer.
	for payload := range slices.Chunk(bytes.Clone(m.text.Bytes()), maxMetadataPayload) {
		packets = append(packets, &rtp.Packet{
			Header:  rtp.Header{Version: 2, PayloadType: metadataPayload, SequenceNumber: m.number, Timestamp: timestamp},
			Payload: payload,
		})
		m.number++
	}
	packets[len(packets)-1].Marker = true
	return packets, nil
}

// document is a tt:MetadataStream, of the schema metadatastream.xsd.
type document struct {
	XMLName xml.Name   `xml:"tt:MetadataStream"`
	Names   []xml.Attr `xml:",any,attr"`
	Frame   *frame     `xml:"tt:VideoAnalytics>tt:Frame"`

	// A pointer, for encoding/xml writes the outer element of a path around no message.
	Event *eventStream `xml:"tt:Event"`
}

// eventStream is a tt:EventStream, of what events.Message gives.
type eventStream struct{ Messages []any }

// frame is a tt:Frame, ONVIF Analytics section 5.1.2: the objects that are seen at an
// instant. One without any tells that there are none.
type frame struct {
	Time    string   `xml:"UtcTime,attr"`
	Objects []object `xml:"tt:Object"`
}

// object is a tt:Object. Its coordinates are those of scene.Activity.Box, in the 32 bits of
// an xs:float. The schema wants a center with a box.
type object struct {
	ID  uint32 `xml:"ObjectId,attr"`
	Box struct {
		Left   float32 `xml:"left,attr"`
		Top    float32 `xml:"top,attr"`
		Right  float32 `xml:"right,attr"`
		Bottom float32 `xml:"bottom,attr"`
	} `xml:"tt:Appearance>tt:Shape>tt:BoundingBox"`
	Center struct {
		X float32 `xml:"x,attr"`
		Y float32 `xml:"y,attr"`
	} `xml:"tt:Appearance>tt:Shape>tt:CenterOfGravity"`
	Candidate struct {
		Type       string `xml:"tt:Type"`
		Likelihood int    `xml:"tt:Likelihood"`
	} `xml:"tt:Appearance>tt:Class>tt:ClassCandidate"`
	Class struct {
		Likelihood int    `xml:"Likelihood,attr"`
		Name       string `xml:",chardata"`
	} `xml:"tt:Appearance>tt:Class>tt:Type"`
}
