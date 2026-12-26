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

// Package filter reads and writes a filter of events, the wsnt:FilterType of
// WS-BaseNotification 1.3 section 4.2, which the media service has in the
// configuration of the metadata, and the event service in a subscription.
//
// It carries the expressions, and does not look into them: what they mean, and whether
// they mean something, is for the package events.
package filter

import (
	"encoding/xml"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"

	"github.com/beevik/etree"
	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/soap"
)

// The expressions of a filter.
const (
	topicExpression = "TopicExpression"
	messageContent  = "MessageContent"
)

// whiteSpace is that of XML 1.0 section 2.3.
const whiteSpace = " \t\r\n"

// Read gives the filter in e, whatever the name of e: the wsnt:TopicExpression inside,
// and the wsnt:MessageContent, or tev:MessageContent as some clients have it, each in
// their order. A nil e, as etree gives for an element that is not there, is an empty
// filter.
//
// Each expression has its text and its dialect without the white space around them, the
// dialect empty when there is none, and the prefixes that its text uses, with the
// namespaces that they stand for where it is written; nil when it uses none. A prefix
// that is declared nowhere is not among them, and events.ParseFilter says so. For that,
// e has to be in its document still, as what is inside the Body of a soap.Request.
//
// Anything else in the filter is refused, for to pass over it would let through events
// that the client did not ask for. That is the only error, and wraps a *soap.Fault,
// s:Sender and ter:InvalidArgVal, whose reason names it. How many expressions there may
// be, and how long, is for the camera to say: see camera.FilterSpec.
//
// The filter keeps nothing of the document, which may be let go.
func Read(e *etree.Element) (camera.FilterSpec, error) {
	if e == nil {
		return camera.FilterSpec{}, nil
	}
	// Once for all the expressions: etree would look at every attribute of the envelope
	// for each prefix.
	around := scope{}
	for at := e; at != nil; at = at.Parent() {
		around.add(at)
	}
	var spec camera.FilterSpec
	for _, token := range e.Child {
		switch token := token.(type) {
		case *etree.CharData:
			if !token.IsWhitespace() {
				return camera.FilterSpec{}, refuse("text that is in no expression")
			}
		case *etree.Element:
			own := scope{}
			own.add(token)
			resolve := func(prefix string) string {
				if namespace, ok := own[prefix]; ok {
					return namespace
				}
				return around[prefix]
			}
			var all *[]camera.Expression
			switch name := (xml.Name{Space: resolve(token.Space), Local: token.Tag}); name {
			case xml.Name{Space: ns.WSNT, Local: topicExpression}:
				all = &spec.Topics
			case xml.Name{Space: ns.WSNT, Local: messageContent}, xml.Name{Space: ns.Event, Local: messageContent}:
				all = &spec.Contents
			default:
				return camera.FilterSpec{}, refuse("%.64q of the namespace %.64q", name.Local, name.Space)
			}
			expression, err := read(token, resolve)
			if err != nil {
				return camera.FilterSpec{}, err
			}
			*all = append(*all, expression)
		}
	}
	return spec, nil
}

// refuse is the fault of a filter that has what it should not.
func refuse(format string, args ...any) *soap.Fault {
	return &soap.Fault{Subcodes: []string{"ter:InvalidArgVal"}, Reason: fmt.Sprintf(
		"the filter has "+format+": want TopicExpression and MessageContent of "+ns.WSNT+" alone", args...)}
}

