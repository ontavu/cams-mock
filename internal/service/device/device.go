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

// Package device is the device service of a camera, and what the other services share
// with it: the login of its users, and what it tells of each service.
package device

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/beevik/etree"
	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/soap"
)

// The categories of GetCapabilities that an offered service can have.
const (
	categoryMedia  = "Media"
	categoryEvents = "Events"
)

// service is the device service of a camera.
type service struct {
	cam     *camera.Camera
	offered []Offered
}

// operation is what is done for a request, and who may ask for it.
type operation struct {
	access soap.Access
	handle func(request *etree.Element) (any, error)
}

// New is the device service of a camera, ONVIF Core section 8, with what Profile S asks
// of it. It tells of itself, then of each service that is offered, in their order. It
// panics on a mistake of the program in what is offered: another Category than Media or
// Events, one given twice, or an Offered that lacks a field.
func New(cam *camera.Camera, offered ...Offered) soap.Service {
	given := map[string]bool{}
	for _, o := range offered {
		switch {
		case o.Category != categoryMedia && o.Category != categoryEvents:
			panic(fmt.Sprintf("device: an offered service of the category %q", o.Category))
		case given[o.Category]:
			panic(fmt.Sprintf("device: two offered services of the category %q", o.Category))
		case o.Namespace == "" || o.Path == "" || o.Capabilities == nil || o.Legacy == nil:
			panic(fmt.Sprintf("device: the offered service of the category %q lacks a field", o.Category))
		}
		given[o.Category] = true
	}
	s := &service{cam: cam, offered: slices.Clone(offered)}
	operations := map[string]soap.Operation{}
	for name, o := range s.operations() {
		operations[name] = soap.Operation{Access: o.access, Handle: func(_ context.Context, r *soap.Request) (any, error) {
			reply, err := o.handle(r.Body)
			if err != nil {
				return nil, fault(name, err)
			}
			return reply, nil
		}}
	}
	return soap.Service{Namespace: ns.Device, Operations: operations, Paths: []string{camera.ServicePath(Path)}}
}

// operations has each operation with its access class, ONVIF Core section 5.12.2.3.
func (s *service) operations() map[string]operation {
	return map[string]operation{
		// Capabilities, section 8.1, and section 8.4.9.
		"GetWsdlUrl":             {soap.PreAuth, s.getWsdlURL},
		"GetServices":            {soap.PreAuth, s.getServices},
		"GetServiceCapabilities": {soap.PreAuth, s.getServiceCapabilities},
		"GetCapabilities":        {soap.PreAuth, s.getCapabilities},
		"GetEndpointReference":   {soap.PreAuth, s.getEndpointReference},

		// Network, section 8.2.
		"GetHostname":              {soap.PreAuth, s.getHostname},
		"SetHostname":              {soap.WriteSystem, s.setHostname},
		"GetDNS":                   {soap.ReadSystem, s.getDNS},
		"SetDNS":                   {soap.WriteSystem, s.setDNS},
		"GetNTP":                   {soap.ReadSystem, s.getNTP},
		"SetNTP":                   {soap.WriteSystem, s.setNTP},
		"GetNetworkInterfaces":     {soap.ReadSystem, s.getNetworkInterfaces},
		"SetNetworkInterfaces":     {soap.WriteSystem, s.setNetworkInterfaces},
		"GetNetworkProtocols":      {soap.ReadSystem, s.getNetworkProtocols},
		"SetNetworkProtocols":      {soap.WriteSystem, s.setNetworkProtocols},
		"GetNetworkDefaultGateway": {soap.ReadSystem, s.getNetworkDefaultGateway},
		"SetNetworkDefaultGateway": {soap.WriteSystem, s.setNetworkDefaultGateway},

		// System, sections 8.3.1 to 8.3.13.
		"GetDeviceInformation":    {soap.ReadSystem, s.getDeviceInformation},
		"GetSystemDateAndTime":    {soap.PreAuth, s.getSystemDateAndTime},
		"SetSystemDateAndTime":    {soap.WriteSystem, s.setSystemDateAndTime},
		"SetSystemFactoryDefault": {soap.Unrecoverable, s.setSystemFactoryDefault},
		"SystemReboot":            {soap.Unrecoverable, s.systemReboot},

		// Scopes and discovery, sections 8.3.14 to 8.3.19.
		"GetScopes":        {soap.ReadSystem, s.getScopes},
		"SetScopes":        {soap.WriteSystem, s.setScopes},
		"AddScopes":        {soap.WriteSystem, s.addScopes},
		"RemoveScopes":     {soap.WriteSystem, s.removeScopes},
		"GetDiscoveryMode": {soap.ReadSystem, s.getDiscoveryMode},
		"SetDiscoveryMode": {soap.WriteSystem, s.setDiscoveryMode},

		// Users, sections 8.4.3 to 8.4.6.
		"GetUsers":    {soap.ReadSystemSecret, s.getUsers},
		"CreateUsers": {soap.WriteSystem, s.createUsers},
		"DeleteUsers": {soap.WriteSystem, s.deleteUsers},
		"SetUser":     {soap.WriteSystem, s.setUser},
	}
}

