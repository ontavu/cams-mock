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

package main

import (
	"net"
	"net/netip"
	"testing"
)

func TestFirstAddress(t *testing.T) {
	for _, tc := range []struct {
		name  string
		addrs []string
		want  string // "" for none
	}{
		{"one", []string{"192.0.2.7/24"}, "192.0.2.7"},
		{"the first of two", []string{"192.0.2.9/24", "192.0.2.7/24"}, "192.0.2.9"},
		{"IPv4 first", []string{"2001:db8::7/64", "192.0.2.7/24"}, "192.0.2.7"},
		{"IPv6 alone", []string{"fe80::1/64", "2001:db8::7/64", "2001:db8::1/64"}, "2001:db8::7"},
		{"a private one", []string{"fd00::7/8"}, "fd00::7"},
		{"loopback", []string{"127.0.0.1/8", "::1/128"}, "127.0.0.1"},
		{"IPv4 that is not link-local first", []string{"169.254.3.4/16", "192.0.2.7/24"}, "192.0.2.7"},
		{"link-local of IPv4 before IPv6", []string{"2001:db8::7/64", "169.254.3.4/16", "169.254.3.5/16"}, "169.254.3.4"},
		{"link-local alone", []string{"fe80::1/64", "169.254.3.4/16"}, "169.254.3.4"},
		{"link-local of IPv6 alone", []string{"fe80::1/64", "fe80::2/64"}, ""},
		{"none", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var addrs []net.Addr
			for _, a := range tc.addrs {
				ip, network, err := net.ParseCIDR(a)
				if err != nil {
					t.Fatal(err)
				}
				addrs = append(addrs, &net.IPNet{IP: ip, Mask: network.Mask}) // as net.Interface gives them
			}
			got, ok := firstAddress(addrs)
			if want := (netip.Addr{}); tc.want == "" && (ok || got != want) || tc.want != "" && (!ok || got.String() != tc.want) {
				t.Errorf("it is %v, %t, want %q", got, ok, tc.want)
			}
		})
	}
}

func TestHostOf(t *testing.T) {
	if got, err := hostOf("lo"); err != nil || got != "127.0.0.1" {
		t.Errorf("lo is at %q, %v", got, err)
	}
	_, err := hostOf("eth77")
	if err == nil {
		t.Fatal("eth77 has an address")
	}
	says(t, err, `--interface "eth77"`, "no such", "lo")
}

// The error says what is wrong with the interface, and lists those that will do alone.
func TestHostAmong(t *testing.T) {
	lo, err := net.InterfaceByName("lo")
	if err != nil {
		t.Fatal(err)
	}
	down := *lo
	down.Name, down.Flags = "wlan7", lo.Flags&^net.FlagUp
	// No interface has this number, and so no address.
	bare := net.Interface{Index: 1 << 30, Name: "tun7", Flags: net.FlagUp}
	all := []net.Interface{down, *lo, bare}
	for name, want := range map[string]string{
		"wlan7": `--interface "wlan7": it is down: want one that is up and has an address, as: lo`,
		"tun7":  `--interface "tun7": it has no address, but for link-local ones of IPv6: want one that is up and has an address, as: lo`,
		"eth77": `--interface "eth77": there is no such interface: want one that is up and has an address, as: lo`,
	} {
		if host, err := hostAmong(all, name); err == nil || err.Error() != want {
			t.Errorf("%s gives %q, %v, want the error %s", name, host, err, want)
		}
	}
	if host, err := hostAmong(all, "lo"); err != nil || host != "127.0.0.1" {
		t.Errorf("lo is at %q, %v", host, err)
	}
}
