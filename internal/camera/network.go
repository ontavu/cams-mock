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

package camera

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/ontavu/cams-go-utils/utils"
)

// What a change of the network is refused with, beside ErrBadSetting.
const (
	ErrBadHostname = utils.ConstError("bad host name")
	ErrNTPInUse    = utils.ConstError("the clock follows NTP, which needs a server")
)

// The limits of the network, for a client to be told.
const (
	// MaxNTPServers is how many NTP servers a camera holds.
	MaxNTPServers = maxEntries

	MinMTU, MaxMTU = 68, 9000 // the least of IPv4, RFC 791 section 3.2; a jumbo frame
	MinMTUv6       = 1280     // with IPv6, RFC 8200 section 5
)

const (
	// maxEntries bounds each list of the network.
	maxEntries = 8

	initialMTU = 1500

	maxHostnameLen = 253 // RFC 1035 section 2.3.4, written without the last dot
	maxDNSLabelLen = 63  // RFC 1035 section 2.3.4

	defaultHostname  = "cams-mock"
	networkInterface = "eth0"

	// What the address of the host is taken to have, as nothing tells.
	prefixV4, prefixV6 = 24, 64

	dhcpOff = "Off"
)

// Network is what the camera says of its network. It is for show: nothing of it
// changes the host, the camera's addresses, or where the mock listens.
type Network struct {
	Hostname   string // empty: from DHCP, ONVIF Core section 8.2.2
	DNS        DNS
	NTP        NTP
	Interfaces []Interface // one
	Protocols  []Protocol  // HTTP and RTSP
	Gateways   []netip.Addr
}

// DNS is how the camera finds names.
type DNS struct {
	FromDHCP bool
	Search   []string // domains
	Servers  []netip.Addr
}

// NTP is where the camera would get the time.
type NTP struct {
	FromDHCP bool
	Servers  []string // addresses or names
}

func (n NTP) configured() bool { return n.FromDHCP || len(n.Servers) > 0 }

// Interface is a network interface.
type Interface struct {
	Token, Name, MAC string
	Enabled          bool
	MTU              int
	IPv4             IPv4
	IPv6             IPv6
}

// IPv4 is the part of an interface that is about IPv4.
type IPv4 struct {
	Enabled, DHCP bool
	Addresses     []netip.Prefix
}

// IPv6 is the part of an interface that is about IPv6.
type IPv6 struct {
	Enabled, RouterAdvert bool
	DHCP                  string // "Auto", "Stateful", "Stateless" or "Off"
	Addresses             []netip.Prefix
}

// Protocol is a protocol the camera is reached by.
type Protocol struct {
	Name    string
	Enabled bool
	Ports   []int
}

func (n Network) clone() Network {
	n.DNS.Search = slices.Clone(n.DNS.Search)
	n.DNS.Servers = slices.Clone(n.DNS.Servers)
	n.NTP.Servers = slices.Clone(n.NTP.Servers)
	n.Gateways = slices.Clone(n.Gateways)
	n.Interfaces = slices.Clone(n.Interfaces)
	for i := range n.Interfaces {
		n.Interfaces[i].IPv4.Addresses = slices.Clone(n.Interfaces[i].IPv4.Addresses)
		n.Interfaces[i].IPv6.Addresses = slices.Clone(n.Interfaces[i].IPv6.Addresses)
	}
	n.Protocols = slices.Clone(n.Protocols)
	for i := range n.Protocols {
		n.Protocols[i].Ports = slices.Clone(n.Protocols[i].Ports)
	}
	return n
}

// initialNetwork tells what is known: the host, and the ports.
func initialNetwork(spec Spec) Network {
	hostname := spec.Name
	if !isHostname(hostname) {
		hostname = defaultHostname
	}
	eth0 := Interface{
		Token: networkInterface, Name: networkInterface, MAC: macOf(string(spec.UUID)),
		Enabled: true, MTU: initialMTU, IPv6: IPv6{DHCP: dhcpOff},
	}
	addr, err := netip.ParseAddr(spec.Host)
	addr = addr.Unmap()
	switch {
	case err != nil: // the host is a name, so the address is not known
		eth0.IPv4.Enabled = true
	case addr.Is4():
		eth0.IPv4 = IPv4{Enabled: true, Addresses: []netip.Prefix{netip.PrefixFrom(addr, prefixV4)}}
	default:
		eth0.IPv6.Enabled = true
		eth0.IPv6.Addresses = []netip.Prefix{netip.PrefixFrom(addr, prefixV6)}
	}
	return Network{
		Hostname:   hostname,
		Interfaces: []Interface{eth0},
		Protocols: []Protocol{
			{Name: "HTTP", Enabled: true, Ports: []int{spec.HTTPPort}},
			{Name: "RTSP", Enabled: true, Ports: []int{spec.RTSPPort}},
		},
	}
}

// macOf makes a MAC address of the last five bytes of a UUID, so that cameras
// behind one address differ. 02 is for an address that is locally administered,
// and so of no manufacturer.
func macOf(id string) string {
	mac := "02"
	for rest := id[len(id)-10:]; rest != ""; rest = rest[2:] {
		mac += ":" + rest[:2]
	}
	return mac
}

// Network is what the camera says of its network.
func (c *Camera) Network() Network {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state.network.clone()
}

