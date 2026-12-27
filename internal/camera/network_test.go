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

package camera_test

import (
	"fmt"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ontavu/cams-mock/internal/camera"
)

func TestNetwork_Initial(t *testing.T) {
	v4 := func(all ...netip.Prefix) camera.IPv4 { return camera.IPv4{Enabled: true, Addresses: all} }
	for _, tc := range []struct {
		name, host string
		hostname   string
		ipv4       camera.IPv4
		ipv6       camera.IPv6
	}{
		{"lab-1", "192.0.2.7", "lab-1", v4(netip.MustParsePrefix("192.0.2.7/24")), camera.IPv6{DHCP: "Off"}},
		{"lab-1", "fd00::1", "lab-1", camera.IPv4{},
			camera.IPv6{Enabled: true, DHCP: "Off", Addresses: []netip.Prefix{netip.MustParsePrefix("fd00::1/64")}}},
		{"lab-1", "fe80::1%eth0", "lab-1", camera.IPv4{},
			camera.IPv6{Enabled: true, DHCP: "Off", Addresses: []netip.Prefix{netip.MustParsePrefix("fe80::1/64")}}},
		{"lab-1", "::ffff:192.0.2.7", "lab-1", v4(netip.MustParsePrefix("192.0.2.7/24")), camera.IPv6{DHCP: "Off"}},
		{"porch.home", "cams.lan", "porch.home", v4(), camera.IPv6{DHCP: "Off"}},
		{"the_porch", "cams.lan", "cams-mock", v4(), camera.IPv6{DHCP: "Off"}},
		{"porch-", "cams.lan", "cams-mock", v4(), camera.IPv6{DHCP: "Off"}},
		{"192.0.2.7", "cams.lan", "cams-mock", v4(), camera.IPv6{DHCP: "Off"}},
		{"42", "cams.lan", "42", v4(), camera.IPv6{DHCP: "Off"}},
		{"cam.2", "cams.lan", "cam.2", v4(), camera.IPv6{DHCP: "Off"}},
	} {
		t.Run(tc.name+" at "+tc.host, func(t *testing.T) {
			c := newCamera(t, func(s *camera.Spec) { s.Name, s.Host = tc.name, tc.host })
			want := camera.Network{
				Hostname: tc.hostname,
				Interfaces: []camera.Interface{{
					Token: "eth0", Name: "eth0", MAC: "02:12:ab:cd:ef:01", Enabled: true, MTU: 1500,
					IPv4: tc.ipv4, IPv6: tc.ipv6,
				}},
				Protocols: []camera.Protocol{
					{Name: "HTTP", Enabled: true, Ports: []int{8081}},
					{Name: "RTSP", Enabled: true, Ports: []int{8554}},
				},
			}
			if got := c.Network(); !reflect.DeepEqual(got, want) {
				t.Errorf("Network() = %+v, want %+v", got, want)
			}
		})
	}
}

func TestUpdateNetwork(t *testing.T) {
	c := newCamera(t)
	seen, service, stream := watch(c), c.ServiceURL("device_service"), c.StreamURL("main", false)
	var want camera.Network
	set := func(f func(*camera.Network)) {
		t.Helper()
		must(t, c.UpdateNetwork(func(n *camera.Network) error {
			f(n)
			want = *n
			return nil
		}))
		if got := c.Network(); !reflect.DeepEqual(got, want) {
			t.Errorf("Network() = %+v, want %+v", got, want)
		}
	}
	set(func(n *camera.Network) { must(t, fillNetwork(n)) })
	set(func(n *camera.Network) {
		n.Hostname = "porch.home"
		n.DNS.FromDHCP, n.NTP.FromDHCP = true, true
		n.Interfaces[0].Enabled = false
		n.Interfaces[0].MTU = 9000
		n.Interfaces[0].IPv4 = camera.IPv4{Enabled: true, DHCP: true}
		n.Protocols[1].Enabled = false
		n.Protocols[1].Ports = []int{1, 65535}
	})
	for _, dhcp := range []string{"Auto", "Stateful", "Stateless", "Off"} {
		set(func(n *camera.Network) { n.Interfaces[0].IPv6.DHCP = dhcp })
	}
	set(func(n *camera.Network) {
		n.Interfaces[0].MTU = 68
		n.Interfaces[0].IPv6 = camera.IPv6{DHCP: "Off"}
	})
	set(func(n *camera.Network) { n.Interfaces[0].MTU, n.Interfaces[0].IPv6.Enabled = 1280, true })
	set(func(n *camera.Network) {
		eight, search := slices.Repeat([]netip.Addr{netip.MustParseAddr("fd00::1")}, 8), slices.Repeat([]string{"lan"}, 8)
		n.DNS.Servers, n.Gateways, n.DNS.Search, n.NTP.Servers = eight, eight, search, search
		n.Interfaces[0].IPv4.Addresses = slices.Repeat([]netip.Prefix{netip.MustParsePrefix("192.0.2.1/32")}, 8)
		n.Interfaces[0].IPv6.Addresses = slices.Repeat([]netip.Prefix{netip.MustParsePrefix("fd00::1/128")}, 8)
		n.Protocols[0].Ports = slices.Repeat([]int{80}, 8)
	})

	// The settings are for show: nothing moves.
	if c.ServiceURL("device_service") != service || c.StreamURL("main", false) != stream {
		t.Errorf("the addresses are now %s and %s", c.ServiceURL("device_service"), c.StreamURL("main", false))
	}
	seen.want(t)
}

