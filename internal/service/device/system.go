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

package device

import (
	"encoding/xml"
	"fmt"
	"time"

	"github.com/beevik/etree"
	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/soap"
)

// The system of the camera, ONVIF Core sections 8.3.1 to 8.3.13.

func (s *service) getDeviceInformation(*etree.Element) (any, error) {
	return struct {
		XMLName      xml.Name `xml:"tds:GetDeviceInformationResponse"`
		Manufacturer string   `xml:"tds:Manufacturer"`
		Model        string   `xml:"tds:Model"`
		Firmware     string   `xml:"tds:FirmwareVersion"`
		Serial       string   `xml:"tds:SerialNumber"`
		Hardware     string   `xml:"tds:HardwareId"`
	}{
		Manufacturer: "ontavu", Model: "cams-mock", Firmware: s.cam.Version(),
		Serial: string(s.cam.UUID()), Hardware: "cams-mock",
	}, nil
}

// dateTime is a tt:DateTime.
type dateTime struct {
	Hour   int `xml:"tt:Time>tt:Hour"`
	Minute int `xml:"tt:Time>tt:Minute"`
	Second int `xml:"tt:Time>tt:Second"`
	Year   int `xml:"tt:Date>tt:Year"`
	Month  int `xml:"tt:Date>tt:Month"`
	Day    int `xml:"tt:Date>tt:Day"`
}

func wireDateTime(t time.Time) dateTime {
	return dateTime{t.Hour(), t.Minute(), t.Second(), t.Year(), int(t.Month()), t.Day()}
}

// readDateTime reads a tt:DateTime in UTC. A date that does not exist is refused, section
// 8.3.7: time.Date would make another one of it. So is a second of 60 or 61, though
// onvif.xsd has them in the range of tt:Second: that is our choice, the time of the host,
// which the camera's goes by, having no leap second.
func readDateTime(e *etree.Element) (time.Time, error) {
	var d dateTime
	for _, group := range []struct {
		name  string
		parts []string
		into  []*int
	}{
		{"Time", []string{"Hour", "Minute", "Second"}, []*int{&d.Hour, &d.Minute, &d.Second}},
		{"Date", []string{"Year", "Month", "Day"}, []*int{&d.Year, &d.Month, &d.Day}},
	} {
		in, err := child(e, group.name)
		if err != nil {
			return time.Time{}, err
		}
		for i, part := range group.parts {
			if *group.into[i], err = integer(in, part); err != nil {
				return time.Time{}, err
			}
		}
	}
	t := time.Date(d.Year, time.Month(d.Month), d.Day, d.Hour, d.Minute, d.Second, 0, time.UTC)
	// The zero time would be taken to leave the clock as it is.
	if wireDateTime(t) != d || t.IsZero() {
		return time.Time{}, soap.Invalid("ter:InvalidDateTime", "there is no %d-%d-%d %d:%d:%d",
			d.Year, d.Month, d.Day, d.Hour, d.Minute, d.Second)
	}
	return t, nil
}

// getSystemDateAndTime: section 8.3.6. UTC and the local time are of one instant, without
// its fraction of a second.
func (s *service) getSystemDateAndTime(*etree.Element) (any, error) {
	clock := s.cam.Clock()
	local := s.cam.At(time.Now())
	kind := "Manual"
	if clock.NTP {
		kind = "NTP"
	}
	return struct {
		XMLName  xml.Name `xml:"tds:GetSystemDateAndTimeResponse"`
		Type     string   `xml:"tds:SystemDateAndTime>tt:DateTimeType"`
		Daylight bool     `xml:"tds:SystemDateAndTime>tt:DaylightSavings"`
		Zone     string   `xml:"tds:SystemDateAndTime>tt:TimeZone>tt:TZ"`
		UTC      dateTime `xml:"tds:SystemDateAndTime>tt:UTCDateTime"`
		Local    dateTime `xml:"tds:SystemDateAndTime>tt:LocalDateTime"`
	}{
		Type: kind, Daylight: clock.DaylightSavings, Zone: clock.Zone,
		UTC: wireDateTime(local.UTC()), Local: wireDateTime(local),
	}, nil
}

// setSystemDateAndTime: section 8.3.7. Without a UTCDateTime the time goes on as it did,
// and without a TimeZone the zone stays. With NTP the time is the host's, and a date is
// not read.
func (s *service) setSystemDateAndTime(request *etree.Element) (any, error) {
	kind, err := word(request, "DateTimeType")
	if err != nil {
		return nil, err
	}
	if kind != "Manual" && kind != "NTP" {
		return nil, badValue("the DateTimeType %.64q: want Manual or NTP", kind)
	}
	daylight, err := boolean(request, "DaylightSavings")
	if err != nil {
		return nil, err
	}
	clock := camera.Clock{NTP: kind == "NTP", DaylightSavings: daylight}
	if zones := said(request, "TimeZone"); len(zones) > 0 {
		if clock.Zone, err = word(zones[0], "TZ"); err != nil {
			return nil, err
		}
		// The camera would take it to leave the zone as it is.
		if clock.Zone == "" {
			return nil, soap.Invalid("ter:InvalidTimeZone", "the TZ is empty")
		}
	}
	var t time.Time
	if utc := request.SelectElement("UTCDateTime"); utc != nil && !clock.NTP {
		if t, err = readDateTime(utc); err != nil {
			return nil, err
		}
	}
	return changed(request, s.cam.SetClock(t, clock))
}

// setSystemFactoryDefault: section 8.3.8. The answer is sent before the camera goes down,
// section 8.3.13.
func (s *service) setSystemFactoryDefault(request *etree.Element) (any, error) {
	kind, err := word(request, "FactoryDefault")
	if err != nil {
		return nil, err
	}
	if kind != "Hard" && kind != "Soft" {
		return nil, badValue("the FactoryDefault %.64q: want Hard or Soft", kind)
	}
	hard := kind == "Hard"
	return soap.Then{Reply: done(request), Do: func() { s.cam.FactoryDefault(hard) }}, nil
}

// systemReboot: section 8.3.13, which has the answer sent before the camera goes down.
func (s *service) systemReboot(*etree.Element) (any, error) {
	return soap.Then{
		Reply: struct {
			XMLName xml.Name `xml:"tds:SystemRebootResponse"`
			Message string   `xml:"tds:Message"`
		}{Message: fmt.Sprintf("Rebooting, back in %d seconds", camera.RebootTime/time.Second)},
		Do: s.cam.Reboot,
	}, nil
}
