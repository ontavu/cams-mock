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

package events

import (
	"encoding/xml"
	"time"
)

// The operations of an event of a property, ONVIF Core section 9.4.2. There is no
// "Deleted": our properties are those of the camera, and last as long as it does.
const (
	initialized = "Initialized"
	changed     = "Changed"
)

// Item is a name and its value, a SimpleItem of ONVIF Core section 9.4.1.
type Item struct {
	Name  string `xml:"Name,attr"`
	Value string `xml:"Value,attr"`
}

// Event is something that happened, ONVIF Core section 9.4. All the subscriptions of a
// camera share it: nobody writes to one that is published, nor to its slices.
type Event struct {
	Topic        string    // the Path of a Topic
	At           time.Time // by the camera's clock, in UTC
	Operation    string    // "Initialized" or "Changed" for a property, else empty
	Source, Data []Item
}

// ItemType is what an item is: its name, and its type with the prefix of ns.
type ItemType struct{ Name, Type string }

// Topic is a sort of event, with what a client is told of its messages, ONVIF Core
// section 9.4.3.
type Topic struct {
	Path         string // as in tns1:VideoSource/MotionAlarm
	Property     bool   // it has a state, that a new subscription first gets
	Source, Data []ItemType
}

// notification is a wsnt:NotificationMessage, ONVIF Core section 9.4. It names neither
// the subscription nor the producer: both are optional, and the first is forbidden in
// a metadata stream (section 9.2).
type notification struct {
	XMLName xml.Name `xml:"wsnt:NotificationMessage"`
	Topic   struct {
		Dialect string `xml:"Dialect,attr"`
		Path    string `xml:",chardata"`
	} `xml:"wsnt:Topic"`
	Message struct {
		Time      string `xml:"UtcTime,attr"`
		Operation string `xml:"PropertyOperation,attr,omitempty"`
		Source    []Item `xml:"tt:Source>tt:SimpleItem"`
		Data      []Item `xml:"tt:Data>tt:SimpleItem"`
	} `xml:"wsnt:Message>tt:Message"`
}

// Time is an instant as a message writes it, in UTC and to the millisecond. All that tells of
// events writes theirs so, for a client to compare them.
func Time(at time.Time) string { return at.UTC().Format("2006-01-02T15:04:05.000Z") }

// Message is e as encoding/xml writes it, a wsnt:NotificationMessage. Its names have the
// prefixes of ns, and so has the text of its topic: the root around it holds
// ns.Declarations.
func Message(e *Event) any {
	var n notification
	n.Topic.Dialect, n.Topic.Path = DialectConcrete, e.Topic
	n.Message.Time, n.Message.Operation = Time(e.At), e.Operation
	n.Message.Source, n.Message.Data = e.Source, e.Data
	return n
}
