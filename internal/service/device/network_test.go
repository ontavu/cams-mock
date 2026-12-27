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
	"fmt"
	"net/netip"
	"strings"
	"testing"

	"github.com/ontavu/cams-mock/internal/camera"
)

// hostnameTree is the reply of GetHostname. The camera has a name of its own, and takes
// none from DHCP.
func hostnameTree(name string) string {
	return nest("tds:GetHostnameResponse", nest("tds:HostnameInformation",
		"tt:FromDHCP \"false\"\n", "tt:Name \""+name+"\"\n"))
}

func TestHostname(t *testing.T) {
	l := start(t)
	l.accepts(t, request("SetHostname", in("tds:Name", "\n  Garage-2.example.org ")))
	l.answers(t, "<tds:GetHostname/>", hostnameTree("Garage-2.example.org"))

	const bad = "Sender ter:InvalidArgVal ter:InvalidHostname"
	for _, name := range []string{"-garage", "garage_2", "gar age", "a..b", "192.0.2.1", strings.Repeat("a", 64)} {
		l.refuses(t, request("SetHostname", in("tds:Name", name)), bad)
	}
	// An empty name is one of these: it would ask for that of DHCP, but only of a device
	// that says the capability HostnameFromDHCP, ONVIF Core section 8.2.2.
	for _, name := range []string{
		in("tds:Name", ""), in("tds:Name", " \n\t "), "<tds:Name/>",
		`<tds:Name xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:nil="true"/>`,
	} {
		l.refuses(t, request("SetHostname", name), bad)
	}
	l.refuses(t, "<tds:SetHostname/>", invalidArgs)
}

func address(family, text string) string {
	return in("tt:Type", family) + in("tt:"+family+"Address", text)
}

func manual(name, family, text string) string {
	return nest("tt:"+name, "tt:Type \""+family+"\"\n", "tt:"+family+"Address \""+text+"\"\n")
}

func dnsTree(fromDHCP string, blocks ...string) string {
	return nest("tds:GetDNSResponse", nest("tds:DNSInformation",
		append([]string{"tt:FromDHCP \"" + fromDHCP + "\"\n"}, blocks...)...))
}

func TestDNS(t *testing.T) {
	l := start(t)
	l.accepts(t, request("SetDNS", in("tds:FromDHCP", "true"),
		in("tds:SearchDomain", " example.org "), in("tds:SearchDomain", "lab.example.org"),
		in("tds:DNSManual", address("IPv4", " 192.0.2.1 ")), in("tds:DNSManual", address("IPv6", "2001:db8::1"))))
	set := dnsTree("true", "tt:SearchDomain \"example.org\"\n", "tt:SearchDomain \"lab.example.org\"\n",
		manual("DNSManual", "IPv4", "192.0.2.1"), manual("DNSManual", "IPv6", "2001:db8::1"))
	l.answers(t, "<tds:GetDNS/>", set)

	const ipv4, ipv6 = "Sender ter:InvalidArgVal ter:InvalidIPv4Address", "Sender ter:InvalidArgVal ter:InvalidIPv6Address"
	// A request has all the settings: what is wrong comes with what is right, and nothing
	// of it is kept.
	with := func(servers ...string) string {
		return request("SetDNS", in("tds:FromDHCP", "false"), in("tds:SearchDomain", "other.example.org"),
			in("tds:DNSManual", address("IPv4", "192.0.2.9")), strings.Join(servers, ""))
	}
	server := func(family, text string) string { return in("tds:DNSManual", address(family, text)) }
	for bad, want := range map[string]string{
		server("IPv4", "192.0.2"):          ipv4,
		server("IPv4", "192.0.2.01"):       ipv4,
		server("IPv4", "2001:db8::1"):      ipv4,
		server("IPv4", "::ffff:192.0.2.1"): ipv4,
		server("IPv4", ""):                 ipv4,
		server("IPv6", "192.0.2.1"):        ipv6,
		server("IPv6", "::ffff:192.0.2.1"): ipv6, // an IPv4 address, however it is written
		server("IPv6", "fe80::1%eth0"):     ipv6,
		server("IPv6", "ns.example.org"):   ipv6,
		server("IPv5", "192.0.2.1"):        invalidValue,
		in("tds:DNSManual", in("tt:Type", "IPv4")+in("tt:IPv6Address", "2001:db8::1")): invalidArgs,
		in("tds:DNSManual", in("tt:Type", "")+in("tt:IPv4Address", "192.0.2.1")):       invalidValue,
		in("tds:SearchDomain", "bad_domain"):                                           invalidValue,
		strings.Repeat(server("IPv4", "192.0.2.2"), 8):                                 invalidValue, // nine
		strings.Repeat(in("tds:SearchDomain", "a"), 8):                                 invalidValue,
	} {
		l.refuses(t, with(bad), want)
	}

	// An element that is empty throughout is as absent, the others being taken.
	l.accepts(t, request("SetDNS", in("tds:FromDHCP", "false"),
		in("tds:SearchDomain", ""), in("tds:SearchDomain", "example.net"), in("tds:SearchDomain", " \n "),
		in("tds:DNSManual", address("", " ")), in("tds:DNSManual", address("IPv4", "192.0.2.3")), "<tds:DNSManual/>",
		in("tds:DNSManual", address("IPv6", "2001:db8::53"))))
	l.answers(t, "<tds:GetDNS/>", dnsTree("false", "tt:SearchDomain \"example.net\"\n",
		manual("DNSManual", "IPv4", "192.0.2.3"), manual("DNSManual", "IPv6", "2001:db8::53")))

	// What a request does not name is no more.
	l.accepts(t, request("SetDNS", in("tds:FromDHCP", "false")))
	l.answers(t, "<tds:GetDNS/>", dnsTree("false"))
}

