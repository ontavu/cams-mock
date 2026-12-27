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
	"slices"

	"github.com/beevik/etree"
	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/soap"
)

// What the camera tells of the services that it has, ONVIF Core sections 8.1 and 8.4.9.
// Their addresses are those of the camera, as --advertise gives them, and not those that
// the request was sent to, which section 8.1.2.2 would have.

const (
	// Path is that of the device service, as camera.ServiceURL takes it. ONVIF Core section
	// 5.1.1 fixes it: it is where a client begins.
	Path = "device_service"

	wsdlURL = "https://www.onvif.org/ver10/device/wsdl/devicemgmt.wsdl"

	// The version of the specifications that the services follow, 19.12.
	versionMajor, versionMinor = 19, 12
)

// version is a tt:OnvifVersion.
type version struct {
	Major int `xml:"tt:Major"`
	Minor int `xml:"tt:Minor"`
}

func (s *service) getWsdlURL(*etree.Element) (any, error) {
	return struct {
		XMLName xml.Name `xml:"tds:GetWsdlUrlResponse"`
		URL     string   `xml:"tds:WsdlUrl"`
	}{URL: wsdlURL}, nil
}

// getEndpointReference gives the address that discovery announces, section 8.4.9.
func (s *service) getEndpointReference(*etree.Element) (any, error) {
	return struct {
		XMLName xml.Name `xml:"tds:GetEndpointReferenceResponse"`
		GUID    string   `xml:"tds:GUID"`
	}{GUID: s.cam.UUID().URN()}, nil
}

// capabilities is what the device service can, as GetServiceCapabilities and GetServices
// say it, section 8.1.2.3. What is not said here, the camera has not.
type capabilities struct {
	XMLName xml.Name `xml:"tds:Capabilities"`
	Network struct {
		IPFilter          bool `xml:"IPFilter,attr"`
		ZeroConfiguration bool `xml:"ZeroConfiguration,attr"`
		IPVersion6        bool `xml:"IPVersion6,attr"`
		DynDNS            bool `xml:"DynDNS,attr"`
		HostnameFromDHCP  bool `xml:"HostnameFromDHCP,attr"`
		NTP               int  `xml:"NTP,attr"`
		DHCPv6            bool `xml:"DHCPv6,attr"`
	} `xml:"tds:Network"`
	Security struct {
		DefaultAccessPolicy bool `xml:"DefaultAccessPolicy,attr"`
		UsernameToken       bool `xml:"UsernameToken,attr"`
		HTTPDigest          bool `xml:"HttpDigest,attr"`
		MaxUsers            int  `xml:"MaxUsers,attr"`
		MaxUserNameLength   int  `xml:"MaxUserNameLength,attr"`
		MaxPasswordLength   int  `xml:"MaxPasswordLength,attr"`
	} `xml:"tds:Security"`
	System struct {
		DiscoveryResolve bool `xml:"DiscoveryResolve,attr"`
		DiscoveryBye     bool `xml:"DiscoveryBye,attr"`
		RemoteDiscovery  bool `xml:"RemoteDiscovery,attr"`
	} `xml:"tds:System"`
}

// deviceCapabilities are those of this device service.
func deviceCapabilities() capabilities {
	var c capabilities
	c.Network.IPVersion6, c.Network.DHCPv6 = true, true
	c.Network.NTP = camera.MaxNTPServers
	c.Security.DefaultAccessPolicy, c.Security.UsernameToken, c.Security.HTTPDigest = true, true, true
	c.Security.MaxUsers = camera.MaxUsers
	c.Security.MaxUserNameLength, c.Security.MaxPasswordLength = camera.MaxUserNameLen, camera.MaxPasswordLen
	c.System.DiscoveryResolve, c.System.DiscoveryBye = true, true
	return c
}

func (s *service) getServiceCapabilities(*etree.Element) (any, error) {
	return struct {
		XMLName      xml.Name `xml:"tds:GetServiceCapabilitiesResponse"`
		Capabilities capabilities
	}{Capabilities: deviceCapabilities()}, nil
}

// wrapped holds the capabilities of a service, whose element names itself.
type wrapped struct{ Element any }

// serviceEntry is a tds:Service.
type serviceEntry struct {
	XMLName      xml.Name `xml:"tds:Service"`
	Namespace    string   `xml:"tds:Namespace"`
	XAddr        string   `xml:"tds:XAddr"`
	Capabilities *wrapped `xml:"tds:Capabilities"`
	Version      version  `xml:"tds:Version"`
}

