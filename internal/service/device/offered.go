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

// Offered is a service that GetServices and GetCapabilities tell of, beside the
// device's own. The package of the service gives it, and the device service only
// repeats it: a service that is not wired is not told of.
//
// Capabilities, and what Legacy gives, are marshalled by encoding/xml inside a reply:
// each is a struct that names its element, and those inside, with the prefixes of ns.
// Several requests read them at once, so nothing writes to them.
type Offered struct {
	Namespace string // as ns.Media

	// Path is what camera.ServiceURL takes, as "media_service".
	Path string

	// Category is the one of GetCapabilities that asks for this service alone, ONVIF
	// Core section 8.1.2.4: "Media" or "Events".
	Category string

	// Capabilities is the element that GetServiceCapabilities of that service replies
	// with, inside its GetServiceCapabilitiesResponse: trt:Capabilities, or
	// tev:Capabilities. GetServices has the same, inside tds:Capabilities.
	Capabilities any

	// Legacy gives the element of the service in the tds:Capabilities of
	// GetCapabilities, tt:Media or tt:Events, with address, which is the whole URL of the
	// service, as its tt:XAddr.
	Legacy func(address string) any
}