// fault is what the client of an operation is told of an error of the camera: the faults of
// ONVIF Core sections 8.2 to 8.4. Any other error goes up as it is, a fault already or a
// failure of ours.
func fault(operation string, err error) error {
	receiver, code, sub := false, "ter:InvalidArgVal", ""
	switch {
	case errors.Is(err, camera.ErrNoUser):
		sub = "ter:UsernameMissing"
	case errors.Is(err, camera.ErrUserExists):
		code, sub = "ter:OperationProhibited", "ter:UsernameClash"
	case errors.Is(err, camera.ErrTooManyUsers):
		receiver, code, sub = true, "ter:Action", "ter:TooManyUsers"
	case errors.Is(err, camera.ErrLastAdministrator):
		sub = "ter:FixedUser"
	case errors.Is(err, camera.ErrWeakPassword):
		code, sub = "ter:OperationProhibited", "ter:PasswordTooWeak"
	case errors.Is(err, camera.ErrLongPassword):
		code, sub = "ter:OperationProhibited", "ter:PasswordTooLong"
	// To SetUser, a name that no user can have is that of a user who is not there,
	// section 8.4.6.
	case operation == "SetUser" && (errors.Is(err, camera.ErrShortName) || errors.Is(err, camera.ErrLongName)):
		sub = "ter:UsernameMissing"
	case errors.Is(err, camera.ErrShortName):
		code, sub = "ter:OperationProhibited", "ter:UsernameTooShort"
	case errors.Is(err, camera.ErrLongName):
		code, sub = "ter:OperationProhibited", "ter:UsernameTooLong"
	case errors.Is(err, camera.ErrAnonymous):
		code, sub = "ter:OperationProhibited", "ter:AnonymousNotAllowed"
	case errors.Is(err, camera.ErrFixedScope):
		code, sub = "ter:OperationProhibited", "ter:FixedScope"
	case errors.Is(err, camera.ErrNoScope):
		sub = "ter:NoScope"
	case errors.Is(err, camera.ErrTooManyScopes):
		receiver, code, sub = true, "ter:Action", "ter:TooManyScopes"
	case errors.Is(err, camera.ErrBadHostname):
		// The camera has one error for all of its names. A search domain has no subcode.
		switch operation {
		case "SetHostname":
			sub = "ter:InvalidHostname"
		case "SetNTP":
			sub = "ter:InvalidDnsName"
		}
	case errors.Is(err, camera.ErrBadMTU):
		sub = "ter:InvalidMtuValue"
	case errors.Is(err, camera.ErrNTPInUse):
		sub = "ter:TimeSyncedToNtp"
	case errors.Is(err, camera.ErrNoNTPServer):
		sub = "ter:NtpServerUndefined"
	case errors.Is(err, camera.ErrBadTimeZone):
		sub = "ter:InvalidTimeZone"
	case errors.Is(err, camera.ErrBadTime):
		sub = "ter:InvalidDateTime"
	case errors.Is(err, camera.ErrBadSetting): // the rest, which has no name of its own
	default:
		return err
	}
	subcodes := []string{code}
	if sub != "" {
		subcodes = append(subcodes, sub)
	}
	// The messages of the camera name the user, never a password.
	return &soap.Fault{Receiver: receiver, Subcodes: subcodes, Reason: err.Error()}
}

