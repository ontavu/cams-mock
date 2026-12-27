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

// Package ns holds the XML namespaces of ONVIF and their prefixes. ONVIF Core
// section 5.3 lists most of them; the prefixes are not part of the standard, and
// the ones here are those the replies are written with.
package ns

import "encoding/xml"

// The namespaces, each with its prefix at the end of its line.
const (
	SOAP   = "http://www.w3.org/2003/05/soap-envelope"                                            // s
	Schema = "http://www.onvif.org/ver10/schema"                                                  // tt
	Device = "http://www.onvif.org/ver10/device/wsdl"                                             // tds
	Media  = "http://www.onvif.org/ver10/media/wsdl"                                              // trt
	Event  = "http://www.onvif.org/ver10/events/wsdl"                                             // tev
	Topics = "http://www.onvif.org/ver10/topics"                                                  // tns1
	Error  = "http://www.onvif.org/ver10/error"                                                   // ter
	WSNT   = "http://docs.oasis-open.org/wsn/b-2"                                                 // wsnt
	WSTop  = "http://docs.oasis-open.org/wsn/t-1"                                                 // wstop
	WSRF   = "http://docs.oasis-open.org/wsrf/r-2"                                                // wsrf-r
	WSBF   = "http://docs.oasis-open.org/wsrf/bf-2"                                               // wsrf-bf
	WSA    = "http://www.w3.org/2005/08/addressing"                                               // wsa
	WSSE   = "http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-secext-1.0.xsd"  // wsse
	WSU    = "http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-utility-1.0.xsd" // wsu
	XSD    = "http://www.w3.org/2001/XMLSchema"                                                   // xs
)

// Declarations returns the declaration of every namespace, for the root of a
// reply whose elements are named with their prefix, as in `xml:"trt:Profiles"`.
// The slice is the caller's own.
func Declarations() []xml.Attr {
	// The table of the prefixes, made anew so that nothing can write to it.
	return []xml.Attr{
		declare("s", SOAP),
		declare("tt", Schema),
		declare("tds", Device),
		declare("trt", Media),
		declare("tev", Event),
		declare("tns1", Topics),
		declare("ter", Error),
		declare("wsnt", WSNT),
		declare("wstop", WSTop),
		declare("wsrf-r", WSRF),
		declare("wsrf-bf", WSBF),
		declare("wsa", WSA),
		declare("wsse", WSSE),
		declare("wsu", WSU),
		declare("xs", XSD),
	}
}

// declare spells the prefix into the local name: encoding/xml writes a name with
// no Space as it stands.
func declare(prefix, namespace string) xml.Attr {
	return xml.Attr{Name: xml.Name{Local: "xmlns:" + prefix}, Value: namespace}
}