func ntpTree(fromDHCP string, blocks ...string) string {
	return nest("tds:GetNTPResponse", nest("tds:NTPInformation",
		append([]string{"tt:FromDHCP \"" + fromDHCP + "\"\n"}, blocks...)...))
}

func TestNTP(t *testing.T) {
	l := start(t)
	ntp := func(family, text string) string {
		name := "tt:" + family + "Address"
		if family == "DNS" {
			name = "tt:DNSname"
		}
		return in("tds:NTPManual", in("tt:Type", family)+in(name, text))
	}
	// An address is kept in its canonical form, RFC 5952; an element that is empty
	// throughout is as absent.
	l.accepts(t, request("SetNTP", in("tds:FromDHCP", "true"),
		ntp("IPv4", "192.0.2.2"), ntp("IPv6", "2001:db8::2"), in("tds:NTPManual", in("tt:Type", "")+in("tt:DNSname", " ")),
		ntp("DNS", " ntp.example.org "), ntp("IPv6", "2001:0DB8:0000:0000:0000:0000:0000:0003"),
		ntp("IPv4", "192.0.2.4"), ntp("DNS", "time.example.net")))
	l.answers(t, "<tds:GetNTP/>", ntpTree("true", manual("NTPManual", "IPv4", "192.0.2.2"),
		manual("NTPManual", "IPv6", "2001:db8::2"), "tt:NTPManual\n  tt:Type \"DNS\"\n  tt:DNSname \"ntp.example.org\"\n",
		manual("NTPManual", "IPv6", "2001:db8::3"), manual("NTPManual", "IPv4", "192.0.2.4"),
		"tt:NTPManual\n  tt:Type \"DNS\"\n  tt:DNSname \"time.example.net\"\n"))

	const name = "Sender ter:InvalidArgVal ter:InvalidDnsName"
	with := func(servers ...string) string {
		return request("SetNTP", in("tds:FromDHCP", "false"), ntp("IPv4", "192.0.2.9"), strings.Join(servers, ""))
	}
	for bad, want := range map[string]string{
		ntp("DNS", "bad_name"):          name,
		ntp("DNS", ""):                  name,
		ntp("DNS", "192.0.2.1"):         name, // an address, which its Type has to say
		ntp("DNS", "2001:db8::1"):       name,
		ntp("IPv4", "ntp.example.org"):  "Sender ter:InvalidArgVal ter:InvalidIPv4Address",
		ntp("IPv6", "::ffff:192.0.2.1"): "Sender ter:InvalidArgVal ter:InvalidIPv6Address",
		ntp("Name", "ntp.example.org"):  invalidValue,
		in("tds:NTPManual", in("tt:Type", "")+in("tt:IPv4Address", "192.0.2.1")):    invalidValue,
		in("tds:NTPManual", in("tt:Type", "DNS")+in("tt:IPv4Address", "192.0.2.1")): invalidArgs,
		strings.Repeat(ntp("IPv4", "192.0.2.3"), 8):                                 invalidValue,
	} {
		l.refuses(t, with(bad), want)
	}

	// A clock that follows NTP needs a server, ONVIF Core section 8.2.7.
	l.accepts(t, request("SetSystemDateAndTime", in("tds:DateTimeType", "NTP"), in("tds:DaylightSavings", "false")))
	l.refuses(t, request("SetNTP", in("tds:FromDHCP", "false")),
		"Sender ter:InvalidArgVal ter:TimeSyncedToNtp")
}

