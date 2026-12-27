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

	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/discovery"
	"github.com/ontavu/cams-mock/internal/service/device"
	"github.com/ontavu/cams-mock/internal/stream"
)

// target is a camera, as discovery sees it.
type target struct{ *camera.Camera }

func (t target) XAddr() string { return t.ServiceURL(device.Path) }

func (t target) ScopeURIs() []string {
	var all []string
	for _, s := range t.Scopes() {
		all = append(all, s.URI)
	}
	return all
}

// announceOn gives the interface that the cameras are announced on, that which they are
// played on, or nil when it has no multicast.
func announceOn(iface *net.Interface) *net.Interface {
	if iface.Flags&net.FlagMulticast == 0 {
		return nil
	}
	return iface
}

// newResponder makes what does the discovery of cameras on an interface, and has them tell
// it what happens to them. So it comes before any of them runs.
func newResponder(iface *net.Interface, sources []stream.Source) *discovery.Responder {
	targets := make([]discovery.Target, len(sources))
	for i, s := range sources {
		targets[i] = target{s.Camera}
	}
	r := discovery.New(iface, targets)
	for i, s := range sources {
		s.Camera.OnChange(func(change camera.Change) {
			switch change.Kind {
			case camera.ScopesChanged, camera.DiscoveryChanged, camera.CameUp:
				// Of a camera that is not discoverable any more, it says nothing.
				r.Hello(targets[i])
			case camera.WentDown:
				r.Bye(targets[i])
			}
		})
	}
	return r
}