// badValue is the fault of a value that may not be given, for which the operation has no
// subcode of its own.
func badValue(format string, args ...any) *soap.Fault {
	return &soap.Fault{Subcodes: []string{"ter:InvalidArgVal"}, Reason: fmt.Sprintf(format, args...)}
}

// done is the reply of an operation that has nothing to say.
func done(request *etree.Element) any {
	return struct{ XMLName xml.Name }{xml.Name{Local: "tds:" + request.Tag + "Response"}}
}

// changed is the reply of an operation that sets something, or the error of that.
func changed(request *etree.Element, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	return done(request), nil
}

// The readers of a request. What is not there, or is not of its type, is ter:InvalidArgs.
// Names are local, the prefixes being the client's to choose.

// child is the element of that name in e, which has to be there.
func child(e *etree.Element, name string) (*etree.Element, error) {
	if found := e.SelectElement(name); found != nil {
		return found, nil
	}
	return nil, soap.InvalidArgs("there is no %s in %s", name, e.Tag)
}

// list is every element of that name in e, of which there is one at least.
func list(e *etree.Element, name string) ([]*etree.Element, error) {
	if found := e.SelectElements(name); len(found) > 0 {
		return found, nil
	}
	return nil, soap.InvalidArgs("there is no %s in %s", name, e.Tag)
}

// said are the elements of that name in e that say something, for where an operation has
// them optional: one that is empty throughout is as absent. A client that writes all of
// its types, as that of onvif/v2, writes so what it has not set.
func said(e *etree.Element, name string) []*etree.Element {
	return slices.DeleteFunc(e.SelectElements(name), empty)
}

// empty tells whether there is no text but white space in e, nor in anything under it.
func empty(e *etree.Element) bool {
	for _, token := range e.Child {
		switch t := token.(type) {
		case *etree.CharData:
			if strings.Trim(t.Data, " \t\r\n") != "" { // the white space of XML 1.0, section 2.3
				return false
			}
		case *etree.Element:
			if !empty(t) {
				return false
			}
		}
	}
	return true
}

// value is the text of e without the white space around it. It is copied, so that what
// keeps it does not keep the request with it.
func value(e *etree.Element) string { return strings.Clone(soap.Text(e, ".")) }

// word is the value of the element of that name in e, which has to be there.
func word(e *etree.Element, name string) (string, error) {
	found, err := child(e, name)
	if err != nil {
		return "", err
	}
	return value(found), nil
}

// boolean is the xs:boolean of that name in e, which has to be there.
func boolean(e *etree.Element, name string) (bool, error) {
	if _, err := child(e, name); err != nil {
		return false, err
	}
	value, _, err := soap.Bool(e, name)
	return value, err
}

// optional takes the xs:boolean of that name in e into where, if it is there.
func optional(e *etree.Element, name string, where *bool) error {
	value, present, err := soap.Bool(e, name)
	if present && err == nil {
		*where = value
	}
	return err
}

// number is the xs:int of e.
func number(e *etree.Element) (int, error) {
	n, err := strconv.ParseInt(value(e), 10, 32)
	if err != nil {
		return 0, soap.InvalidArgs("%s is %.64q, want a number of 32 bits", e.Tag, value(e))
	}
	return int(n), nil
}

// integer is the xs:int of that name in e, which has to be there.
func integer(e *etree.Element, name string) (int, error) {
	found, err := child(e, name)
	if err != nil {
		return 0, err
	}
	return number(found)
}
