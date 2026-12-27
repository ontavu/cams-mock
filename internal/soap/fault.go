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
	"fmt"
	"net/http"
	"strings"
)

// maxQuoted is how much is repeated of what a client sent, in characters, in a
// reason or in the log.
const maxQuoted = 64

// Fault is a SOAP fault, ONVIF Core section 5.11.2. An operation returns one as
// its error, wrapped or not, to have it answered. Its Reason is for the client:
// neither a password nor the text of an error of ours goes there.
type Fault struct {
	// Receiver is whether the camera is at fault, s:Receiver and not s:Sender.
	Receiver bool

	// Subcodes go from the general to the particular, with the prefix that the
	// specification prints, as in ter:InvalidArgVal, ter:NoProfile.
	Subcodes []string

	Reason string

	// Detail, unless it is nil, is marshalled inside s:Detail: a struct that names
	// its element, or a slice of them.
	Detail any

	// code stands for s:Sender or s:Receiver, when it is neither.
	code string
}

// Error gives the codes and the reason.
func (f *Fault) Error() string {
	return strings.Join(append([]string{f.value()}, f.Subcodes...), " ") + ": " + f.Reason
}

// value is the code of the fault, SOAP 1.2 part 1 section 5.4.6.
func (f *Fault) value() string {
	switch {
	case f.code != "":
		return f.code
	case f.Receiver:
		return "s:Receiver"
	default:
		return "s:Sender"
	}
}

// status is that of HTTP, SOAP 1.2 part 2 section 7.5.2.2.
func (f *Fault) status() int {
	if f.value() == "s:Sender" {
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

// Invalid is the fault of a value that a client may not give, sub being the
// subcode of the operation, as ter:NoProfile.
func Invalid(sub, format string, args ...any) *Fault {
	return &Fault{Subcodes: []string{"ter:InvalidArgVal", sub}, Reason: fmt.Sprintf(format, args...)}
}

// NotSupported is the fault of an operation of ONVIF that is not offered.
func NotSupported(operation string) *Fault {
	return generic(true, "ter:ActionNotSupported", "Optional Action Not Implemented", operation)
}

// InvalidArgs is the fault of what is missing in a request, or is not of its type.
func InvalidArgs(format string, args ...any) *Fault {
	return generic(false, "ter:InvalidArgs", "Invalid Args", fmt.Sprintf(format, args...))
}

// generic is a fault of table 5 of ONVIF Core section 5.11.2.2, which sets the
// words of the reason; detail says more.
func generic(receiver bool, subcode, reason, detail string) *Fault {
	return &Fault{Receiver: receiver, Subcodes: []string{subcode}, Reason: reason + ": " + detail}
}

// wireFault is a fault as SOAP 1.2 part 1 section 5.4 writes it.
type wireFault struct {
	XMLName xml.Name `xml:"s:Fault"`
	Code    wireCode `xml:"s:Code"`
	Reason  struct {
		Text struct {
			Language string `xml:"xml:lang,attr"`
			Text     string `xml:",chardata"`
		} `xml:"s:Text"`
	} `xml:"s:Reason"`
	Detail *raw `xml:"s:Detail"`
}

type wireCode struct {
	Value   string    `xml:"s:Value"`
	Subcode *wireCode `xml:"s:Subcode"`
}

// wire gives the element of the fault.
func (f *Fault) wire() (*wireFault, error) {
	w := &wireFault{Code: wireCode{Value: f.value()}}
	last := &w.Code
	for _, subcode := range f.Subcodes {
		last.Subcode = &wireCode{Value: subcode}
		last = last.Subcode
	}
	w.Reason.Text.Language, w.Reason.Text.Text = "en", f.Reason
	if f.Detail != nil {
		detail, err := element(f.Detail)
		if err != nil {
			return nil, err
		}
		w.Detail = &detail
	}
	return w, nil
}

// cut keeps the start of what a client sent.
func cut(s string) string { return fmt.Sprintf("%.*s", maxQuoted, s) }
