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

package service

import (
	"encoding/xml"
	"fmt"

	"github.com/ontavu/cams-mock/internal/soap"
)

const (
	namespaceDevice = "http://www.onvif.org/ver10/device/wsdl"
	namespaceMedia  = "http://www.onvif.org/ver10/media/wsdl"
	namespaceSchema = "http://www.onvif.org/ver10/schema"
)

// namespaces are the prefixes of every structure of this package. The names
// and the order of the elements are those of devicemgmt.wsdl, media.wsdl and
// onvif.xsd, which a client is free to hold the mock to.
var namespaces = []soap.Namespace{
	{Prefix: "tds", URI: namespaceDevice},
	{Prefix: "trt", URI: namespaceMedia},
	{Prefix: "tt", URI: namespaceSchema},
}

var deviceOperations = map[string]operation{
	"GetSystemDateAndTime": {open: true, answer: (*server).systemDateAndTime},
	"GetCapabilities":      {open: true, answer: (*server).capabilities},
	"GetEndpointReference": {open: true, answer: (*server).endpointReference},
	"GetDeviceInformation": {answer: (*server).deviceInformation},
	"GetScopes":            {answer: (*server).scopes},
}

type dateTime struct {
	Hour   int `xml:"tt:Time>tt:Hour"`
	Minute int `xml:"tt:Time>tt:Minute"`
	Second int `xml:"tt:Time>tt:Second"`
	Year   int `xml:"tt:Date>tt:Year"`
	Month  int `xml:"tt:Date>tt:Month"`
	Day    int `xml:"tt:Date>tt:Day"`
}

// systemDateAndTime is what a client stamps its credentials by: ONVIF Core
// section 8.3.6.
func (s *server) systemDateAndTime(request) (any, error) {
	type systemDateTime struct {
		DateTimeType    string   `xml:"tt:DateTimeType"`
		DaylightSavings bool     `xml:"tt:DaylightSavings"`
		TimeZone        string   `xml:"tt:TimeZone>tt:TZ"`
		UTC             dateTime `xml:"tt:UTCDateTime"`
	}
	now := s.now().UTC()
	return struct {
		XMLName xml.Name       `xml:"tds:GetSystemDateAndTimeResponse"`
		System  systemDateTime `xml:"tds:SystemDateAndTime"`
	}{System: systemDateTime{
		DateTimeType: "Manual",
		TimeZone:     "UTC0",
		UTC: dateTime{
			Hour: now.Hour(), Minute: now.Minute(), Second: now.Second(),
			Year: now.Year(), Month: int(now.Month()), Day: now.Day(),
		},
	}}, nil
}

type deviceCapabilities struct {
	XAddr string `xml:"tt:XAddr"`
}

type mediaCapabilities struct {
	XAddr     string `xml:"tt:XAddr"`
	Streaming struct {
		Multicast bool `xml:"tt:RTPMulticast"`
		TCP       bool `xml:"tt:RTP_TCP"`
		RTSP      bool `xml:"tt:RTP_RTSP_TCP"`
	} `xml:"tt:StreamingCapabilities"`
}

// capabilities says where the services are: ONVIF Core section 8.1.2.4. Beside
// the addresses, a capability is an optional function, and the mock has none.
func (s *server) capabilities(r request) (any, error) {
	device := &deviceCapabilities{XAddr: r.base + DevicePath}
	media := &mediaCapabilities{XAddr: r.base + mediaPath}

	var reply struct {
		XMLName xml.Name            `xml:"tds:GetCapabilitiesResponse"`
		Device  *deviceCapabilities `xml:"tds:Capabilities>tt:Device"`
		Media   *mediaCapabilities  `xml:"tds:Capabilities>tt:Media"`
	}
	asked := false
	for i := range r.args.Children {
		category := &r.args.Children[i]
		if category.XMLName != (xml.Name{Space: namespaceDevice, Local: "Category"}) {
			continue
		}
		asked = true
		switch category.Value() {
		case "All":
			reply.Device, reply.Media = device, media
		case "Device":
			reply.Device = device
		case "Media":
			reply.Media = media
		case "Analytics", "Events", "Imaging", "PTZ":
			return nil, fmt.Errorf("%w: %s", soap.NoSuchService, category.Value())
		default:
			return nil, fmt.Errorf("%w: category %.40q", soap.InvalidArgVal, category.Value())
		}
	}
	if !asked {
		reply.Device, reply.Media = device, media
	}
	return reply, nil
}

func (s *server) endpointReference(request) (any, error) {
	return struct {
		XMLName xml.Name `xml:"tds:GetEndpointReferenceResponse"`
		GUID    string   `xml:"tds:GUID"`
	}{GUID: s.camera.EndpointReference()}, nil
}

func (s *server) deviceInformation(request) (any, error) {
	return struct {
		XMLName      xml.Name `xml:"tds:GetDeviceInformationResponse"`
		Manufacturer string   `xml:"tds:Manufacturer"`
		Model        string   `xml:"tds:Model"`
		Firmware     string   `xml:"tds:FirmwareVersion"`
		Serial       string   `xml:"tds:SerialNumber"`
		Hardware     string   `xml:"tds:HardwareId"`
	}{
		Manufacturer: s.camera.Manufacturer,
		Model:        s.camera.Model,
		Firmware:     s.camera.Firmware,
		Serial:       s.camera.Serial,
		Hardware:     s.camera.Hardware,
	}, nil
}

func (s *server) scopes(request) (any, error) {
	type scope struct {
		Def  string `xml:"tt:ScopeDef"`
		Item string `xml:"tt:ScopeItem"`
	}
	reply := struct {
		XMLName xml.Name `xml:"tds:GetScopesResponse"`
		Scopes  []scope  `xml:"tds:Scopes"`
	}{}
	for _, item := range s.camera.Scopes() {
		reply.Scopes = append(reply.Scopes, scope{Def: "Fixed", Item: item})
	}
	return reply, nil
}