// UpdateNetwork lets f change a copy of the network, and keeps it if it is
// valid. The error of f is returned as it is, and nothing is kept then. The
// camera is locked meanwhile: f must not call it.
func (c *Camera) UpdateNetwork(f func(*Network) error) error {
	return c.update(func(s *state) ([]Change, error) {
		n := s.network.clone()
		if err := f(&n); err != nil {
			return nil, err
		}
		// A copy of its own: f may have left something of its own in n, or keep the
		// address of n, and write there later.
		kept := n.clone()
		if err := kept.check(s.network); err != nil {
			return nil, err
		}
		if s.clock.ntp && !kept.NTP.configured() { // ONVIF Core section 8.2.7
			return nil, ErrNTPInUse
		}
		s.network = kept
		return nil, nil
	})
}

// check tells whether n can take the place of have.
func (n Network) check(have Network) error {
	if n.Hostname != "" && !isHostname(n.Hostname) {
		return badHostname("hostname", n.Hostname)
	}
	for _, domain := range n.DNS.Search {
		if !isHostname(domain) {
			return badHostname("search domain", domain)
		}
	}
	for _, server := range n.NTP.Servers {
		if addr, err := netip.ParseAddr(server); !isHostname(server) && (err != nil || !isAddress(addr)) {
			return badHostname("NTP server", server)
		}
	}
	for _, list := range []struct {
		what string
		len  int
	}{
		{"search domains", len(n.DNS.Search)},
		{"DNS servers", len(n.DNS.Servers)},
		{"NTP servers", len(n.NTP.Servers)},
		{"gateways", len(n.Gateways)},
	} {
		if err := checkRange("number of "+list.what, list.len, 0, maxEntries); err != nil {
			return err
		}
	}
	for _, addr := range n.DNS.Servers {
		if !isAddress(addr) {
			return badAddress("DNS server", addr)
		}
	}
	for _, addr := range n.Gateways {
		if !isAddress(addr) {
			return badAddress("gateway", addr)
		}
	}
	if !slices.EqualFunc(n.Interfaces, have.Interfaces, func(a, b Interface) bool {
		return a.Token == b.Token && a.Name == b.Name && a.MAC == b.MAC
	}) {
		return fmt.Errorf("%w: an interface cannot be added, removed or renamed", ErrBadSetting)
	}
	for _, i := range n.Interfaces {
		if err := i.check(); err != nil {
			return err
		}
	}
	if !slices.EqualFunc(n.Protocols, have.Protocols, func(a, b Protocol) bool { return a.Name == b.Name }) {
		return fmt.Errorf("%w: a protocol cannot be added or removed", ErrBadSetting)
	}
	for _, p := range n.Protocols {
		if err := checkRange("number of ports of "+p.Name, len(p.Ports), 1, maxEntries); err != nil {
			return err
		}
		for _, port := range p.Ports {
			if err := checkPort(port); err != nil {
				return err
			}
		}
	}
	return nil
}

func (i Interface) check() error {
	least := MinMTU
	if i.IPv6.Enabled {
		least = MinMTUv6
	}
	if err := checkRange("MTU", i.MTU, least, MaxMTU); err != nil {
		return err
	}
	if !slices.Contains([]string{"Auto", "Stateful", "Stateless", dhcpOff}, i.IPv6.DHCP) {
		return fmt.Errorf("%w: DHCP for IPv6 %s: want Auto, Stateful, Stateless or Off", ErrBadSetting, quote(i.IPv6.DHCP))
	}
	for _, family := range []struct {
		name      string
		addresses []netip.Prefix
		has       func(netip.Addr) bool
	}{
		{"IPv4", i.IPv4.Addresses, netip.Addr.Is4},
		{"IPv6", i.IPv6.Addresses, func(a netip.Addr) bool { return a.Is6() && !a.Is4In6() }},
	} {
		if err := checkRange("number of addresses of "+family.name, len(family.addresses), 0, maxEntries); err != nil {
			return err
		}
		for _, p := range family.addresses {
			if !p.IsValid() || !family.has(p.Addr()) {
				return fmt.Errorf("%w: address %v: want one of %s, with its prefix", ErrBadSetting, p, family.name)
			}
		}
	}
	return nil
}

// isAddress takes an address without a zone, which is any text, and has a
// meaning on one host alone.
func isAddress(addr netip.Addr) bool { return addr.IsValid() && addr.Zone() == "" }

// isHostname follows RFC 1123 section 2.1, as ONVIF Core sections 8.2.2 and
// 8.2.7 ask.
func isHostname(name string) bool {
	if len(name) > maxHostnameLen {
		return false
	}
	labels := strings.Split(name, ".")
	for _, label := range labels {
		if label == "" || len(label) > maxDNSLabelLen || strings.ContainsFunc(label, notInHostname) ||
			label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
	}
	// Digits alone are a label as another, but four such labels are never a name:
	// #.#.#.# is the form of an address, or of one mistyped.
	return len(labels) != 4 || strings.Trim(name, "0123456789.") != ""
}

func notInHostname(r rune) bool {
	return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-')
}

func badHostname(what, name string) error {
	return fmt.Errorf("%w: %s %s: want labels of letters, digits and hyphens, separated by dots",
		ErrBadHostname, what, quote(name))
}

func badAddress(what string, addr netip.Addr) error {
	return fmt.Errorf("%w: %s %s: want an address without a zone", ErrBadSetting, what, quote(addr.String()))
}
