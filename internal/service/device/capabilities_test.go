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

package device_test

import (
	"testing"

	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/service/device"
	"github.com/ontavu/cams-mock/internal/service/servicetest"
)

func TestGetServices(t *testing.T) {
	cam := servicetest.Camera(t, func(spec *camera.Spec) { spec.Host, spec.HTTPPort = "2001:db8::1", 8099 })
	url := func(path string) string { return "tds:XAddr \"http://[2001:db8::1]:8099/onvif/" + path + "\"\n" }
	service := func(namespace, path string) string {
		return nest("tds:Service", "tds:Namespace \""+namespace+"\"\n", url(path)) + version
	}
	const without, with = "false", "true"
	for _, c := range []struct {
		name    string
		offered []device.Offered
		include string
		want    string
	}{
		{"nothing offered", nil, without, nest("tds:GetServicesResponse", service(ns.Device, "device_service"))},
		// The device, then what is offered, in its order.
		{"in order", []device.Offered{offeredEvents, offeredMedia}, without, nest("tds:GetServicesResponse",
			service(ns.Device, "device_service"), service(ns.Event, "event_service"), service(ns.Media, "media_service"))},
		{"with capabilities", []device.Offered{offeredEvents}, with, nest("tds:GetServicesResponse",
			nest("tds:Service", "tds:Namespace \""+ns.Device+"\"\n", url("device_service"), nest("tds:Capabilities", deviceCapabilities))+version,
			nest("tds:Service", "tds:Namespace \""+ns.Event+"\"\n", url("event_service"), nest("tds:Capabilities", tevCapabilities))+version)},
	} {
		t.Run(c.name, func(t *testing.T) {
			server := servicetest.Serve(t, cam, device.New(cam, c.offered...))
			got := server.Post(t, "", path, request("GetServices", in("tds:IncludeCapability", c.include))).Tree()
			if got != c.want {
				t.Errorf("the services are\n%swant\n%s", got, c.want)
			}
		})
	}
}

// ONVIF Core section 8.1.2.4: a category asks for its service alone, and no category, or
// All, for all of them. The order is that of the schema, not of the request.
func TestGetCapabilities(t *testing.T) {
	cam := servicetest.Camera(t)
	all := servicetest.Serve(t, cam, device.New(cam, offeredMedia, offeredEvents))
	alone := servicetest.Serve(t, cam, device.New(cam))
	reply := func(blocks ...string) string {
		return nest("tds:GetCapabilitiesResponse", nest("tds:Capabilities", blocks...))
	}
	const noService = "Receiver ter:ActionNotSupported ter:NoSuchService"
	for _, c := range []struct {
		name       string
		server     *servicetest.Server
		categories []string
		want       string
		fault      string
	}{
		{"none", all, nil, reply(legacyDeviceTree, legacyEventsTree, legacyMediaTree), ""},
		{"all", all, []string{"All"}, reply(legacyDeviceTree, legacyEventsTree, legacyMediaTree), ""},
		{"all and one", all, []string{"Media", "All"}, reply(legacyDeviceTree, legacyEventsTree, legacyMediaTree), ""},
		{"device", all, []string{"Device"}, reply(legacyDeviceTree), ""},
		{"media", all, []string{"Media"}, reply(legacyMediaTree), ""},
		{"events", all, []string{"Events"}, reply(legacyEventsTree), ""},
		{"two", all, []string{"Media", "Events"}, reply(legacyEventsTree, legacyMediaTree), ""},
		{"twice", all, []string{"Device", "Device"}, reply(legacyDeviceTree), ""},
		{"all, with nothing offered", alone, []string{"All"}, reply(legacyDeviceTree), ""},
		{"media not offered", alone, []string{"Media"}, "", noService},
		{"events not offered", alone, []string{"Events"}, "", noService},
		{"analytics", all, []string{"Analytics"}, "", noService},
		{"imaging", all, []string{"Imaging"}, "", noService},
		{"PTZ after a good one", all, []string{"Device", "PTZ"}, "", noService},
		{"a word", all, []string{"Recording"}, "", invalidValue},
		{"in another case", all, []string{"media"}, "", invalidValue},
		{"empty", all, []string{""}, reply(legacyDeviceTree, legacyEventsTree, legacyMediaTree), ""},
		{"white space", all, []string{" \n "}, reply(legacyDeviceTree, legacyEventsTree, legacyMediaTree), ""},
		{"empty beside one", all, []string{"", "Media"}, reply(legacyMediaTree), ""},
		{"a word after all", all, []string{"All", "x"}, "", invalidValue},
	} {
		t.Run(c.name, func(t *testing.T) {
			var categories []string
			for _, category := range c.categories {
				categories = append(categories, in("tds:Category", category))
			}
			got := c.server.Post(t, "", path, request("GetCapabilities", categories...))
			if c.fault != "" {
				if f := fault(got); f != c.fault {
					t.Errorf("the reply is %q, want %q: %s", f, c.fault, got.Raw)
				}
				return
			}
			if tree := got.Tree(); tree != c.want {
				t.Errorf("the capabilities are\n%swant\n%s", tree, c.want)
			}
		})
	}
}