// interfaceTree is the reply of GetNetworkInterfaces.
type interfaceTree struct {
	enabled, mtu                  string
	ipv4Enabled, ipv4DHCP         string
	ipv6Enabled, advert, ipv6DHCP string
	ipv4, ipv6                    []string // each an address and the length of its prefix
}

func (i interfaceTree) String() string {
	manuals := func(all []string) (blocks []string) {
		for _, a := range all {
			address, bits, _ := strings.Cut(a, "/")
			blocks = append(blocks, nest("tt:Manual", "tt:Address \""+address+"\"\n", "tt:PrefixLength \""+bits+"\"\n"))
		}
		return blocks
	}
	ipv4 := append(manuals(i.ipv4), "tt:DHCP \""+i.ipv4DHCP+"\"\n")
	ipv6 := append([]string{"tt:AcceptRouterAdvert \"" + i.advert + "\"\n", "tt:DHCP \"" + i.ipv6DHCP + "\"\n"}, manuals(i.ipv6)...)
	return nest("tds:GetNetworkInterfacesResponse", nest(`tds:NetworkInterfaces token="eth0"`,
		"tt:Enabled \""+i.enabled+"\"\n",
		nest("tt:Info", "tt:Name \"eth0\"\n", "tt:HwAddress \"02:39:c3:33:e5:eb\"\n", "tt:MTU \""+i.mtu+"\"\n"),
		nest("tt:IPv4", "tt:Enabled \""+i.ipv4Enabled+"\"\n", nest("tt:Config", ipv4...)),
		nest("tt:IPv6", "tt:Enabled \""+i.ipv6Enabled+"\"\n", nest("tt:Config", ipv6...))))
}

// setNetwork asks for a change of eth0, with what is inside tds:NetworkInterface.
func setNetwork(inside ...string) string {
	return request("SetNetworkInterfaces", in("tds:InterfaceToken", "eth0"), in("tds:NetworkInterface", strings.Join(inside, "")))
}

func rebootNeeded(needed bool) string {
	return fmt.Sprintf("tds:SetNetworkInterfacesResponse\n  tds:RebootNeeded \"%v\"\n", needed)
}

func prefixed(address, bits string) string {
	return in("tt:Manual", in("tt:Address", address)+in("tt:PrefixLength", bits))
}

