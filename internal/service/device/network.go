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
	"net/netip"
	"slices"

	"github.com/beevik/etree"
	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/soap"
)

// The network of the camera, ONVIF Core section 8.2. It is for show: nothing of it changes
// the host, or where the mock listens. What an operation sets is read in full, and kept
// all or not at all.

// parseAddress reads an address of the family, IPv4 or IPv6. An IPv4 address written as
// IPv6 is neither, and an address with a zone names an interface of the host.
func parseAddress(family, text string) (netip.Addr, bool) {
	a, err := netip.ParseAddr(text)
	ok := err == nil && a.Zone() == "" &&
		(family == "IPv4" && a.Is4() || family == "IPv6" && a.Is6() && !a.Is4In6())
	return a, ok
}

// badAddress is the fault of what is not an address of its family.
func badAddress(family, text string) *soap.Fault {
	return soap.Invalid("ter:Invalid"+family+"Address", "%.64q is not an address of %s", text, family)
}

// typedAddress reads the address of a tt:IPAddress or of a tt:NetworkHost whose Type is
// that of an address, in the element of that Type.
func typedAddress(e *etree.Element, family string) (netip.Addr, error) {
	text, err := word(e, family+"Address")
	if err != nil {
		return netip.Addr{}, err
	}
	a, ok := parseAddress(family, text)
	if !ok {
		return netip.Addr{}, badAddress(family, text)
	}
	return a, nil
}

// ipAddress is a tt:IPAddress.
type ipAddress struct {
	Type string `xml:"tt:Type"`
	IPv4 string `xml:"tt:IPv4Address,omitempty"`
	IPv6 string `xml:"tt:IPv6Address,omitempty"`
}

// wireAddress is an address as a tt:IPAddress.
func wireAddress(a netip.Addr) ipAddress {
	if a.Is4() {
		return ipAddress{Type: "IPv4", IPv4: a.String()}
	}
	return ipAddress{Type: "IPv6", IPv6: a.String()}
}

// readAddress reads a tt:IPAddress: the address of its Type.
func readAddress(e *etree.Element) (netip.Addr, error) {
	family, err := word(e, "Type")
	if err != nil {
		return netip.Addr{}, err
	}
	if family != "IPv4" && family != "IPv6" {
		return netip.Addr{}, badValue("the Type %.64q: want IPv4 or IPv6", family)
	}
	return typedAddress(e, family)
}

// networkHost is a tt:NetworkHost.
type networkHost struct {
	Type string `xml:"tt:Type"`
	IPv4 string `xml:"tt:IPv4Address,omitempty"`
	IPv6 string `xml:"tt:IPv6Address,omitempty"`
	Name string `xml:"tt:DNSname,omitempty"`
}

// wireHost is a server as the camera holds it: an address, or a name.
func wireHost(server string) networkHost {
	a, err := netip.ParseAddr(server)
	switch {
	case err != nil:
		return networkHost{Type: "DNS", Name: server}
	case a.Is4():
		return networkHost{Type: "IPv4", IPv4: server}
	default:
		return networkHost{Type: "IPv6", IPv6: server}
	}
}

// readHost reads a tt:NetworkHost as its Type says.
func readHost(e *etree.Element) (string, error) {
	kind, err := word(e, "Type")
	if err != nil {
		return "", err
	}
	switch kind {
	case "IPv4", "IPv6":
		a, err := typedAddress(e, kind)
		if err != nil {
			return "", err
		}
		return a.String(), nil
	case "DNS":
		name, err := word(e, "DNSname")
		if err != nil {
			return "", err
		}
		// The camera takes an address for a server: its name has to be one.
		if _, err := netip.ParseAddr(name); err == nil {
			return "", soap.Invalid("ter:InvalidDnsName", "%.64q is an address, and not a name", name)
		}
		return name, nil
	default:
		return "", badValue("the Type %.64q: want IPv4, IPv6 or DNS", kind)
	}
}

