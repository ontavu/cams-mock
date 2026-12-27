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
	"cmp"
	"encoding/xml"
	"errors"
	"fmt"
	"strings"

	"github.com/beevik/etree"
	"github.com/ontavu/cams-mock/internal/ns"
)

// The bounds of a request, beside that of its size: they are on the work and the
// memory it asks for. The largest that a camera is sent has a few hundred elements,
// and as many attributes.
const (
	maxElements     = 4096 // each "<" counts for one, that of an end tag or a comment too
	maxAttributes   = 4096 // each "=" counts for one, wherever it is
	maxDepth        = 64   // elements, one inside the other
	maxHeaderBlocks = 64
	maxMessageID    = 1024 // bytes; it is sent back

	// maxNamesakes is how many attributes of a block of the header, or elements in a
	// Security or in a token, may have the local name that is looked for there,
	// whatever their namespace. To find the namespace of one, etree looks at all the
	// attributes of its element and of those above it.
	maxNamesakes = 4
)

// byteOrderMark may start a document in UTF-8, XML 1.0 section 4.3.3.
const byteOrderMark = "\ufeff"

// message is what a request says.
type message struct {
	body     *etree.Element   // the element of the operation
	security []*etree.Element // every wsse:Security: there should be one at most
	to, id   string           // wsa:To and wsa:MessageID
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

// readHeader reads all the blocks before it refuses one for its mustUnderstand, for
// the identifier.
func (m *message) readHeader(header *etree.Element) error {
	blocks := header.ChildElements()
	if len(blocks) > maxHeaderBlocks {
		return notWellFormed("want at most %d blocks in the Header", maxHeaderBlocks)
	}
	var malformed, refused error
	for _, block := range blocks {
		switch name := nameOf(block); {
		case name == xml.Name{Space: ns.WSSE, Local: "Security"}:
			m.security = append(m.security, block)
		case name == xml.Name{Space: ns.WSA, Local: "To"}:
			m.to = textOf(block)
		case name == xml.Name{Space: ns.WSA, Local: "MessageID"}:
			id := textOf(block)
			if len(id) > maxMessageID {
				return generic(false, "ter:InvalidArgVal", "Argument Value Invalid",
					fmt.Sprintf("the MessageID is over %d bytes", maxMessageID))
			}
			// It is kept as long as the operation takes, and may be a small part of a long text.
			m.id = strings.Clone(id)
		case name.Space != ns.WSA:
			must, err := mustUnderstand(block)
			malformed = cmp.Or(malformed, err)
			if must {
				refused = &Fault{code: "s:MustUnderstand", Reason: "SOAP header blocks not understood"}
			}
		}
	}
	return cmp.Or(malformed, refused)
}

// mustUnderstand is the attribute of SOAP 1.2 part 1 section 5.2.3.
func mustUnderstand(block *etree.Element) (must bool, err error) {
	namesakes := 0
	for i := range block.Attr {
		a := &block.Attr[i]
		if a.Key != "mustUnderstand" {
			continue
		}
		if namesakes++; namesakes > maxNamesakes {
			return false, notWellFormed("want at most %d attributes mustUnderstand in a block of the Header", maxNamesakes)
		}
		if a.NamespaceURI() == ns.SOAP {
			value, _ := parseBool(a.Value)
			must = must || value
		}
	}
	return must, nil
}

// onlyChild gives the child of an element that has a name, and nil without one.
// Its error, for more than one, says nothing that the client wrote.
func onlyChild(e *etree.Element, name xml.Name) (*etree.Element, error) {
	var found *etree.Element
	namesakes := 0
	for child := range e.ChildElementsSeq() {
		if child.Tag != name.Local {
			continue
		}
		if namesakes++; namesakes > maxNamesakes {
			return nil, fmt.Errorf("there are over %d of %s", maxNamesakes, name.Local)
		}
		if child.NamespaceURI() != name.Space {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("there is more than one %s", name.Local)
		}
		found = child
	}
	return found, nil
}

// readXML gives the root of a document. etree reads more than XML: several roots,
// or none, with text around them, and a DTD anywhere. Its ValidateInput sees but
// a part of that, and refuses a line's end after the root.
func readXML(data []byte) (*etree.Element, error) {
	// Before a tree is built, which can take seventy times the memory of the text.
	if bytes.Count(data, []byte("<")) > maxElements {
		return nil, notWellFormed("want at most %d tags", maxElements)
	}
	if bytes.Count(data, []byte("=")) > maxAttributes {
		return nil, notWellFormed("want at most %d attributes", maxAttributes)
	}
	doc := etree.NewDocument()
	doc.ReadSettings.MaxDepth = maxDepth
	err := doc.ReadFromBytes(bytes.TrimPrefix(data, []byte(byteOrderMark)))
	if errors.Is(err, etree.ErrMaxDepth) {
		return nil, notWellFormed("want elements at most %d deep", maxDepth)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %s", notWellFormed("this is not XML"), whyNotXML(err))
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

// whyNotXML is for the log: where a request stops being XML, and why when that is
// one of the usual mistakes. The error itself is not told, for it repeats a part of
// the request, which can be a password.
func whyNotXML(err error) string {
	var syntax *xml.SyntaxError
	switch {
	case errors.As(err, &syntax):
		// How encoding/xml starts its messages.
		for _, kind := range []string{
			"unexpected EOF", "expected element name", "expected attribute name", "attribute name without =",
			"unquoted or missing attribute value", "unescaped < inside quoted string",
			"invalid character entity", "invalid XML name", "invalid UTF-8", "illegal character code",
		} {
			if strings.HasPrefix(syntax.Msg, kind) {
				return fmt.Sprintf("line %d: %s", syntax.Line, kind)
			}
		}
		return fmt.Sprintf("line %d", syntax.Line)
	case errors.Is(err, etree.ErrXML):
		return "the tags do not match"
	default:
		return "its version may be another than 1.0"
	}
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

// textOf is the text of an element, without the white space around it, and "" for a
// nil.
func textOf(e *etree.Element) string {
	if e == nil {
		return ""
	}
	return strings.Trim(e.Text(), whiteSpace)
}

// reply is the envelope of what is sent. Its elements are named with the prefixes
// that ns declares, as those of what is inside.
type reply struct {
	XMLName    xml.Name    `xml:"s:Envelope"`
	Namespaces []xml.Attr  `xml:",any,attr"`
	Header     *Addressing `xml:"s:Header"`
	Body       raw         `xml:"s:Body"`
}

// Addressing has the WS-Addressing properties of a message that is sent, ONVIF Core section
// 9. An empty one is left out.
type Addressing struct {
	Action    string `xml:"wsa:Action,omitempty"`
	MessageID string `xml:"wsa:MessageID,omitempty"`
	RelatesTo string `xml:"wsa:RelatesTo,omitempty"`
	To        string `xml:"wsa:To,omitempty"`
}

// raw is what was marshalled already.
type raw struct {
	XML []byte `xml:",innerxml"`
}

// WriteMessage gives the document of a message whose body is content, which is as what a
// Handle returns. The handler writes its replies with it, and a service the messages that it
// sends unasked, as a notification.
func WriteMessage(header Addressing, content any) ([]byte, error) {
	body, err := element(content)
	if err != nil {
		return nil, err
	}
	r := reply{Namespaces: ns.Declarations(), Body: body}
	if header != (Addressing{}) {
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
