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

// Package discovery is WS-Discovery for the cameras of a process, in the version
// of April 2005 that ONVIF Core section 7 requires: each camera says Hello and
// Bye, and answers a Probe or a Resolve, as if it were alone.
package discovery

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/uuid"
)

// The namespaces of the messages, beside those of internal/ns. That of addressing
// is not the one there: WS-Discovery of 2005 is written with the older.
const (
	nsDiscovery  = "http://schemas.xmlsoap.org/ws/2005/04/discovery"  // d
	nsAddressing = "http://schemas.xmlsoap.org/ws/2004/08/addressing" // wsa
	nsNetwork    = "http://www.onvif.org/ver10/network/wsdl"          // dn
)

// whiteSpace is that of XML 1.0 section 2.3. What package strings takes for white space
// has more in it, which is text to whoever sends it.
const whiteSpace = " \t\r\n"

// The limits of a request: more of anything, and it is dropped.
const (
	maxDatagram  = 64 << 10
	maxMessageID = 128 // bytes, as an answer writes it
	maxTypes     = 32
	maxScopes    = 32
)

// kind is what a message is, as its action and its body name it.
type kind string

const (
	hello          kind = "Hello"
	bye            kind = "Bye"
	probe          kind = "Probe"
	probeMatches   kind = "ProbeMatches"
	resolve        kind = "Resolve"
	resolveMatches kind = "ResolveMatches"
)

// request is a Probe or a Resolve.
type request struct {
	kind      kind
	messageID string
	// Of a Probe: what the camera has to be, all of it.
	types   []xml.Name
	scopes  []string
	matchBy string // the rule for the scopes, empty when none is named
	// Of a Resolve: the address of the endpoint looked for.
	endpoint string
}

// requestEnvelope is what is read of a request. The elements are known by their
// namespaces, and the rest is skipped. Each list of attributes is there for the
// prefixes that it declares. What there may be one of is a list too, for the decoder
// would make one of two: the text of the last, with the attributes of both.
type requestEnvelope struct {
	XMLName xml.Name   `xml:"http://www.w3.org/2003/05/soap-envelope Envelope"`
	Attrs   []xml.Attr `xml:",any,attr"`
	Header  struct {
		MessageIDs []string `xml:"http://schemas.xmlsoap.org/ws/2004/08/addressing MessageID"`
	} `xml:"http://www.w3.org/2003/05/soap-envelope Header"`
	Bodies []struct {
		Attrs  []xml.Attr `xml:",any,attr"`
		Probes []struct {
			Attrs []xml.Attr `xml:",any,attr"`
			Types []struct {
				Attrs []xml.Attr `xml:",any,attr"`
				Names string     `xml:",chardata"`
			} `xml:"http://schemas.xmlsoap.org/ws/2005/04/discovery Types"`
			Scopes []struct {
				MatchBy string `xml:"MatchBy,attr"`
				URIs    string `xml:",chardata"`
			} `xml:"http://schemas.xmlsoap.org/ws/2005/04/discovery Scopes"`
		} `xml:"http://schemas.xmlsoap.org/ws/2005/04/discovery Probe"`
		Resolves []struct {
			Address string `xml:"http://schemas.xmlsoap.org/ws/2004/08/addressing EndpointReference>Address"`
		} `xml:"http://schemas.xmlsoap.org/ws/2005/04/discovery Resolve"`
	} `xml:"http://www.w3.org/2003/05/soap-envelope Body"`
}