// getHostname: a camera without a name is one that takes it from DHCP, section 8.2.1.
func (s *service) getHostname(*etree.Element) (any, error) {
	name := s.cam.Network().Hostname
	return struct {
		XMLName  xml.Name `xml:"tds:GetHostnameResponse"`
		FromDHCP bool     `xml:"tds:HostnameInformation>tt:FromDHCP"`
		Name     string   `xml:"tds:HostnameInformation>tt:Name,omitempty"`
	}{FromDHCP: name == "", Name: name}, nil
}

// setHostname: an empty name asks for that of DHCP, section 8.2.2.
func (s *service) setHostname(request *etree.Element) (any, error) {
	name, err := word(request, "Name")
	if err != nil {
		return nil, err
	}
	return changed(request, s.cam.UpdateNetwork(func(n *camera.Network) error {
		n.Hostname = name
		return nil
	}))
}

// getDNS: section 8.2.4. What is from DHCP, the camera has none to show.
func (s *service) getDNS(*etree.Element) (any, error) {
	dns := s.cam.Network().DNS
	reply := struct {
		XMLName  xml.Name    `xml:"tds:GetDNSResponse"`
		FromDHCP bool        `xml:"tds:DNSInformation>tt:FromDHCP"`
		Search   []string    `xml:"tds:DNSInformation>tt:SearchDomain"`
		Manual   []ipAddress `xml:"tds:DNSInformation>tt:DNSManual"`
	}{FromDHCP: dns.FromDHCP, Search: dns.Search}
	for _, a := range dns.Servers {
		reply.Manual = append(reply.Manual, wireAddress(a))
	}
	return reply, nil
}

// setDNS replaces the settings, section 8.2.5.
func (s *service) setDNS(request *etree.Element) (any, error) {
	fromDHCP, err := boolean(request, "FromDHCP")
	if err != nil {
		return nil, err
	}
	dns := camera.DNS{FromDHCP: fromDHCP}
	for _, e := range request.SelectElements("SearchDomain") {
		dns.Search = append(dns.Search, value(e))
	}
	for _, e := range request.SelectElements("DNSManual") {
		a, err := readAddress(e)
		if err != nil {
			return nil, err
		}
		dns.Servers = append(dns.Servers, a)
	}
	return changed(request, s.cam.UpdateNetwork(func(n *camera.Network) error {
		n.DNS = dns
		return nil
	}))
}

// getNTP: section 8.2.6.
func (s *service) getNTP(*etree.Element) (any, error) {
	ntp := s.cam.Network().NTP
	reply := struct {
		XMLName  xml.Name      `xml:"tds:GetNTPResponse"`
		FromDHCP bool          `xml:"tds:NTPInformation>tt:FromDHCP"`
		Manual   []networkHost `xml:"tds:NTPInformation>tt:NTPManual"`
	}{FromDHCP: ntp.FromDHCP}
	for _, server := range ntp.Servers {
		reply.Manual = append(reply.Manual, wireHost(server))
	}
	return reply, nil
}

// setNTP replaces the settings, section 8.2.7.
func (s *service) setNTP(request *etree.Element) (any, error) {
	fromDHCP, err := boolean(request, "FromDHCP")
	if err != nil {
		return nil, err
	}
	ntp := camera.NTP{FromDHCP: fromDHCP}
	for _, e := range request.SelectElements("NTPManual") {
		server, err := readHost(e)
		if err != nil {
			return nil, err
		}
		ntp.Servers = append(ntp.Servers, server)
	}
	return changed(request, s.cam.UpdateNetwork(func(n *camera.Network) error {
		n.NTP = ntp
		return nil
	}))
}

// prefixed is a tt:PrefixedIPv4Address, or that of IPv6.
type prefixed struct {
	Address string `xml:"tt:Address"`
	Length  int    `xml:"tt:PrefixLength"`
}