// The function keeps the address of what it was given: what it writes there once it has
// returned is not of the camera.
func TestUpdateNetwork_Kept(t *testing.T) {
	c := newCamera(t)
	var kept *camera.Network
	must(t, c.UpdateNetwork(func(n *camera.Network) error {
		kept = n
		return fillNetwork(n)
	}))
	want := c.Network()
	kept.Hostname = "later"
	kept.DNS.Search[0], kept.NTP.Servers[0] = "later", "later"
	kept.DNS.Servers[0] = netip.MustParseAddr("192.0.2.200")
	kept.Gateways[0] = netip.MustParseAddr("192.0.2.201")
	kept.Interfaces[0].MTU = 1
	kept.Interfaces[0].IPv4.Addresses[0] = netip.MustParsePrefix("192.0.2.202/32")
	kept.Interfaces[0].IPv6.Addresses[0] = netip.MustParsePrefix("fd00::202/128")
	kept.Protocols[0].Enabled = false
	kept.Protocols[0].Ports[0] = 1
	if got := c.Network(); !reflect.DeepEqual(got, want) {
		t.Errorf("Network() = %+v, want %+v", got, want)
	}
}

func TestUpdateNetwork_Hostname(t *testing.T) {
	c := newCamera(t)
	label := strings.Repeat("a", 63)
	longest := strings.Repeat(label+".", 3) + strings.Repeat("a", 61)
	for _, tc := range []struct {
		name string
		ok   bool
	}{
		{"", false},
		{"porch", true},
		{"3com", true},
		{"Porch-2.cams.lan", true},
		{"xn--entre-garage-dhb.lan", true},
		{label, true},
		{longest, true}, // 253 characters
		{label + "a", false},
		{longest + "a", false},
		{"-porch", false},
		{"porch-", false},
		{"porch.-lan", false},
		{"porch-.lan", false},
		{"porch..lan", false},
		{"porch.lan.", false},
		{".lan", false},
		{"the_porch", false},
		{"the porch", false},
		{"porch\n", false},
		{"entrée", false},
		// RFC 1123 section 2.1: a label may be all digits, but a name never has the
		// form of an address, #.#.#.#, valid or not.
		{"12345", true},
		{"cam.2", true},
		{"1.2.3", true},
		{"1.2.3.4.5", true},
		{"1.2.3.4a", true},
		{"a1.2.3.4", true},
		{"192.0.2.256", false},
		{"256.1.1.1", false},
	} {
		for field, set := range map[string]func(*camera.Network){
			"hostname":      func(n *camera.Network) { n.Hostname = tc.name },
			"search domain": func(n *camera.Network) { n.DNS.Search = []string{"lan", tc.name} },
			"NTP server":    func(n *camera.Network) { n.NTP.Servers = []string{"192.0.2.1", tc.name} },
		} {
			t.Run(field+" "+tc.name, func(t *testing.T) {
				before := snapshot(t, c)
				err := c.UpdateNetwork(func(n *camera.Network) error { set(n); return nil })
				if tc.ok {
					must(t, err)
					return
				}
				refused(t, c, before, err, camera.ErrBadHostname, field)
			})
		}
	}

	// A server is an address too, and a hostname is not.
	for _, addr := range []string{"192.0.2.1", "fd00::1"} {
		must(t, c.UpdateNetwork(func(n *camera.Network) error { n.NTP.Servers = []string{addr}; return nil }))
		refused(t, c, snapshot(t, c), c.UpdateNetwork(func(n *camera.Network) error { n.Hostname = addr; return nil }),
			camera.ErrBadHostname)
	}
	for _, server := range []string{"", "fe80::1%eth0", "[fd00::1]", "ntp.lan:123"} {
		before := snapshot(t, c)
		err := c.UpdateNetwork(func(n *camera.Network) error { n.NTP.Servers = []string{server}; return nil })
		refused(t, c, before, err, camera.ErrBadHostname, "NTP server")
	}
}

