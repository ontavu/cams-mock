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

// Package soap is what every service of a camera shares: SOAP 1.2 over HTTP, its
// faults, and who may ask for what, after ONVIF Core sections 5.6 to 5.13. It
// hands the operations to the services, and knows of no camera.
package soap

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"strings"

	"github.com/beevik/etree"
	"github.com/ontavu/cams-mock/internal/ns"
)

// The bounds of a request, beside that of its size. The headers are those of the
// envelope: finding the namespace of each walks up to the root.
const (
	maxDepth        = 64 // elements, one inside the other
	maxHeaderBlocks = 64
	maxMessageID    = 1024 // bytes; it is sent back
)

// byteOrderMark may start a document in UTF-8, XML 1.0 section 4.3.3.
const byteOrderMark = "\ufeff"

// message is what a request says.
type message struct {
	body     *etree.Element // the element of the operation
	security *etree.Element // wsse:Security, nil without one
	to, id   string         // wsa:To and wsa:MessageID
}

// readMessage reads a request. With an error, which wraps a *Fault, the message has
// what was read before it: the fault goes with the identifier too.
func readMessage(data []byte) (message, error) {
	var m message
	envelope, err := readXML(data)
	if err != nil {
		return m, err
	}
	if nameOf(envelope) != (xml.Name{Space: ns.SOAP, Local: "Envelope"}) {
		return m, &Fault{code: "s:VersionMismatch", Reason: "SOAP version mismatch"}
	}
	// SOAP 1.2 part 1 section 5.1: at most one header, then a body.
	parts := envelope.ChildElements()
	if len(parts) > 0 && nameOf(parts[0]) == (xml.Name{Space: ns.SOAP, Local: "Header"}) {
		if err := m.readHeader(parts[0]); err != nil {
			return m, err
		}
		parts = parts[1:]
	}
	if len(parts) != 1 || nameOf(parts[0]) != (xml.Name{Space: ns.SOAP, Local: "Body"}) {
		return m, notWellFormed("want at most one Header, then one Body, in the Envelope")
	}
	operations := parts[0].ChildElements()
	if len(operations) != 1 {
		return m, notWellFormed("want one element in the Body")
	}
	m.body = operations[0]
	return m, nil
}

// readHeader reads all the blocks before it refuses one, for the identifier.
func (m *message) readHeader(header *etree.Element) error {
	blocks := header.ChildElements()
	if len(blocks) > maxHeaderBlocks {
		return notWellFormed("want at most %d blocks in the Header", maxHeaderBlocks)
	}
	var refused error
	for _, block := range blocks {
		switch name := nameOf(block); {
		case name == xml.Name{Space: ns.WSSE, Local: "Security"}:
			m.security = block
		case name == xml.Name{Space: ns.WSA, Local: "To"}:
			m.to = textOf(block)
		case name == xml.Name{Space: ns.WSA, Local: "MessageID"}:
			id := textOf(block)
			if len(id) > maxMessageID {
				return generic(false, "ter:InvalidArgVal", "Argument Value Invalid",
					fmt.Sprintf("the MessageID is over %d bytes", maxMessageID))
			}
			m.id = id
		case name.Space != ns.WSA && mustUnderstand(block):
			refused = &Fault{code: "s:MustUnderstand", Reason: "SOAP header blocks not understood"}
		}
	}
	return refused
}

// mustUnderstand is the attribute of SOAP 1.2 part 1 section 5.2.3.
func mustUnderstand(block *etree.Element) bool {
	for i := range block.Attr {
		if a := &block.Attr[i]; a.Key == "mustUnderstand" && a.NamespaceURI() == ns.SOAP {
			value, _ := parseBool(a.Value)
			return value
		}
	}
	return false
}

// readXML gives the root of a document. etree reads more than XML: several roots,
// or none, with text around them, and a DTD anywhere. Its ValidateInput sees but
// a part of that, and refuses a line's end after the root.
func readXML(data []byte) (*etree.Element, error) {
	doc := etree.NewDocument()
	doc.ReadSettings.MaxDepth = maxDepth
	err := doc.ReadFromBytes(bytes.TrimPrefix(data, []byte(byteOrderMark)))
	if errors.Is(err, etree.ErrMaxDepth) {
		return nil, notWellFormed("want elements at most %d deep", maxDepth)
	}
	if err != nil {
		// For the log alone, and cut: it can repeat what the client sent.
		return nil, fmt.Errorf("%w: %.*s", notWellFormed("this is not XML"), maxQuoted, err.Error())
	}
	// The depth is known to be small from here on.
	if hasDirective(&doc.Element) {
		return nil, notWellFormed("a DTD is not accepted")
	}
	root := doc.Root()
	if root == nil {
		return nil, notWellFormed("there is no element")
	}
	for i, token := range doc.Child {
		switch token := token.(type) {
		case *etree.CharData:
			if !token.IsWhitespace() {
				return nil, notWellFormed("there is text outside the Envelope")
			}
		default:
			if i > root.Index() {
				return nil, notWellFormed("there is something after the Envelope")
			}
		}
	}
	return root, nil
}

// hasDirective tells whether there is a <!DOCTYPE …> or the like below e.
func hasDirective(e *etree.Element) bool {
	for _, token := range e.Child {
		switch token := token.(type) {
		case *etree.Directive:
			return true
		case *etree.Element:
			if hasDirective(token) {
				return true
			}
		}
	}
	return false
}

func notWellFormed(format string, args ...any) *Fault {
	return generic(false, "ter:WellFormed", "Well-formed Error", fmt.Sprintf(format, args...))
}

func nameOf(e *etree.Element) xml.Name { return xml.Name{Space: e.NamespaceURI(), Local: e.Tag} }

// textOf is the text of an element, without the white space around it.
func textOf(e *etree.Element) string { return strings.Trim(e.Text(), whiteSpace) }

// reply is the envelope of what is sent. Its elements are named with the prefixes
// that ns declares, as those of what is inside.
type reply struct {
	XMLName    xml.Name   `xml:"s:Envelope"`
	Namespaces []xml.Attr `xml:",any,attr"`
	Header     *addressed `xml:"s:Header"`
	Body       raw        `xml:"s:Body"`
}

// addressed has the WS-Addressing properties of a reply, ONVIF Core section 9.
type addressed struct {
	Action    string `xml:"wsa:Action,omitempty"`
	RelatesTo string `xml:"wsa:RelatesTo,omitempty"`
}

// raw is what was marshalled already.
type raw struct {
	XML []byte `xml:",innerxml"`
}

// writeMessage gives the document of a reply whose body is content.
func writeMessage(header addressed, content any) ([]byte, error) {
	body, err := element(content)
	if err != nil {
		return nil, err
	}
	r := reply{Namespaces: ns.Declarations(), Body: body}
	if header != (addressed{}) {
		r.Header = &header
	}
	document, err := xml.Marshal(r)
	if err != nil {
		return nil, fmt.Errorf("write the envelope: %w", err)
	}
	return append([]byte(xml.Header), document...), nil
}

// element marshals what goes inside another, which has to be something:
// encoding/xml writes nothing for a nil.
func element(content any) (raw, error) {
	text, err := xml.Marshal(content)
	if err != nil {
		return raw{}, fmt.Errorf("write %T: %w", content, err)
	}
	if len(text) == 0 {
		return raw{}, fmt.Errorf("write %T: it gives no element", content)
	}
	return raw{text}, nil
}