func TestNetworkInterfaces(t *testing.T) {
	l := start(t)
	// Every value is another than at the start.
	l.answers(t, setNetwork(
		in("tt:Enabled", "false"), in("tt:MTU", "1400"),
		in("tt:IPv4", in("tt:Enabled", "false")+prefixed("10.1.2.3", "16")+prefixed("10.1.2.4", "32")+in("tt:DHCP", "true")),
		in("tt:IPv6", in("tt:Enabled", "true")+in("tt:AcceptRouterAdvert", "true")+
			prefixed("2001:db8::5", "48")+prefixed("2001:db8::7", "56")+in("tt:DHCP", "Stateless"))), rebootNeeded(true))
	now := interfaceTree{
		enabled: "false", mtu: "1400", ipv4Enabled: "false", ipv4DHCP: "true", ipv4: []string{"10.1.2.3/16", "10.1.2.4/32"},
		ipv6Enabled: "true", advert: "true", ipv6DHCP: "Stateless", ipv6: []string{"2001:db8::5/48", "2001:db8::7/56"},
	}
	l.answers(t, "<tds:GetNetworkInterfaces/>", now.String())

	// What is not in a request stays; a list of Manual replaces the list.
	for _, c := range []struct {
		request string
		reboot  bool
		change  func()
	}{
		{setNetwork(), false, func() {}},
		{setNetwork(in("tt:Enabled", "true"), in("tt:MTU", "9000")), false, func() { now.enabled, now.mtu = "true", "9000" }},
		{setNetwork(in("tt:IPv4", in("tt:Enabled", "true"))), false, func() { now.ipv4Enabled = "true" }},
		{setNetwork(in("tt:IPv4", prefixed("10.1.2.3", "16")+prefixed("10.1.2.4", "32"))), false, func() {}},
		{setNetwork(in("tt:IPv4", prefixed("10.9.9.9", "0"))), true, func() { now.ipv4 = []string{"10.9.9.9/0"} }},
		{setNetwork(in("tt:IPv4", in("tt:DHCP", "false"))), true, func() { now.ipv4DHCP = "false" }},
		{setNetwork(in("tt:IPv6", in("tt:AcceptRouterAdvert", "false")+in("tt:Enabled", "false"))), false,
			func() { now.advert, now.ipv6Enabled = "false", "false" }},
		{setNetwork(in("tt:IPv6", in("tt:AcceptRouterAdvert", "true"))), false, func() { now.advert = "true" }},
		{setNetwork(in("tt:IPv6", prefixed("2001:db8::6", "128"))), true, func() { now.ipv6 = []string{"2001:db8::6/128"} }},
		{setNetwork(in("tt:IPv6", in("tt:DHCP", "Auto"))), true, func() { now.ipv6DHCP = "Auto" }},
		{setNetwork(in("tt:IPv6", in("tt:DHCP", "Stateful"))), true, func() { now.ipv6DHCP = "Stateful" }},
		// A Link is read and dropped, and so is what is unknown in an Extension.
		{setNetwork(in("tt:Link", in("tt:Speed", "10")), in("tt:Extension", in("tt:Dot3", ""))), false, func() {}},
		// A client that writes all of its types has a Dot11 whose SSID is empty: it names
		// no network.
		{setNetwork(in("tt:Extension", in("tt:Dot11", in("tt:SSID", "")+in("tt:Priority", "0")))), false, func() {}},
	} {
		l.answers(t, c.request, rebootNeeded(c.reboot))
		c.change()
		l.answers(t, "<tds:GetNetworkInterfaces/>", now.String())
	}
}

func TestNetworkInterfacesRefused(t *testing.T) {
	l := start(t)
	const (
		mtu         = "Sender ter:InvalidArgVal ter:InvalidMtuValue"
		ipv4        = "Sender ter:InvalidArgVal ter:InvalidIPv4Address"
		ipv6        = "Sender ter:InvalidArgVal ter:InvalidIPv6Address"
		dot11       = "Receiver ter:ActionNotSupported ter:InvalidDot11"
		noInterface = "Sender ter:InvalidArgVal ter:InvalidNetworkInterface"
	)
	// What comes with a fault is good, and is not kept either.
	good := in("tt:Enabled", "false")
	for _, c := range []struct{ request, want string }{
		{request("SetNetworkInterfaces", in("tds:InterfaceToken", "eth1"), in("tds:NetworkInterface", good)), noInterface},
		{request("SetNetworkInterfaces", in("tds:InterfaceToken", ""), in("tds:NetworkInterface", good)), noInterface},
		{request("SetNetworkInterfaces", in("tds:InterfaceToken", "eth1"), in("tds:NetworkInterface", in("tt:MTU", "67"))),
			noInterface},
		{setNetwork(good, in("tt:MTU", "67")), mtu},
		{setNetwork(good, in("tt:MTU", "9001")), mtu},
		{setNetwork(good, in("tt:MTU", "-1500")), mtu},
		{setNetwork(good, in("tt:MTU", "1279"), in("tt:IPv6", in("tt:Enabled", "true"))), mtu},
		// Here an element that is empty throughout is not as absent: a client that writes all
		// of its types writes an Enabled of false too, and to take the rest would switch off
		// without a word.
		{setNetwork(good, in("tt:IPv4", "<tt:Manual/>")), invalidArgs},
		{setNetwork(good, in("tt:IPv4", prefixed("10.0.0.256", "24"))), ipv4},
		{setNetwork(good, in("tt:IPv4", prefixed("2001:db8::1", "24"))), ipv4},
		{setNetwork(good, in("tt:IPv4", prefixed("::ffff:10.0.0.1", "24"))), ipv4},
		{setNetwork(good, in("tt:IPv4", prefixed("", "0"))), ipv4},
		{setNetwork(good, in("tt:IPv4", prefixed("10.0.0.1", "33"))), ipv4},
		{setNetwork(good, in("tt:IPv4", prefixed("10.0.0.1", "-1"))), ipv4},
		{setNetwork(good, in("tt:IPv4", prefixed("10.0.0.1", "24")+prefixed("x", "24"))), ipv4},
		{setNetwork(good, in("tt:IPv6", prefixed("10.0.0.1", "64"))), ipv6},
		{setNetwork(good, in("tt:IPv6", prefixed("::ffff:10.0.0.1", "64"))), ipv6},
		{setNetwork(good, in("tt:IPv6", prefixed("fe80::1%eth0", "64"))), ipv6},
		{setNetwork(good, in("tt:IPv6", prefixed("2001:db8::1", "129"))), ipv6},
		{setNetwork(good, in("tt:IPv6", in("tt:DHCP", "On"))), invalidValue},
		{setNetwork(good, in("tt:IPv4", strings.Repeat(prefixed("10.0.0.1", "24"), 9))), invalidValue},
		{setNetwork(good, in("tt:Extension", in("tt:Dot11", in("tt:SSID", "6c6162")))), dot11},
		{setNetwork(good, in("tt:Extension", in("tt:Dot11", ""))), dot11},
		// The second of two.
		{setNetwork(good, in("tt:Extension", in("tt:Dot11", in("tt:SSID", ""))+in("tt:Dot11", in("tt:SSID", "6c6162")))), dot11},
	} {
		l.refuses(t, c.request, c.want)
	}

	// The bounds themselves are taken: 68 without IPv6, and 1280 with it.
	l.answers(t, setNetwork(in("tt:MTU", "68")), rebootNeeded(false))
	l.refuses(t, setNetwork(in("tt:IPv6", in("tt:Enabled", "true"))), mtu)
	l.answers(t, setNetwork(in("tt:MTU", "1280"), in("tt:IPv6", in("tt:Enabled", "true"))), rebootNeeded(false))
}