// wirePrefixes are addresses with the length of their prefix.
func wirePrefixes(all []netip.Prefix) []prefixed {
	var wire []prefixed
	for _, p := range all {
		wire = append(wire, prefixed{p.Addr().String(), p.Bits()})
	}
	return wire
}

// readPrefixes reads the tt:Manual addresses of a family, nil when there are none.
func readPrefixes(e *etree.Element, family string) ([]netip.Prefix, error) {
	var all []netip.Prefix
	for _, manual := range e.SelectElements("Manual") {
		text, err := word(manual, "Address")
		if err != nil {
			return nil, err
		}
		length, err := integer(manual, "PrefixLength")
		if err != nil {
			return nil, err
		}
		a, ok := parseAddress(family, text)
		p := netip.PrefixFrom(a, length)
		if !ok || !p.IsValid() {
			return nil, badAddress(family, text)
		}
		all = append(all, p)
	}
	return all, nil
}

// wireInterface is a tt:NetworkInterface.
type wireInterface struct {
	Token   string `xml:"token,attr"`
	Enabled bool   `xml:"tt:Enabled"`
	Name    string `xml:"tt:Info>tt:Name"`
	MAC     string `xml:"tt:Info>tt:HwAddress"`
	MTU     int    `xml:"tt:Info>tt:MTU"`
	IPv4    struct {
		Enabled bool       `xml:"tt:Enabled"`
		Manual  []prefixed `xml:"tt:Config>tt:Manual"`
		DHCP    bool       `xml:"tt:Config>tt:DHCP"`
	} `xml:"tt:IPv4"`
	IPv6 struct {
		Enabled      bool       `xml:"tt:Enabled"`
		RouterAdvert bool       `xml:"tt:Config>tt:AcceptRouterAdvert"`
		DHCP         string     `xml:"tt:Config>tt:DHCP"`
		Manual       []prefixed `xml:"tt:Config>tt:Manual"`
	} `xml:"tt:IPv6"`
}

// getNetworkInterfaces: section 8.2.10.
func (s *service) getNetworkInterfaces(*etree.Element) (any, error) {
	reply := struct {
		XMLName    xml.Name        `xml:"tds:GetNetworkInterfacesResponse"`
		Interfaces []wireInterface `xml:"tds:NetworkInterfaces"`
	}{}
	for _, i := range s.cam.Network().Interfaces {
		w := wireInterface{Token: i.Token, Enabled: i.Enabled, Name: i.Name, MAC: i.MAC, MTU: i.MTU}
		w.IPv4.Enabled, w.IPv4.DHCP, w.IPv4.Manual = i.IPv4.Enabled, i.IPv4.DHCP, wirePrefixes(i.IPv4.Addresses)
		w.IPv6.Enabled, w.IPv6.RouterAdvert = i.IPv6.Enabled, i.IPv6.RouterAdvert
		w.IPv6.DHCP, w.IPv6.Manual = i.IPv6.DHCP, wirePrefixes(i.IPv6.Addresses)
		reply.Interfaces = append(reply.Interfaces, w)
	}
	return reply, nil
}

