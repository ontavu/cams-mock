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
		{"IPv6 before a link-local one of IPv4", []string{"169.254.3.4/16", "2001:db8::7/64"}, "2001:db8::7"},
		{"link-local alone", []string{"fe80::1/64", "169.254.3.4/16"}, ""},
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

func TestAddressOf(t *testing.T) {
	lo, err := net.InterfaceByName("lo")
	if err != nil {
		t.Fatal(err)
	}
	lo.Flags &^= net.FlagUp
	if host, err := addressOf(*lo); err == nil || err.Error() != "it is down" {
		t.Errorf("an interface that is down has the address %v, %v", host, err)
	}
	// No interface has this number, and so no address.
	if host, err := addressOf(net.Interface{Index: 1 << 30, Name: "bare", Flags: net.FlagUp}); err == nil {
		t.Errorf("an interface without an address has %v", host)
	} else {
		says(t, err, "no address")
	}
}