// read reads one expression, where resolve gives the namespace of a prefix, or "".
func read(e *etree.Element, resolve func(prefix string) string) (camera.Expression, error) {
	var text strings.Builder // etree's own Text stops at the first thing that is no text
	for _, token := range e.Child {
		switch token := token.(type) {
		case *etree.CharData:
			text.WriteString(token.Data)
		case *etree.Element:
			return camera.Expression{}, refuse("an element, %.64q, inside a %s", token.Tag, e.Tag)
		}
	}
	x := camera.Expression{Text: trim(text.String())}
	for _, a := range e.Attr {
		if a.Space == "" && a.Key == "Dialect" {
			x.Dialect = trim(a.Value)
		}
	}
	// A name before a colon is a prefix, but before two it is an axis of XPath, as in
	// child::tt:Data. This goes by the look of the text alone: in a string that is quoted
	// too, a prefix that is declared is kept, for nothing.
	for before, after, found := strings.Cut(x.Text, ":"); found; before, after, found = strings.Cut(after, ":") {
		if rest, axis := strings.CutPrefix(after, ":"); axis {
			after = rest
			continue
		}
		prefix := before[len(strings.TrimRightFunc(before, inName)):]
		prefix = strings.TrimLeftFunc(prefix, func(r rune) bool { return !startsName(r) })
		if namespace := resolve(prefix); prefix != "" && namespace != "" {
			if x.Prefixes == nil {
				x.Prefixes = map[string]string{}
			}
			x.Prefixes[prefix] = namespace
		}
	}
	return x, nil
}

// trim gives a copy: a piece of a string keeps the whole of it, and here the white
// space may be all that a request can hold.
func trim(s string) string { return strings.Clone(strings.Trim(s, whiteSpace)) }

// startsName and inName tell the characters of a name without prefix, Namespaces in XML
// section 3, as events.ParseFilter does.
func startsName(r rune) bool { return r == '_' || unicode.IsLetter(r) }

func inName(r rune) bool {
	return startsName(r) || r == '-' || r == '.' || r == '·' || unicode.IsDigit(r) || unicode.IsMark(r)
}

// scope is the namespaces that prefixes stand for, "" that of a name without one.
type scope map[string]string

// add adds what e declares, but for what is there already: the nearest declaration is
// the one in force. The prefixes xml and xmlns are not to be declared, Namespaces in XML
// section 3, and to repeat such a declaration would spoil a reply.
func (s scope) add(e *etree.Element) {
	for _, a := range e.Attr {
		prefix := a.Key
		switch {
		case a.Space == "" && a.Key == "xmlns":
			prefix = ""
		case a.Space != "xmlns", prefix == "xml", prefix == "xmlns":
			continue
		}
		if _, nearer := s[prefix]; !nearer {
			s[prefix] = a.Value
		}
	}
}

// Element is the filter as an element of that name, given with a prefix of ns as
// "tt:Filter", for encoding/xml: the value of a field of type any, whose own name in its
// tag then counts for nothing. For an empty filter it is nil, which is not written.
//
// Each expression declares its prefixes itself: Read gives the same filter again,
// whatever is declared around it. A prefix that the client declared nowhere is the
// exception: XML has no way to say that it stands for nothing where a reply declares it.
func Element(name string, spec camera.FilterSpec) any {
	if len(spec.Topics)+len(spec.Contents) == 0 {
		return nil
	}
	f := element{XMLName: xml.Name{Local: name}}
	f.add(topicExpression, spec.Topics)
	f.add(messageContent, spec.Contents)
	return f
}

type element struct {
	XMLName     xml.Name
	Expressions []expression
}

type expression struct {
	XMLName  xml.Name
	Prefixes []xml.Attr `xml:",any,attr"`
	Dialect  string     `xml:"Dialect,attr,omitempty"`
	Text     string     `xml:",chardata"`
}

// add names the expressions by their namespace and not by our prefix, which the client
// may have given another meaning: encoding/xml then declares it as the default one, that
// no expression uses.
func (f *element) add(local string, all []camera.Expression) {
	for _, e := range all {
		x := expression{XMLName: xml.Name{Space: ns.WSNT, Local: local}, Dialect: e.Dialect, Text: e.Text}
		for _, prefix := range slices.Sorted(maps.Keys(e.Prefixes)) {
			x.Prefixes = append(x.Prefixes, xml.Attr{Name: xml.Name{Local: "xmlns:" + prefix}, Value: e.Prefixes[prefix]})
		}
		f.Expressions = append(f.Expressions, x)
	}
}