// A camera whose host is a name has no address, and is told one.
func TestNetworkInterfacesByName(t *testing.T) {
	l := start(t, func(spec *camera.Spec) { spec.Host = "lab.example.org" })
	now := interfaceTree{
		enabled: "true", mtu: "1500", ipv4Enabled: "true", ipv4DHCP: "false", ipv6Enabled: "false", advert: "false", ipv6DHCP: "Off",
	}
	l.answers(t, "<tds:GetNetworkInterfaces/>", now.String())
	l.answers(t, setNetwork(in("tt:IPv4", prefixed("192.0.2.7", "24"))), rebootNeeded(true))
	now.ipv4 = []string{"192.0.2.7/24"}
	l.answers(t, "<tds:GetNetworkInterfaces/>", now.String())
	if got := l.cam.ServiceURL("device_service"); got != "http://lab.example.org:8081/onvif/device_service" {
		t.Errorf("the camera has moved to %s", got)
	}
}

func setProtocol(protocols ...string) string {
	var all []string
	for _, p := range protocols {
		all = append(all, in("tds:NetworkProtocols", p))
	}
	return request("SetNetworkProtocols", all...)
}

func protocol(name, enabled string, ports ...string) string {
	text := in("tt:Name", name) + in("tt:Enabled", enabled)
	for _, port := range ports {
		text += in("tt:Port", port)
	}
	return text
}

