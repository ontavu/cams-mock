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

package web

import (
	"net"
	"net/http"
)

// On is Listen on a listener of a test.
func (l *Limits) On(ln net.Listener, handler http.Handler) *Server { return l.newServer(ln, handler) }

// Address is where a server listens.
func (s *Server) Address() string { return s.listener.Addr().String() }

// Count is how many connections have a place, and how many of them wait.
func (l *Limits) Count() (open, waiting int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.open, len(l.waiting)
}

// Newcomers is how many connections have no place yet, and are not in the queue of a port.
func (l *Limits) Newcomers() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.newcomers)
}

// Looks tells whether the timer was to look again. It does not, from then on.
func (l *Limits) Looks() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.clock != nil && l.clock.Stop()
}

// Protocols is what a server speaks.
func (s *Server) Protocols() *http.Protocols { return s.http.Protocols }