// setInterface takes what a tt:NetworkInterfaceSetConfiguration names, and leaves the
// rest, section 8.2.11. A Link is dropped: there is none to set.
func setInterface(set *etree.Element, to *camera.Interface) error {
	// The camera has no IEEE 802.11. A client that writes all of its types has a Dot11
	// with an empty SSID, which names no network.
	for _, dot11 := range set.FindElements("Extension/Dot11") {
		if ssid := dot11.SelectElement("SSID"); ssid == nil || value(ssid) != "" {
			return &soap.Fault{
				Receiver: true, Subcodes: []string{"ter:ActionNotSupported", "ter:InvalidDot11"},
				Reason: "the camera has no IEEE 802.11",
			}
		}
	}
	if err := optional(set, "Enabled", &to.Enabled); err != nil {
		return err
	}
	if mtu := set.SelectElement("MTU"); mtu != nil {
		n, err := number(mtu)
		if err != nil {
			return err
		}
		to.MTU = n
	}
	if ipv4 := set.SelectElement("IPv4"); ipv4 != nil {
		if err := optional(ipv4, "Enabled", &to.IPv4.Enabled); err != nil {
			return err
		}
		if err := optional(ipv4, "DHCP", &to.IPv4.DHCP); err != nil {
			return err
		}
		manual, err := readPrefixes(ipv4, "IPv4")
		if err != nil {
			return err
		}
		if manual != nil {
			to.IPv4.Addresses = manual
		}
	}
	if ipv6 := set.SelectElement("IPv6"); ipv6 != nil {
		if err := optional(ipv6, "Enabled", &to.IPv6.Enabled); err != nil {
			return err
		}
		if err := optional(ipv6, "AcceptRouterAdvert", &to.IPv6.RouterAdvert); err != nil {
			return err
		}
		if dhcp := ipv6.SelectElement("DHCP"); dhcp != nil {
			to.IPv6.DHCP = value(dhcp)
		}
		manual, err := readPrefixes(ipv6, "IPv6")
		if err != nil {
			return err
		}
		if manual != nil {
			to.IPv6.Addresses = manual
		}
	}
	// The camera would refuse it too, without the subcode of the operation.
	least := camera.MinMTU
	if to.IPv6.Enabled {
		least = camera.MinMTUv6
	}
	if to.MTU < least || to.MTU > camera.MaxMTU {
		return soap.Invalid("ter:InvalidMtuValue", "the MTU %d: want %d to %d", to.MTU, least, camera.MaxMTU)
	}
	return nil
}

// readdressed tells whether a real camera would have to reboot to take the change: its
// addresses, or how it gets them, are no longer what they were.
func readdressed(before, after camera.Interface) bool {
	return !slices.Equal(before.IPv4.Addresses, after.IPv4.Addresses) || before.IPv4.DHCP != after.IPv4.DHCP ||
		!slices.Equal(before.IPv6.Addresses, after.IPv6.Addresses) || before.IPv6.DHCP != after.IPv6.DHCP
}

func (s *service) setNetworkInterfaces(request *etree.Element) (any, error) {
	token, err := word(request, "InterfaceToken")
	if err != nil {
		return nil, err
	}
	set, err := child(request, "NetworkInterface")
	if err != nil {
		return nil, err
	}
	var reboot bool
	err = s.cam.UpdateNetwork(func(n *camera.Network) error {
		i := slices.IndexFunc(n.Interfaces, func(i camera.Interface) bool { return i.Token == token })
		if i < 0 {
			return soap.Invalid("ter:InvalidNetworkInterface", "the camera has no interface %.64q", token)
		}
		before := n.Interfaces[i] // its lists are replaced, never written to
		if err := setInterface(set, &n.Interfaces[i]); err != nil {
			return err
		}
		reboot = readdressed(before, n.Interfaces[i])
		return nil
	})
	if err != nil {
		return nil, err
	}
	return struct {
		XMLName xml.Name `xml:"tds:SetNetworkInterfacesResponse"`
		Reboot  bool     `xml:"tds:RebootNeeded"`
	}{Reboot: reboot}, nil
}

// wireProtocol is a tt:NetworkProtocol.
type wireProtocol struct {
	Name    string `xml:"tt:Name"`
	Enabled bool   `xml:"tt:Enabled"`
	Ports   []int  `xml:"tt:Port"`
}

// getNetworkProtocols: section 8.2.12.
func (s *service) getNetworkProtocols(*etree.Element) (any, error) {
	reply := struct {
		XMLName   xml.Name       `xml:"tds:GetNetworkProtocolsResponse"`
		Protocols []wireProtocol `xml:"tds:NetworkProtocols"`
	}{}
	for _, p := range s.cam.Network().Protocols {
		reply.Protocols = append(reply.Protocols, wireProtocol{p.Name, p.Enabled, p.Ports})
	}
	return reply, nil
}