func TestUpdateNetwork_Refused(t *testing.T) {
	c := newCamera(t)
	before := snapshot(t, c)
	v4, v6 := netip.MustParsePrefix("192.0.2.1/24"), netip.MustParsePrefix("fd00::1/64")
	addr := netip.MustParseAddr("192.0.2.1")
	zoned := netip.MustParseAddr("fe80::1%a zone is any text")
	eth0 := func(change func(*camera.Interface)) func(*camera.Network) {
		return func(n *camera.Network) { change(&n.Interfaces[0]) }
	}
	for _, tc := range []struct {
		name   string
		change func(*camera.Network)
		says   string
	}{
		{"no interface", func(n *camera.Network) { n.Interfaces = nil }, "interface"},
		{"another interface", func(n *camera.Network) { n.Interfaces = slices.Repeat(n.Interfaces, 2) }, "interface"},
		{"the token of the interface", eth0(func(i *camera.Interface) { i.Token = "eth1" }), "interface"},
		{"the name of the interface", eth0(func(i *camera.Interface) { i.Name = "eth1" }), "interface"},
		{"the MAC of the interface", eth0(func(i *camera.Interface) { i.MAC = "02:00:00:00:00:01" }), "interface"},
		{"an IPv6 address for IPv4", eth0(func(i *camera.Interface) {
			i.IPv4.Addresses = []netip.Prefix{v4, v6}
		}), "IPv4"},
		{"an IPv4 address for IPv6", eth0(func(i *camera.Interface) {
			i.IPv6.Addresses = []netip.Prefix{v6, v4}
		}), "IPv6"},
		{"an IPv4 address dressed as IPv6", eth0(func(i *camera.Interface) {
			i.IPv6.Addresses = []netip.Prefix{netip.PrefixFrom(netip.MustParseAddr("::ffff:192.0.2.1"), 120)}
		}), "IPv6"},
		{"no IPv4 address", eth0(func(i *camera.Interface) {
			i.IPv4.Addresses = []netip.Prefix{{}}
		}), "IPv4"},
		{"an IPv4 address of 33 bits", eth0(func(i *camera.Interface) {
			i.IPv4.Addresses = []netip.Prefix{netip.PrefixFrom(addr, 33)}
		}), "IPv4"},
		{"no IPv6 address", eth0(func(i *camera.Interface) {
			i.IPv6.Addresses = []netip.Prefix{{}}
		}), "IPv6"},
		{"an IPv6 address of 129 bits", eth0(func(i *camera.Interface) {
			i.IPv6.Addresses = []netip.Prefix{netip.PrefixFrom(netip.MustParseAddr("fd00::1"), 129)}
		}), "IPv6"},
		{"no word for DHCP", eth0(func(i *camera.Interface) { i.IPv6.DHCP = "" }), "DHCP"},
		{"another word for DHCP", eth0(func(i *camera.Interface) { i.IPv6.DHCP = "auto" }), "DHCP"},

		{"a protocol less", func(n *camera.Network) { n.Protocols = n.Protocols[:1] }, "protocol"},
		{"another protocol", func(n *camera.Network) { n.Protocols[1].Name = "HTTPS" }, "protocol"},
		{"no port", func(n *camera.Network) { n.Protocols[0].Ports = nil }, "port"},
		{"the port 0", func(n *camera.Network) { n.Protocols[0].Ports = []int{80, 0} }, "port"},
		{"the port 65536", func(n *camera.Network) { n.Protocols[1].Ports = []int{65536} }, "port"},

		{"no DNS address", func(n *camera.Network) { n.DNS.Servers = []netip.Addr{addr, {}} }, "DNS"},
		{"a DNS address with a zone", func(n *camera.Network) { n.DNS.Servers = []netip.Addr{zoned} }, "DNS"},
		{"no gateway address", func(n *camera.Network) { n.Gateways = []netip.Addr{addr, {}} }, "gateway"},
		{"a gateway with a zone", func(n *camera.Network) { n.Gateways = []netip.Addr{zoned} }, "gateway"},

		{"9 search domains", func(n *camera.Network) { n.DNS.Search = slices.Repeat([]string{"lan"}, 9) }, "to 8"},
		{"9 DNS servers", func(n *camera.Network) { n.DNS.Servers = slices.Repeat([]netip.Addr{addr}, 9) }, "to 8"},
		{"9 NTP servers", func(n *camera.Network) { n.NTP.Servers = slices.Repeat([]string{"lan"}, 9) }, "to 8"},
		{"9 gateways", func(n *camera.Network) { n.Gateways = slices.Repeat([]netip.Addr{addr}, 9) }, "to 8"},
		{"9 IPv4 addresses", eth0(func(i *camera.Interface) {
			i.IPv4.Addresses = slices.Repeat([]netip.Prefix{v4}, 9)
		}), "to 8"},
		{"9 IPv6 addresses", eth0(func(i *camera.Interface) {
			i.IPv6.Addresses = slices.Repeat([]netip.Prefix{v6}, 9)
		}), "to 8"},
		{"9 ports", func(n *camera.Network) { n.Protocols[0].Ports = slices.Repeat([]int{80}, 9) }, "to 8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := c.UpdateNetwork(func(n *camera.Network) error {
				n.Hostname = "changed"
				tc.change(n)
				return nil
			})
			refused(t, c, before, err, camera.ErrBadSetting, tc.says)
		})
	}

	// The error of the caller comes back as it is.
	mine := fmt.Errorf("the token: %w", camera.ErrNoConfig)
	if err := c.UpdateNetwork(func(n *camera.Network) error { n.Hostname = "changed"; return mine }); err != mine {
		t.Errorf("UpdateNetwork() = %v, want %v itself", err, mine)
	}
	refused(t, c, before, mine, camera.ErrNoConfig)
}

