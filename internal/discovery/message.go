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

// Package discovery makes the camera found on a link, as WS-Discovery has it:
// it says Hello when it comes, answers the Probes it matches, and says Bye.
//
// It speaks the April 2005 draft of WS-Discovery, which ONVIF Core section 7
// pins, and no other version. It does not answer a Resolve, which ONVIF Core
// section 7.3.4 recommends: what one asks for, the addresses of the camera, is
// in every Hello and every ProbeMatch, and no client of Cams sends any.
package discovery

import (
	"encoding/xml"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/cams-mock/internal/soap"
)

const (
	namespaceDiscovery = "http://schemas.xmlsoap.org/ws/2005/04/discovery"
	namespaceDevice    = "http://www.onvif.org/ver10/device/wsdl"
	namespaceNetwork   = "http://www.onvif.org/ver10/network/wsdl"

	actionProbe        = namespaceDiscovery + "/Probe"
	actionProbeMatches = namespaceDiscovery + "/ProbeMatches"
	actionHello        = namespaceDiscovery + "/Hello"
	actionBye          = namespaceDiscovery + "/Bye"

	toEverybody = "urn:schemas-xmlsoap-org:ws:2005:04:discovery"
	toTheSender = soap.NamespaceAddressing + "/role/anonymous"

	// The rules a Probe may ask its scopes to be matched by. A Probe that asks for
	// another is dropped, as ONVIF Core section 7.3.6 has it for a multicast one.
	matchByURI    = namespaceDiscovery + "/rfc3986"
	matchByString = namespaceDiscovery + "/strcmp0"

	// maxMessageID bounds the one thing of a Probe that its answer repeats. The
	// identifiers of this protocol are URIs of some fifty characters.
	maxMessageID = 512
)

// types are what an ONVIF device is: tds:Device is ONVIF Core section 7.3.2.1,
// and dn:NetworkVideoTransmitter the name ONVIF 1.0 had for a camera, which
// clients still look for.
var types = []xml.Name{
	{Space: namespaceDevice, Local: "Device"},
	{Space: namespaceNetwork, Local: "NetworkVideoTransmitter"},
}

const typesText = "tds:Device dn:NetworkVideoTransmitter"

var namespaces = []soap.Namespace{
	{Prefix: "wsa", URI: soap.NamespaceAddressing},
	{Prefix: "d", URI: namespaceDiscovery},
	{Prefix: "tds", URI: namespaceDevice},
	{Prefix: "dn", URI: namespaceNetwork},
}

// Target is what discovery says of the camera.
type Target struct {
	// EndpointReference identifies it: a URN:UUID, ONVIF Core section 7.3.1.
	EndpointReference string
	Scopes            []string
	// XAddrs are the addresses of its device service.
	XAddrs []string
}

// probe is a Probe somebody sent.
type probe struct {
	messageID string
	types     []xml.Name
	scopes    []string
	matchBy   string
}

// errNotAProbe is what every message but a Probe is, those of the other cameras
// of the link included.
const errNotAProbe = utils.ConstError("not a Probe")

// parseProbe reads a datagram.
func parseProbe(data []byte) (probe, error) {
	m, err := soap.Parse(data)
	if err != nil {
		return probe{}, err
	}
	if action := m.Header.Child(soap.NamespaceAddressing, "Action").Value(); action != actionProbe {
		return probe{}, errNotAProbe
	}
	asked := m.Body.Child(namespaceDiscovery, "Probe")
	if asked == nil {
		return probe{}, errors.New("a Probe with no Probe in its body")
	}
	p := probe{
		messageID: m.Header.Child(soap.NamespaceAddressing, "MessageID").Value(),
		matchBy:   matchByURI,
	}
	if p.messageID == "" || len(p.messageID) > maxMessageID {
		return probe{}, fmt.Errorf("a Probe with a message identifier of %d bytes", len(p.messageID))
	}
	if t := asked.Child(namespaceDiscovery, "Types"); t != nil {
		// A type is a name written in text: its prefix is declared by the element
		// that holds it, or by one of those around.
		scope := t.Scope(asked.Scope(m.Body.Scope(m.Envelope.Scope(nil))))
		for _, name := range strings.Fields(t.Text) {
			prefix, local, found := strings.Cut(name, ":")
			if !found {
				prefix, local = "", name
			}
			p.types = append(p.types, xml.Name{Space: scope[prefix], Local: local})
		}
	}
	if s := asked.Child(namespaceDiscovery, "Scopes"); s != nil {
		p.scopes = strings.Fields(s.Text)
		if rule := strings.TrimSpace(s.Attr("", "MatchBy")); rule != "" {
			p.matchBy = rule
		}
	}
	return p, nil
}

// matches reports whether a Probe looks for the target: every type and every
// scope it names has to be the target's.
func (t Target) matches(p probe) bool {
	for _, want := range p.types {
		if !slices.Contains(types, want) {
			return false
		}
	}
	var same func(want, have string) bool
	switch p.matchBy {
	case matchByURI:
		same = scopeWithin
	case matchByString:
		same = func(want, have string) bool { return want == have }
	default:
		return false
	}
	for _, want := range p.scopes {
		if !slices.ContainsFunc(t.Scopes, func(have string) bool { return same(want, have) }) {
			return false
		}
	}
	return true
}

// scopeWithin is WS-Discovery's rule rfc3986, section 5.1: the same scheme and
// the same authority, in any case, and a path whose segments are the first of
// the other's. A query and a fragment do not count.
func scopeWithin(want, have string) bool {
	w, err := url.Parse(want)
	if err != nil {
		return false
	}
	h, err := url.Parse(have)
	if err != nil {
		return false
	}
	if !strings.EqualFold(w.Scheme, h.Scheme) || !strings.EqualFold(w.Host, h.Host) || w.Opaque != h.Opaque {
		return false
	}
	wanted, had := segments(w), segments(h)
	if slices.Contains(wanted, ".") || slices.Contains(wanted, "..") || len(wanted) > len(had) {
		return false
	}
	return slices.Equal(wanted, had[:len(wanted)])
}

func segments(u *url.URL) []string {
	path := strings.Trim(u.EscapedPath(), "/")
	if path == "" {
		return nil
	}
	return strings.Split(path, "/")
}

type header struct {
	XMLName   xml.Name `xml:"env:Header"`
	MessageID string   `xml:"wsa:MessageID"`
	RelatesTo string   `xml:"wsa:RelatesTo,omitempty"`
	To        string   `xml:"wsa:To"`
	Action    string   `xml:"wsa:Action"`
	// Sequence lets a client put the messages of one camera in order: section 7 of
	// WS-Discovery.
	Sequence struct {
		Instance int64  `xml:"InstanceId,attr"`
		Number   uint64 `xml:"MessageNumber,attr"`
	} `xml:"d:AppSequence"`
}

// description is a Hello, a Bye or one match of a Probe, which say the same of
// a camera but for its name.
type description struct {
	XMLName  xml.Name
	Address  string `xml:"wsa:EndpointReference>wsa:Address"`
	Types    string `xml:"d:Types,omitempty"`
	Scopes   string `xml:"d:Scopes,omitempty"`
	XAddrs   string `xml:"d:XAddrs,omitempty"`
	Metadata int    `xml:"d:MetadataVersion,omitempty"`
}

func (t Target) describe(element string) description {
	return description{
		XMLName:  xml.Name{Local: element},
		Address:  t.EndpointReference,
		Types:    typesText,
		Scopes:   strings.Join(t.Scopes, " "),
		XAddrs:   strings.Join(t.XAddrs, " "),
		Metadata: 1,
	}
}
