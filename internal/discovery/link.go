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
	"context"
	"errors"
	"fmt"
	"net"

	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/go-wsd/v2/wsd/transport"
)

// hopLimit keeps what the camera says of itself on its link, which is all that
// discovery is about.
const hopLimit = 1

// errNoAddress is wrapped when an interface has no address to be found at.
const errNoAddress = utils.ConstError("no address")

// Link is the camera's place on one network interface, over IPv4.
type Link struct {
	group     *net.UDPConn // receives what is sent to everybody
	announcer transport.PacketConn
	everybody net.Addr
}

// OpenLink joins the discovery group of an interface.
func OpenLink(itf *net.Interface) (*Link, error) {
	var target *transport.Target
	for _, t := range transport.TargetsFor(itf) {
		if addr, ok := t.GroupAddr().(*net.UDPAddr); ok && addr.IP.To4() != nil {
			target = &t
			break
		}
	}
	if target == nil {
		return nil, fmt.Errorf("discovery on %s: no IPv4 group", itf.Name)
	}
	group, err := target.ListenMulticast(itf)
	if err != nil {
		return nil, fmt.Errorf("discovery on %s: %w", itf.Name, err)
	}
	announcer, err := target.Dial(itf, hopLimit)
	if err != nil {
		return nil, fmt.Errorf("discovery on %s: %w", itf.Name, errors.Join(err, group.Close()))
	}
	return &Link{group: group, announcer: announcer, everybody: target.GroupAddr()}, nil
}

// Close leaves the group.
func (l *Link) Close() error { return errors.Join(l.group.Close(), l.announcer.Close()) }

// Run is the camera's stay on a link: it says Hello, answers until ctx is done,
// and says Bye.
func (r *Responder) Run(ctx context.Context, link *Link) error {
	if !wait(ctx, r.delay) {
		return nil
	}
	if err := link.announce(r.hello); err != nil {
		return fmt.Errorf("hello: %w", err)
	}
	served := r.Serve(ctx, link.group)
	if err := link.announce(r.bye); err != nil {
		return errors.Join(served, fmt.Errorf("bye: %w", err))
	}
	return served
}

func (l *Link) announce(message func() ([]byte, error)) error {
	data, err := message()
	if err != nil {
		return err
	}
	_, err = l.announcer.WriteTo(data, l.everybody)
	return err
}

// AddressOn is the address a camera that listens at host is found at on an
// interface. A host that names no address, or every one, is the interface's
// first; one that names an address has to be the interface's own, or a client
// would be sent to where there is no camera.
func AddressOn(itf *net.Interface, host net.IP) (net.IP, error) {
	addrs, err := itf.Addrs()
	if err != nil {
		return nil, fmt.Errorf("addresses of %s: %w", itf.Name, err)
	}
	return addressAmong(itf.Name, addrs, host)
}

func addressAmong(name string, addrs []net.Addr, host net.IP) (net.IP, error) {
	anywhere := host == nil || host.IsUnspecified()
	for _, addr := range addrs {
		network, ok := addr.(*net.IPNet)
		if !ok || network.IP.To4() == nil {
			continue
		}
		if anywhere || network.IP.Equal(host) {
			return network.IP, nil
		}
	}
	if anywhere {
		return nil, fmt.Errorf("%s has %w: discovery is over IPv4", name, errNoAddress)
	}
	return nil, fmt.Errorf("%s has %w %s: a client that found the camera there could not reach it", name, errNoAddress, host)
}