func TestNetworkProtocols(t *testing.T) {
	l := start(t)
	get := func(http, rtsp string) {
		t.Helper()
		l.answers(t, "<tds:GetNetworkProtocols/>", nest("tds:GetNetworkProtocolsResponse", http, rtsp))
	}
	// Every value is another than at the start.
	l.accepts(t, setProtocol(protocol("RTSP", "false", "1554", " 2554 "), protocol("HTTP", "false", "80")))
	get(protocolTree("HTTP", "false", "80"), protocolTree("RTSP", "false", "1554", "2554"))
	// Without a port, the ports stay; a protocol that is not named stays.
	l.accepts(t, setProtocol(protocol("HTTP", "true")))
	get(protocolTree("HTTP", "true", "80"), protocolTree("RTSP", "false", "1554", "2554"))
	// The last of two of a name is the one that counts.
	l.accepts(t, setProtocol(protocol("RTSP", "true", "554"), protocol("RTSP", "true", "555")))
	get(protocolTree("HTTP", "true", "80"), protocolTree("RTSP", "true", "555"))
	// Ports are exchanged: what counts is what they come to.
	l.accepts(t, setProtocol(protocol("HTTP", "true", "555"), protocol("RTSP", "true", "80", "80")))
	get(protocolTree("HTTP", "true", "555"), protocolTree("RTSP", "true", "80", "80"))

	const (
		notHeld = "Sender ter:InvalidArgVal ter:ServiceNotSupported"
		inUse   = "Sender ter:InvalidArgVal ter:PortAlreadyInUse"
	)
	good := protocol("HTTP", "false", "8000")
	for bad, want := range map[string]string{
		protocol("HTTPS", "true", "443"):                                      "Receiver ter:ActionNotSupported ter:EnablingTlsFailed",
		protocol("HTTPS", "false", "443"):                                     notHeld,
		protocol("FTP", "true", "21"):                                         notHeld,
		protocol("http", "true"):                                              notHeld,
		protocol("", "true"):                                                  notHeld,
		protocol("RTSP", "true", "8000"):                                      inUse,
		protocol("RTSP", "false", "80", "8000"):                               inUse,
		protocol("RTSP", "true", "0"):                                         invalidValue,
		protocol("RTSP", "true", "65536"):                                     invalidValue,
		protocol("RTSP", "true", "1", "2", "3", "4", "5", "6", "7", "8", "9"): invalidValue,
	} {
		l.refuses(t, setProtocol(good, bad), want)
	}
	l.refuses(t, "<tds:SetNetworkProtocols/>", invalidArgs)
}

func gatewayTree(blocks ...string) string {
	return nest("tds:GetNetworkDefaultGatewayResponse", nest("tds:NetworkGateway", blocks...))
}

func TestGateway(t *testing.T) {
	l := start(t)
	l.accepts(t, request("SetNetworkDefaultGateway", in("tds:IPv6Address", "2001:db8::fe"), in("tds:IPv6Address", "2001:db8:1::fe"),
		in("tds:IPv4Address", " 192.0.2.254 "), in("tds:IPv4Address", "10.0.0.1")))
	l.answers(t, "<tds:GetNetworkDefaultGateway/>", gatewayTree("tt:IPv4Address \"192.0.2.254\"\n",
		"tt:IPv4Address \"10.0.0.1\"\n", "tt:IPv6Address \"2001:db8::fe\"\n", "tt:IPv6Address \"2001:db8:1::fe\"\n"))

	const bad = "Sender ter:InvalidArgVal ter:InvalidGatewayAddress"
	for _, address := range []string{
		in("tds:IPv4Address", "2001:db8::1"), in("tds:IPv4Address", "gateway"),
		in("tds:IPv6Address", "192.0.2.1"), in("tds:IPv6Address", "::ffff:192.0.2.1"), in("tds:IPv6Address", "fe80::1%eth0"),
	} {
		l.refuses(t, request("SetNetworkDefaultGateway", in("tds:IPv4Address", "192.0.2.9"), address), bad)
	}
	l.refuses(t, request("SetNetworkDefaultGateway", strings.Repeat(in("tds:IPv4Address", "192.0.2.1"), 9)), invalidValue)
	if got := l.cam.Network().Gateways; len(got) != 4 || got[0] != netip.MustParseAddr("192.0.2.254") {
		t.Errorf("the gateways are %v", got)
	}

	// An element that is empty throughout is as absent, the others being taken.
	l.accepts(t, request("SetNetworkDefaultGateway",
		in("tds:IPv4Address", ""), in("tds:IPv4Address", "192.0.2.253"), in("tds:IPv6Address", " \n "),
		in("tds:IPv6Address", "2001:db8::fd")))
	l.answers(t, "<tds:GetNetworkDefaultGateway/>",
		gatewayTree("tt:IPv4Address \"192.0.2.253\"\n", "tt:IPv6Address \"2001:db8::fd\"\n"))

	// A request without an address leaves none.
	l.accepts(t, "<tds:SetNetworkDefaultGateway/>")
	l.answers(t, "<tds:GetNetworkDefaultGateway/>", gatewayTree())
}
