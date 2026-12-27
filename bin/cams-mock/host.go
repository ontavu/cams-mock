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
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
)

// hostOf gives the address of an interface that everything listens on.
func hostOf(iface string) (string, error) {
	all, err := net.Interfaces()
	if err != nil {
		return "", fmt.Errorf("list the network interfaces: %w", err)
	}
	return hostAmong(all, iface)
}

// hostAmong is hostOf, for these interfaces.
func hostAmong(all []net.Interface, iface string) (string, error) {
	refusal := errors.New("there is no such interface")
	var usable []string
	for _, i := range all {
		host, err := addressOf(i)
		if err == nil {
			usable = append(usable, i.Name)
		}
		if i.Name != iface {
			continue
		}
		if err == nil {
			return host.String(), nil
		}
		refusal = err
	}
	return "", fmt.Errorf("--interface %q: %w: want one that is up and has an address, as: %s",
		iface, refusal, strings.Join(usable, ", "))
}

func addressOf(i net.Interface) (netip.Addr, error) {
	if i.Flags&net.FlagUp == 0 {
		return netip.Addr{}, errors.New("it is down")
	}
	addrs, err := i.Addrs()
	if err != nil {
		return netip.Addr{}, fmt.Errorf("its addresses: %w", err)
	}
	host, ok := firstAddress(addrs)
	if !ok {
		return netip.Addr{}, errors.New("it has no address, but for link-local ones of IPv6")
	}
	return host, nil
}

// firstAddress chooses among the addresses of an interface: the first of IPv4 that is not
// link-local, else the first of IPv4, else the first of IPv6 that is not link-local. One of
// IPv6 that is will not do: it needs a zone, and a URL that a camera gives has none.
func firstAddress(addrs []net.Addr) (first netip.Addr, ok bool) {
	var all []netip.Addr
	for _, a := range addrs {
		if prefix, err := netip.ParsePrefix(a.String()); err == nil { // else it is no address of IP
			all = append(all, prefix.Addr())
		}
	}
	for _, wanted := range []func(netip.Addr) bool{
		func(ip netip.Addr) bool { return ip.Is4() && !ip.IsLinkLocalUnicast() },
		netip.Addr.Is4,
		func(ip netip.Addr) bool { return !ip.IsLinkLocalUnicast() },
	} {
		if i := slices.IndexFunc(all, wanted); i >= 0 {
			return all[i], true
		}
	}
	return netip.Addr{}, false
}