// parse reads a datagram, and gives false for anything but a Probe or a Resolve
// that is well formed and within the limits. Nobody is told why: ONVIF Core
// section 7.3.6 wants such a datagram ignored in silence.
//
// The decoder skips what it is not asked for without recursion, so the depth of a
// document costs no stack.
func parse(datagram []byte) (request, bool) {
	const byteOrderMark = "\ufeff"
	d := xml.NewDecoder(bytes.NewReader(bytes.TrimPrefix(datagram, []byte(byteOrderMark))))
	root, ok := rootOf(d)
	if !ok {
		return request{}, false
	}
	var e requestEnvelope
	if err := d.DecodeElement(&e, &root); err != nil {
		return request{}, false
	}
	if _, err := tokenOf(d); !errors.Is(err, io.EOF) {
		return request{}, false // there is something after the envelope
	}
	if len(e.Header.MessageIDs) != 1 || len(e.Bodies) != 1 {
		return request{}, false
	}

	id := strings.Trim(e.Header.MessageIDs[0], whiteSpace)
	var written bytes.Buffer // an answer repeats it, and writes & as &amp;
	if err := xml.EscapeText(&written, []byte(id)); err != nil || id == "" || written.Len() > maxMessageID {
		return request{}, false
	}
	// A copy: the identifier is kept, and would keep with it all the white space that
	// came around it.
	q := request{messageID: strings.Clone(id)}

	body := e.Bodies[0]
	switch {
	case len(body.Probes) == 1 && len(body.Resolves) == 0:
		q.kind = probe
		p := body.Probes[0]
		if len(p.Types) > 1 || len(p.Scopes) > 1 {
			return request{}, false
		}
		for _, t := range p.Types {
			names := listOf(t.Names)
			if len(names) > maxTypes {
				return request{}, false
			}
			q.types = qualified(names, t.Attrs, p.Attrs, body.Attrs, e.Attrs)
		}
		for _, s := range p.Scopes {
			q.scopes, q.matchBy = listOf(s.URIs), s.MatchBy
			if len(q.scopes) > maxScopes {
				return request{}, false
			}
		}
	case len(body.Resolves) == 1 && len(body.Probes) == 0:
		q.kind = resolve
		q.endpoint = strings.Trim(body.Resolves[0].Address, whiteSpace)
	default:
		return request{}, false
	}
	return q, true
}

// listOf gives the items of a list, which white space parts.
func listOf(text string) []string {
	return strings.FieldsFunc(text, func(r rune) bool { return strings.ContainsRune(whiteSpace, r) })
}

// rootOf finds the element that a document is. What XML allows before it is
// skipped, but for a DTD: no message has one.
func rootOf(d *xml.Decoder) (xml.StartElement, bool) {
	for {
		token, err := tokenOf(d)
		if err != nil {
			return xml.StartElement{}, false
		}
		switch t := token.(type) {
		case xml.StartElement:
			return t, true
		case xml.ProcInst, xml.Comment:
		default:
			return xml.StartElement{}, false
		}
	}
}

// tokenOf gives the next token that is not white space.
func tokenOf(d *xml.Decoder) (xml.Token, error) {
	for {
		token, err := d.Token()
		if text, ok := token.(xml.CharData); ok && len(bytes.Trim(text, whiteSpace)) == 0 {
			continue
		}
		return token, err
	}
}

// qualified gives names their namespaces, from the declarations of the elements
// they are in, the innermost first. A name whose prefix is not declared gets none.
func qualified(names []string, elements ...[]xml.Attr) []xml.Name {
	var all []xml.Name
	for _, name := range names {
		prefix, local, found := strings.Cut(name, ":")
		declaration := xml.Name{Space: "xmlns", Local: prefix}
		if !found {
			local, declaration = name, xml.Name{Local: "xmlns"}
		}
		all = append(all, xml.Name{Space: declared(declaration, elements), Local: local})
	}
	return all
}

func declared(declaration xml.Name, elements [][]xml.Attr) string {
	for _, attrs := range elements {
		for _, a := range attrs {
			if a.Name == declaration {
				return a.Value
			}
		}
	}
	return ""
}

// types is what every camera is: the type that ONVIF Core section 7.3.2.1 asks
// for, and that of ONVIF 1, which clients still look for.
const types = "dn:NetworkVideoTransmitter tds:Device"