// An MTU out of its bounds has an error of its own: ONVIF Core has a fault for it.
func TestUpdateNetwork_BadMTU(t *testing.T) {
	c := newCamera(t)
	before := snapshot(t, c)
	for _, tc := range []struct {
		mtu  int
		ipv6 bool
		says string
	}{
		{67, false, "68 to 9000"},
		{9001, false, "68 to 9000"},
		{1279, true, "1280 to 9000"},
	} {
		err := c.UpdateNetwork(func(n *camera.Network) error {
			n.Hostname = "changed"
			n.Interfaces[0].MTU, n.Interfaces[0].IPv6.Enabled = tc.mtu, tc.ipv6
			return nil
		})
		refused(t, c, before, err, camera.ErrBadMTU, tc.says)
	}
}

// A panic of the caller, which the HTTP server recovers, does not hold the
// camera for ever.
func TestUpdateNetwork_Panic(t *testing.T) {
	c := newCamera(t)
	before := snapshot(t, c)
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the panic was swallowed")
			}
		}()
		must(t, c.UpdateNetwork(func(n *camera.Network) error { n.Hostname = "changed"; panic("no") }))
	}()
	if got := snapshot(t, c); got != before {
		t.Errorf("the camera changed\nfrom %s\nto   %s", before, got)
	}
}

func TestUpdateNetwork_NTPInUse(t *testing.T) {
	c := newCamera(t)
	servers := func(fromDHCP bool, all ...string) error {
		return c.UpdateNetwork(func(n *camera.Network) error {
			n.NTP = camera.NTP{FromDHCP: fromDHCP, Servers: all}
			return nil
		})
	}
	must(t, servers(false, "ntp.lan"))
	must(t, servers(false)) // the clock does not use it
	must(t, servers(false, "ntp.lan"))
	must(t, c.SetClock(time.Time{}, camera.Clock{NTP: true}))
	refused(t, c, snapshot(t, c), servers(false), camera.ErrNTPInUse)
	must(t, servers(false, "other.lan"))
	must(t, servers(true))
	refused(t, c, snapshot(t, c), servers(false), camera.ErrNTPInUse)
	must(t, c.SetClock(time.Time{}, camera.Clock{}))
	must(t, servers(false))
}
