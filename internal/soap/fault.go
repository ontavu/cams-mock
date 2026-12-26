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

package soap

import (
	"encoding/xml"
	"net/http"
	"strings"
)

// Fault is a SOAP 1.2 fault. Its codes and its reasons are those of ONVIF Core
// section 5.11.2.2, Table 5, where both are normative.
type Fault struct {
	code     string
	subcodes []string // the outermost first
	reason   string
}

var (
	faultWellFormed      = &Fault{"env:Sender", []string{"ter:WellFormed"}, "Well-formed Error"}
	faultTag             = &Fault{"env:Sender", []string{"ter:Tag"}, "No Tag"}
	faultVersionMismatch = &Fault{"env:VersionMismatch", nil, "SOAP version mismatch"}
	faultMustUnderstand  = &Fault{"env:MustUnderstand", nil, "SOAP header blocks not understood"}
	faultNotAuthorized   = &Fault{"env:Sender", []string{"ter:NotAuthorized"}, "Sender not Authorized"}
	faultAction          = &Fault{"env:Receiver", []string{"ter:Action"}, "Action Failed"}

	// UnknownAction answers what is no operation of the service.
	UnknownAction = &Fault{"env:Sender", []string{"ter:UnknownAction"}, "Unknown Action"}
	// ActionNotSupported answers an operation the mock does not implement.
	ActionNotSupported = &Fault{"env:Receiver", []string{"ter:ActionNotSupported"}, "Optional Action Not Implemented"}
	// NoSuchService answers a category of services the mock does not have.
	NoSuchService = &Fault{"env:Receiver", []string{"ter:ActionNotSupported", "ter:NoSuchService"},
		"Optional Action Not Implemented"}
	// InvalidArgVal answers an argument out of what it may be.
	InvalidArgVal = &Fault{"env:Sender", []string{"ter:InvalidArgVal"}, "Argument Value Invalid"}
	// NoProfile answers a media profile the camera does not have.
	NoProfile = &Fault{"env:Sender", []string{"ter:InvalidArgVal", "ter:NoProfile"}, "Argument Value Invalid"}
)

func (f *Fault) Error() string {
	return strings.Join(append([]string{f.code}, f.subcodes...), "/")
}

// Status is the HTTP status a fault travels under: SOAP 1.2 Part 2 section
// 7.5.2.2, Table 20, where the sender's faults are 400 and every other is 500.
func (f *Fault) Status() int {
	if f.code == "env:Sender" {
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

type faultCode struct {
	Value   string     `xml:"env:Value"`
	Subcode *faultCode `xml:"env:Subcode"`
}

type faultText struct {
	Lang string `xml:"xml:lang,attr"`
	Text string `xml:",chardata"`
}

// Marshal writes the message that carries the fault.
func (f *Fault) Marshal() ([]byte, error) {
	body := struct {
		XMLName xml.Name  `xml:"env:Fault"`
		Code    faultCode `xml:"env:Code"`
		Reason  struct {
			Text faultText `xml:"env:Text"`
		} `xml:"env:Reason"`
	}{Code: faultCode{Value: f.code}}
	body.Reason.Text = faultText{Lang: "en", Text: f.reason}
	last := &body.Code
	for _, sub := range f.subcodes {
		last.Subcode = &faultCode{Value: sub}
		last = last.Subcode
	}
	return Marshal([]Namespace{{"ter", namespaceError}}, nil, body)
}