// Where messages go, as they say it themselves.
const (
	toEverybody = "urn:schemas-xmlsoap-org:ws:2005:04:discovery"
	toRequester = nsAddressing + "/role/anonymous"
)

// sequence is the d:AppSequence of a message, which gives their order to those of
// one sender: WS-Discovery, April 2005, appendix I.
type sequence struct {
	InstanceID    int64  `xml:"InstanceId,attr"` // it goes up from a start of the process to the next
	MessageNumber uint64 `xml:"MessageNumber,attr"`
}

// envelope is a message to send. Its names carry their prefixes, which compose
// declares at the root.
type envelope struct {
	XMLName    xml.Name   `xml:"s:Envelope"`
	Namespaces []xml.Attr `xml:",any,attr"`
	Action     string     `xml:"s:Header>wsa:Action"`
	MessageID  string     `xml:"s:Header>wsa:MessageID"`
	RelatesTo  string     `xml:"s:Header>wsa:RelatesTo,omitempty"`
	To         string     `xml:"s:Header>wsa:To"`
	Sequence   sequence   `xml:"s:Header>d:AppSequence"`
	Body       struct {
		Hello        *service  `xml:"d:Hello"`
		Bye          *endpoint `xml:"d:Bye"`
		ProbeMatch   *service  `xml:"d:ProbeMatches>d:ProbeMatch"`
		ResolveMatch *service  `xml:"d:ResolveMatches>d:ResolveMatch"`
	} `xml:"s:Body"`
}

// endpoint names a camera: ONVIF Core section 7.3.1.
type endpoint struct {
	Address string `xml:"wsa:EndpointReference>wsa:Address"`
}

// service is all that discovery tells of a camera: ONVIF Core section 7.3.2.
type service struct {
	endpoint
	Types           string `xml:"d:Types"`
	Scopes          string `xml:"d:Scopes"`
	XAddrs          string `xml:"d:XAddrs"`
	MetadataVersion uint32 `xml:"d:MetadataVersion"`
}

// compose writes a message about t, as t is now. relatesTo is the identifier of
// the request that it answers, and empty for a Hello or a Bye.
func compose(k kind, t Target, relatesTo string, id uuid.UUID, seq sequence) ([]byte, error) {
	e := envelope{
		Namespaces: []xml.Attr{
			{Name: xml.Name{Local: "xmlns:s"}, Value: ns.SOAP},
			{Name: xml.Name{Local: "xmlns:wsa"}, Value: nsAddressing},
			{Name: xml.Name{Local: "xmlns:d"}, Value: nsDiscovery},
			{Name: xml.Name{Local: "xmlns:dn"}, Value: nsNetwork},
			{Name: xml.Name{Local: "xmlns:tds"}, Value: ns.Device},
		},
		Action:    nsDiscovery + "/" + string(k),
		MessageID: id.URN(),
		RelatesTo: relatesTo,
		To:        toEverybody,
		Sequence:  seq,
	}
	if relatesTo != "" {
		e.To = toRequester
	}
	about := endpoint{Address: t.UUID().URN()}
	if k == bye {
		e.Body.Bye = &about
	} else {
		// The version is read first. A change in between then leaves the message with a
		// version older than what it tells, and the Hello that follows, with a higher one,
		// has a client ask again. Read last, the new version would go with the old scopes,
		// and a client that goes by the version would keep them.
		version := t.MetadataVersion()
		all := &service{
			endpoint:        about,
			Types:           types,
			Scopes:          strings.Join(t.ScopeURIs(), " "),
			XAddrs:          t.XAddr(),
			MetadataVersion: version,
		}
		switch k {
		case hello:
			e.Body.Hello = all
		case probeMatches:
			e.Body.ProbeMatch = all
		case resolveMatches:
			e.Body.ResolveMatch = all
		}
	}
	text, err := xml.Marshal(e)
	if err != nil {
		return nil, fmt.Errorf("write a %s: %w", k, err)
	}
	return append([]byte(xml.Header), text...), nil
}