// getServices lists the device service, then those that are offered, section 8.1.2.2.
func (s *service) getServices(request *etree.Element) (any, error) {
	include, err := boolean(request, "IncludeCapability")
	if err != nil {
		return nil, err
	}
	reply := struct {
		XMLName  xml.Name `xml:"tds:GetServicesResponse"`
		Services []serviceEntry
	}{}
	add := func(namespace, path string, capabilities any) {
		entry := serviceEntry{
			Namespace: namespace, XAddr: s.cam.ServiceURL(path), Version: version{versionMajor, versionMinor},
		}
		if include {
			entry.Capabilities = &wrapped{capabilities}
		}
		reply.Services = append(reply.Services, entry)
	}
	add(ns.Device, Path, deviceCapabilities())
	for _, o := range s.offered {
		add(o.Namespace, o.Path, o.Capabilities)
	}
	return reply, nil
}

// legacyDevice is the device service in the reply of GetCapabilities. Each element that
// tt:SystemCapabilities and tt:SecurityCapabilities want is there.
type legacyDevice struct {
	XMLName xml.Name `xml:"tt:Device"`
	XAddr   string   `xml:"tt:XAddr"`
	Network struct {
		IPFilter          bool `xml:"tt:IPFilter"`
		ZeroConfiguration bool `xml:"tt:ZeroConfiguration"`
		IPVersion6        bool `xml:"tt:IPVersion6"`
		DynDNS            bool `xml:"tt:DynDNS"`
	} `xml:"tt:Network"`
	System struct {
		DiscoveryResolve  bool    `xml:"tt:DiscoveryResolve"`
		DiscoveryBye      bool    `xml:"tt:DiscoveryBye"`
		RemoteDiscovery   bool    `xml:"tt:RemoteDiscovery"`
		SystemBackup      bool    `xml:"tt:SystemBackup"`
		SystemLogging     bool    `xml:"tt:SystemLogging"`
		FirmwareUpgrade   bool    `xml:"tt:FirmwareUpgrade"`
		SupportedVersions version `xml:"tt:SupportedVersions"`
	} `xml:"tt:System"`
	IO struct {
		RelayOutputs int `xml:"tt:RelayOutputs"`
	} `xml:"tt:IO"`
	Security struct {
		TLS11                bool `xml:"tt:TLS1.1"`
		TLS12                bool `xml:"tt:TLS1.2"`
		OnboardKeyGeneration bool `xml:"tt:OnboardKeyGeneration"`
		AccessPolicyConfig   bool `xml:"tt:AccessPolicyConfig"`
		X509Token            bool `xml:"tt:X.509Token"`
		SAMLToken            bool `xml:"tt:SAMLToken"`
		KerberosToken        bool `xml:"tt:KerberosToken"`
		RELToken             bool `xml:"tt:RELToken"`
	} `xml:"tt:Security"`
}

// legacyDevice says of the device service what deviceCapabilities does, in the older
// form.
func (s *service) legacyDevice() *legacyDevice {
	d := &legacyDevice{XAddr: s.cam.ServiceURL(Path)}
	of := deviceCapabilities()
	d.Network.IPVersion6 = of.Network.IPVersion6
	d.System.DiscoveryResolve, d.System.DiscoveryBye = of.System.DiscoveryResolve, of.System.DiscoveryBye
	d.System.SupportedVersions = version{versionMajor, versionMinor}
	return d
}

// getCapabilities gives the services of the categories that are asked for, all of them
// with All or no category, section 8.1.2.4.
func (s *service) getCapabilities(request *etree.Element) (any, error) {
	const all = "All"
	asked := map[string]bool{}
	for _, e := range said(request, "Category") {
		category := value(e)
		switch {
		case category == all || category == "Device" ||
			slices.ContainsFunc(s.offered, func(o Offered) bool { return o.Category == category }):
			asked[category] = true
		case slices.Contains([]string{"Analytics", "Events", "Imaging", "Media", "PTZ"}, category):
			return nil, &soap.Fault{
				Receiver: true, Subcodes: []string{"ter:ActionNotSupported", "ter:NoSuchService"},
				Reason: "the camera has no service of the category " + category,
			}
		default:
			return nil, badValue("%.64q is not a category", category)
		}
	}
	every := len(asked) == 0 || asked[all]

	// The order is that of the schema.
	reply := struct {
		XMLName      xml.Name `xml:"tds:GetCapabilitiesResponse"`
		Capabilities struct {
			Device *legacyDevice
			Events any
			Media  any
		} `xml:"tds:Capabilities"`
	}{}
	if every || asked["Device"] {
		reply.Capabilities.Device = s.legacyDevice()
	}
	for _, o := range s.offered {
		if !every && !asked[o.Category] {
			continue
		}
		element := o.Legacy(s.cam.ServiceURL(o.Path))
		if o.Category == categoryEvents {
			reply.Capabilities.Events = element
		} else {
			reply.Capabilities.Media = element
		}
	}
	return reply, nil
}
