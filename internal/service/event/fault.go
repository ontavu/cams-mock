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

package event

import (
	"encoding/xml"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/ontavu/cams-mock/internal/events"
	"github.com/ontavu/cams-mock/internal/soap"
)

// maxName is how many bytes a name that a client chose may have in a fault, with its
// namespace.
const maxName = 256

// baseFault is the element of a fault of WS-BaseNotification or of WS-ResourceFramework in
// the Detail. Its type is an extension of wsrf-bf:BaseFaultType, with more after the rest.
type baseFault struct {
	XMLName     xml.Name
	Timestamp   string `xml:"wsrf-bf:Timestamp"`
	Description string `xml:"wsrf-bf:Description"`
	More        []element
}

// element is one that has a text alone.
type element struct {
	XMLName    xml.Name
	Namespaces []xml.Attr `xml:",any,attr"` // that the text uses
	Text       string     `xml:",chardata"`
}

// fault is one that a specification names, as wsnt:TopicNotSupportedFault: the name is both
// its subcode and that of its element in the Detail, Core section 9.9.
func (s *service) fault(name, reason string, more ...element) *soap.Fault {
	return &soap.Fault{Receiver: true, Subcodes: []string{name}, Reason: reason, Detail: baseFault{
		XMLName: xml.Name{Local: name}, Timestamp: s.date(time.Now()), Description: reason, More: more}}
}

// gone is the fault for a subscription that is not, or is no more.
func (s *service) gone() *soap.Fault {
	return s.fault("wsrf-r:ResourceUnknownFault", "no subscription has this address: it is unknown, closed or expired")
}

// unacceptable is the fault of a life that is not granted, WS-BN sections 4.2 and 6.1.1,
// with two times of the camera's clock that are: a client may send either back as it is,
// for Core section 9.3.2 wants a valid time in the fault. So MinimumTime is not where the
// range starts, the present, which is past when it comes back: it is where the default life
// ends. MaximumTime is where the longest does.
func (s *service) unacceptable(name string, now time.Time) *soap.Fault {
	return s.fault(name, fmt.Sprintf("the termination time: want one after now, at most %s from now; MinimumTime is one, %s from now",
		soap.FormatDuration(events.MaxLife), soap.FormatDuration(defaultLife)),
		element{XMLName: xml.Name{Local: "wsnt:MinimumTime"}, Text: s.date(now.Add(defaultLife))},
		element{XMLName: xml.Name{Local: "wsnt:MaximumTime"}, Text: s.date(now.Add(events.MaxLife))})
}

// invalid is the fault of a value that is of its type and that a client may not give.
func invalid(format string, args ...any) *soap.Fault {
	return &soap.Fault{Receiver: true, Subcodes: []string{"ter:InvalidArgVal"}, Reason: fmt.Sprintf(format, args...)}
}

// pullLimits is the fault of a pull that wants to wait too long, Core section 9.1.2. Its
// element has the limits alone: it is of no type of WS-ResourceFramework.
func pullLimits() *soap.Fault {
	f := invalid("the Timeout is over the longest, %s", soap.FormatDuration(events.MaxPullTimeout))
	f.Detail = struct {
		XMLName xml.Name `xml:"tev:PullMessagesFaultResponse"`
		Timeout string   `xml:"tev:MaxTimeout"`
		Limit   int      `xml:"tev:MaxMessageLimit"`
	}{Timeout: soap.FormatDuration(events.MaxPullTimeout), Limit: events.MaxQueued}
	return f
}

// canBeSaid tells whether a name that a client chose can be written as a QName: it is short,
// its local part is one, which encoding/xml lets in as "far:" too, and its namespace is not
// one of the two that no prefix may stand for, Namespaces in XML section 3.
func canBeSaid(name xml.Name) bool {
	return len(name.Space)+len(name.Local) <= maxName && !strings.Contains(name.Local, ":") &&
		strings.IndexFunc(name.Local, func(r rune) bool { return r == '_' || unicode.IsLetter(r) }) == 0 &&
		name.Space != "http://www.w3.org/XML/1998/namespace" && name.Space != "http://www.w3.org/2000/xmlns/"
}

// qualified is an element whose text is a QName, with a prefix of its own for the namespace.
func qualified(tag string, name xml.Name) element {
	e := element{XMLName: xml.Name{Local: tag}, Text: name.Local}
	if name.Space != "" { // the replies declare no default namespace
		e.Namespaces = []xml.Attr{{Name: xml.Name{Local: "xmlns:q"}, Value: name.Space}}
		e.Text = "q:" + name.Local
	}
	return e
}
