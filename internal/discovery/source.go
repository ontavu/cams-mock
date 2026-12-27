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

package discovery

import (
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/ontavu/cams-go-utils/utils"
)

func sourceOf(from net.Addr) netip.AddrPort {
	udp, ok := from.(*net.UDPAddr)
	if !ok {
		return netip.AddrPort{} // it is on no link
	}
	p := udp.AddrPort()
	return netip.AddrPortFrom(p.Addr().Unmap(), p.Port())
}

// link tells who is answered: the hosts on the link of the cameras, and this one.
// The port of discovery is open to every address of the host, so a datagram comes
// from anywhere, with any source written in it. Answered, it would have the cameras
// send a hundred times as much to whoever that is.
type link struct {
	read func() ([]netip.Prefix, error)
	zone string // that of the interface: its name, as package net writes it

	mu       sync.Mutex // for what follows: every reader asks
	networks []netip.Prefix
	since    time.Time
}

func (l *link) has(a netip.Addr) bool {
	// Every interface has the network fe80::/64, so an address of it has a zone, which
	// tells by which interface it is reached: RFC 4007 section 6.
	switch zone := a.Zone(); {
	case zone == "" && a.Is6() && a.IsLinkLocalUnicast(), zone != "" && zone != l.zone:
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if now := time.Now(); l.since.IsZero() || now.Sub(l.since) >= networksTime {
		l.since = now
		networks, err := l.read()
		if err != nil {
			// What was known is better than nothing.
			utils.Logger.Warn().Err(err).Msg("discovery: list the networks of the link")
		} else {
			l.networks = networks
		}
	}
	a = a.WithZone("") // no network contains an address that has one
	return slices.ContainsFunc(l.networks, func(p netip.Prefix) bool { return p.Contains(a) && isHost(p, a) })
}

// isHost tells whether an address of a network is that of one host. The first and
// the last of an IPv4 network reach every host of it, except in the smallest, RFC
// 3021: an answer there would be sent to all.
func isHost(p netip.Prefix, a netip.Addr) bool {
	if !a.Is4() || p.Bits() >= 31 {
		return true
	}
	b := a.As4()
	host := binary.BigEndian.Uint32(b[:]) << p.Bits()
	return host != 0 && host != ^uint32(0)<<p.Bits()
}

// networksOf lists the networks of an interface, and each address of the host as a
// network of its own: what is sent on the loopback interface may come from the
// address of another.
func networksOf(iface *net.Interface) ([]netip.Prefix, error) {
	on, err := iface.Addrs()
	if err != nil {
		return nil, fmt.Errorf("the addresses of %s: %w", iface.Name, err)
	}
	own, err := net.InterfaceAddrs()
	if err != nil {
		return nil, fmt.Errorf("the addresses of this host: %w", err)
	}
	var networks []netip.Prefix
	for i, a := range slices.Concat(on, own) {
		p, err := netip.ParsePrefix(a.String())
		if err != nil {
			return nil, fmt.Errorf("an address of this host: %w", err)
		}
		if i >= len(on) {
			p = netip.PrefixFrom(p.Addr(), p.Addr().BitLen())
		}
		networks = append(networks, p)
	}
	return networks, nil
}

// allowance is what a source may still ask for: refill for each request.
type allowance struct {
	credit time.Duration // at since
	since  time.Time
}

// allowanceOf gives what a source has now, and whether it may have one more request
// answered. It takes nothing from it.
func (s *session) allowanceOf(source netip.Addr, now time.Time) (allowance, bool) {
	// Of a source not known, the zero time is so long ago that it has all its credit.
	a := s.sources[source]
	a.credit = min(a.credit+now.Sub(a.since), burst*refill)
	a.since = now
	return a, a.credit >= refill
}

// charge takes a request from what allowanceOf gave.
func (s *session) charge(source netip.Addr, a allowance) {
	a.credit -= refill
	remember(s.sources, maxSources, source, a, func(a allowance) time.Time { return a.since })
}

// remember sets m[key]. When m has most entries already, the oldest is forgotten.
func remember[K comparable, V any](m map[K]V, most int, key K, value V, at func(V) time.Time) {
	if _, ok := m[key]; !ok && len(m) >= most {
		var oldest K
		var since time.Time
		for k, v := range m {
			if t := at(v); since.IsZero() || t.Before(since) {
				oldest, since = k, t
			}
		}
		delete(m, oldest)
	}
	m[key] = value
}
