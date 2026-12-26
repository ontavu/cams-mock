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

// Package soap reads and writes the SOAP 1.2 messages ONVIF speaks, over HTTP
// and over UDP alike, and checks the credentials they carry.
//
// What comes in is hostile until it is parsed: Parse returns an error on
// anything it cannot read, and never panics. Its callers bound the size of what
// they give it.
package soap

import (
	"encoding/xml"
	"errors"
	"fmt"
	"maps"
	"strings"
)

const (
	namespaceEnvelope = "http://www.w3.org/2003/05/soap-envelope"
	namespaceError    = "http://www.onvif.org/ver10/error"
	namespaceSecurity = "http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-secext-1.0.xsd"
	namespaceUtility  = "http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-utility-1.0.xsd"

	// NamespaceAddressing is the WS-Addressing WS-Discovery is made over, and
	// namespaceAddressing10 the one ONVIF's event service uses.
	NamespaceAddressing   = "http://schemas.xmlsoap.org/ws/2004/08/addressing"
	namespaceAddressing10 = "http://www.w3.org/2005/08/addressing"
)

// Element is one element of a message, with its names resolved to namespaces.
type Element struct {
	XMLName  xml.Name
	Attrs    []xml.Attr `xml:",any,attr"`
	Text     string     `xml:",chardata"`
	Children []Element  `xml:",any"`
}

// Child is the first child of that name, or nil. A nil element has none.
func (e *Element) Child(space, local string) *Element {
	if e == nil {
		return nil
	}
	for i := range e.Children {
		if e.Children[i].XMLName == (xml.Name{Space: space, Local: local}) {
			return &e.Children[i]
		}
	}
	return nil
}

// Value is the text of the element, trimmed. A nil element has none.
func (e *Element) Value() string {
	if e == nil {
		return ""
	}
	return strings.TrimSpace(e.Text)
}

// Attr is the value of an attribute, and "" when there is none.
func (e *Element) Attr(space, local string) string {
	for _, a := range e.Attrs {
		if a.Name.Space == space && a.Name.Local == local {
			return a.Value
		}
	}
	return ""
}

// Scope adds the prefixes this element declares to those of its parent. A name
// written in the text of an element, as WS-Discovery's types are, means nothing
// without them.
func (e *Element) Scope(outer map[string]string) map[string]string {
	scope := maps.Clone(outer)
	if scope == nil {
		scope = make(map[string]string)
	}
	for _, a := range e.Attrs {
		switch {
		case a.Name.Space == "xmlns":
			scope[a.Name.Local] = a.Value
		case a.Name.Space == "" && a.Name.Local == "xmlns":
			scope[""] = a.Value
		}
	}
	return scope
}

// Message is a SOAP message somebody sent.
type Message struct {
	Envelope Element
	Header   *Element // nil when there is none
	Body     *Element
}

// Parse reads a message. Its error wraps the Fault to answer it with, where an
// answer is due: ONVIF Core section 5.11.2.2, Table 5.
func Parse(data []byte) (Message, error) {
	var m Message
	if err := xml.Unmarshal(data, &m.Envelope); err != nil {
		return Message{}, fmt.Errorf("%w: %w", faultWellFormed, err)
	}
	if m.Envelope.XMLName != (xml.Name{Space: namespaceEnvelope, Local: "Envelope"}) {
		return Message{}, fmt.Errorf("%w: the root is %s", faultVersionMismatch, printable(m.Envelope.XMLName))
	}
	m.Header = m.Envelope.Child(namespaceEnvelope, "Header")
	m.Body = m.Envelope.Child(namespaceEnvelope, "Body")
	if m.Body == nil {
		return Message{}, fmt.Errorf("%w: no Body", faultTag)
	}
	if m.Header != nil {
		for i := range m.Header.Children {
			if block := &m.Header.Children[i]; mandatory(block) && !understood(block) {
				return Message{}, fmt.Errorf("%w: %s", faultMustUnderstand, printable(block.XMLName))
			}
		}
	}
	return m, nil
}

// Operation is the element of the body that says what is asked.
func (m Message) Operation() (*Element, error) {
	if len(m.Body.Children) == 0 {
		return nil, fmt.Errorf("%w: an empty Body", faultTag)
	}
	return &m.Body.Children[0], nil
}

func mandatory(block *Element) bool {
	v := strings.TrimSpace(block.Attr(namespaceEnvelope, "mustUnderstand"))
	return v == "1" || v == "true"
}

func understood(block *Element) bool {
	switch block.XMLName.Space {
	case namespaceSecurity, NamespaceAddressing, namespaceAddressing10:
		return true
	default:
		return false
	}
}

// printable is a name a sender chose, made safe for a log and kept short.
func printable(name xml.Name) string {
	const most = 200
	s := fmt.Sprintf("%q", name.Space+" "+name.Local)
	if len(s) > most {
		s = s[:most] + "..."
	}
	return s
}

// Namespace is a prefix a message declares. The structures given to Marshal
// name their elements with it, as in `xml:"tds:GUID"`: encoding/xml would
// otherwise repeat the whole namespace on every element.
type Namespace struct{ Prefix, URI string }

type envelope struct {
	XMLName    xml.Name   `xml:"env:Envelope"`
	Namespaces []xml.Attr `xml:",any,attr"`
	Header     any
	Body       struct{ Content any } `xml:"env:Body"`
}

// Marshal writes a message. The prefix env is the envelope's, and always
// declared. A header is a structure named env:Header, or nil.
func Marshal(namespaces []Namespace, header, body any) ([]byte, error) {
	out := envelope{Header: header}
	out.Body.Content = body
	for _, ns := range append([]Namespace{{"env", namespaceEnvelope}}, namespaces...) {
		out.Namespaces = append(out.Namespaces, xml.Attr{Name: xml.Name{Local: "xmlns:" + ns.Prefix}, Value: ns.URI})
	}
	data, err := xml.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("soap message: %w", err)
	}
	return append([]byte(xml.Header), data...), nil
}

// FaultOf is the fault to answer err with. An error that wraps none says
// nothing of itself to whoever asked: ONVIF Core section 5.11.2.4.
func FaultOf(err error) *Fault {
	var fault *Fault
	if errors.As(err, &fault) {
		return fault
	}
	return faultAction
}
