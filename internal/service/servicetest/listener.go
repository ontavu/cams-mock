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

package servicetest

import (
	"context"
	"fmt"
	"net"
	"sync"
)

// listener is a network of one server, in memory: a connection to it is a net.Pipe.
//
// In a bubble of testing/synctest, time goes on only when all that waits there waits for
// something of the bubble. What is read from a socket comes from outside, and stops the
// clock for as long as a connection is open; what is read from a pipe does not.
//
// The net/http/httptest of Go 1.27 has the like, which that of our go.mod has not.
type listener struct {
	// dialed has no buffer: a connection that is left in one when the server closes
	// would have its client wait for ever.
	dialed chan net.Conn
	closed chan struct{}
	once   sync.Once // closes closed
}

func newListener() *listener {
	return &listener{dialed: make(chan net.Conn), closed: make(chan struct{})}
}

// dial connects to the server, whatever the address, for http.Transport. It has no use for
// the context: a server accepts all the time, until it is closed.
func (l *listener) dial(context.Context, string, string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.dialed <- server:
		return client, nil
	case <-l.closed:
		return nil, fmt.Errorf("the test of this server is over: %w", net.ErrClosed)
	}
}

func (l *listener) Accept() (net.Conn, error) {
	select {
	case c := <-l.dialed:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *listener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *listener) Addr() net.Addr { return address{} }

// address is that of every server, a name that no resolver may know, RFC 2606 section 2.
type address struct{}

func (address) Network() string { return "pipe" }
func (address) String() string  { return "camera.invalid" }