// setProtocol takes a tt:NetworkProtocol into the protocol of its name, whose ports stay
// when it has none. The camera has HTTP and RTSP alone.
func setProtocol(set *etree.Element, protocols []camera.Protocol) error {
	name, err := word(set, "Name")
	if err != nil {
		return err
	}
	enabled, err := boolean(set, "Enabled")
	if err != nil {
		return err
	}
	var ports []int
	for _, e := range set.SelectElements("Port") {
		port, err := number(e)
		if err != nil {
			return err
		}
		ports = append(ports, port)
	}
	i := slices.IndexFunc(protocols, func(p camera.Protocol) bool { return p.Name == name })
	switch {
	case i >= 0:
	case name == "HTTPS" && enabled: // section 8.2.13
		return &soap.Fault{
			Receiver: true, Subcodes: []string{"ter:ActionNotSupported", "ter:EnablingTlsFailed"},
			Reason: "the camera has no TLS",
		}
	default:
		return soap.Invalid("ter:ServiceNotSupported", "the camera has no protocol %.64q", name)
	}
	protocols[i].Enabled = enabled
	if ports != nil {
		protocols[i].Ports = ports
	}
	return nil
}

// sharedPort refuses a port that two protocols would have, section 8.2.13.
func sharedPort(protocols []camera.Protocol) error {
	owner := map[int]string{}
	for _, p := range protocols {
		for _, port := range p.Ports {
			if other, taken := owner[port]; taken && other != p.Name {
				return soap.Invalid("ter:PortAlreadyInUse", "the port %d is that of %s and of %s", port, other, p.Name)
			}
			owner[port] = p.Name
		}
	}
	return nil
}

// setNetworkProtocols changes the protocols that it names, section 8.2.13.
func (s *service) setNetworkProtocols(request *etree.Element) (any, error) {
	all, err := list(request, "NetworkProtocols")
	if err != nil {
		return nil, err
	}
	return changed(request, s.cam.UpdateNetwork(func(n *camera.Network) error {
		for _, set := range all {
			if err := setProtocol(set, n.Protocols); err != nil {
				return err
			}
		}
		return sharedPort(n.Protocols)
	}))
}

// getNetworkDefaultGateway: section 8.2.14.
func (s *service) getNetworkDefaultGateway(*etree.Element) (any, error) {
	reply := struct {
		XMLName xml.Name `xml:"tds:GetNetworkDefaultGatewayResponse"`
		Gateway struct {
			IPv4 []string `xml:"tt:IPv4Address"`
			IPv6 []string `xml:"tt:IPv6Address"`
		} `xml:"tds:NetworkGateway"`
	}{}
	for _, a := range s.cam.Network().Gateways {
		if a.Is4() {
			reply.Gateway.IPv4 = append(reply.Gateway.IPv4, a.String())
		} else {
			reply.Gateway.IPv6 = append(reply.Gateway.IPv6, a.String())
		}
	}
	return reply, nil
}

// setNetworkDefaultGateway replaces the gateways, section 8.2.15.
func (s *service) setNetworkDefaultGateway(request *etree.Element) (any, error) {
	var gateways []netip.Addr
	for _, family := range []string{"IPv4", "IPv6"} {
		for _, e := range request.SelectElements(family + "Address") {
			a, ok := parseAddress(family, value(e))
			if !ok {
				return nil, soap.Invalid("ter:InvalidGatewayAddress", "%.64q is not an address of %s", value(e), family)
			}
			gateways = append(gateways, a)
		}
	}
	return changed(request, s.cam.UpdateNetwork(func(n *camera.Network) error {
		n.Gateways = gateways
		return nil
	}))
}
