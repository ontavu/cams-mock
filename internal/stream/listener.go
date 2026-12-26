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

package stream

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ontavu/cams-go-utils/utils"
)

const (
	// maxTunnelRequest bounds the request that opens a tunnel, up to the end of its
	// headers. The library, which reads it again, would take 64 KB.
	maxTunnelRequest = 8 << 10

	// The pause after an error of Accept, which doubles: that of net/http.
	minAcceptPause = 5 * time.Millisecond
	maxAcceptPause = time.Second
)

// badRequest is the answer to a request of HTTP that opens no tunnel.
const badRequest = "HTTP/1.1 400 Bad Request\r\nConnection: close\r\nContent-Length: 0\r\n\r\n"

// listener gives the library its connections. It bounds their number, looks at the
// first request of each, and goes on after an error that passes, with which the
// library would end the server.
type listener struct {
	net.Listener
	s *Server

	closing context.Context // ends the pause of Accept
	close   context.CancelFunc

	// Of the goroutine that accepts:
	told time.Time // the last line of the log on an error
}

// listen is what the library listens with.
func (s *Server) listen(network, address string) (net.Listener, error) {
	ln, err := s.listenTCP(network, address)
	if err != nil {
		return nil, err
	}
	return newListener(s, ln), nil
}

func newListener(s *Server, ln net.Listener) *listener {
	l := &listener{Listener: ln, s: s}
	l.closing, l.close = context.WithCancel(context.Background())
	return l
}

func (l *listener) Close() error {
	l.close()
	return l.Listener.Close()
}

// Accept gives the next connection that there is room for.
func (l *listener) Accept() (net.Conn, error) {
	var pause time.Duration
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			// As net/http.Server.Serve does: too few file descriptors, or a client that
			// is gone already, is no reason to end.
			var passing net.Error
			if !errors.As(err, &passing) || !passing.Temporary() {
				return nil, err
			}
			pause = min(max(2*pause, minAcceptPause), maxAcceptPause)
			l.tell(err)
			select {
			case <-l.closing.Done():
				return nil, net.ErrClosed
			case <-time.After(pause):
			}
			continue
		}
		if l.s.connections.Add(1) > MaxConnections {
			l.s.connections.Add(-1)
			l.s.refuse()
			if err := c.Close(); err != nil {
				utils.Logger.Debug().Err(err).Msg("RTSP connection refused, and not closed well")
			}
			continue
		}
		if c, ok := c.(*net.TCPConn); ok {
			if err := c.SetWriteBuffer(l.s.writeBuffer); err != nil {
				// The client is gone already, or the system has no such setting: the
				// viewer is served all the same.
				utils.Logger.Debug().Err(err).Msg("RTSP connection without a bound on its write buffer")
			}
		}
		return &conn{Conn: c, leave: sync.OnceFunc(func() { l.s.connections.Add(-1) })}, nil
	}
}

// tell logs an error of Accept, at most once in each logPeriod.
func (l *listener) tell(err error) {
	if now := time.Now(); now.Sub(l.told) >= logPeriod {
		l.told = now
		utils.Logger.Warn().Err(err).Msg("RTSP connections wait: one could not be accepted")
	}
}

// conn is a connection that holds a place until it is closed, however often that is.
// It gives the library nothing of a first request in HTTP that opens no tunnel: one
// for a WebSocket would end the process, by a panic in a goroutine of gortsplib
// v5.8.0.
type conn struct {
	net.Conn
	leave func() // gives the place back, once

	// Of the goroutine that reads:
	seen bool   // the first request has been looked at
	held []byte // what was read of it, that the library has not
}

func (c *conn) Close() error {
	err := c.Conn.Close()
	c.leave()
	return err
}

func (c *conn) Read(p []byte) (int, error) {
	if !c.seen {
		if err := c.look(); err != nil {
			return 0, errors.Join(err, c.Close())
		}
		c.seen = true
	}
	if c.held != nil {
		n := copy(p, c.held)
		if c.held = c.held[n:]; len(c.held) == 0 {
			c.held = nil
		}
		return n, nil
	}
	return c.Conn.Read(p)
}

// look reads enough of the first request to tell whether it may pass, and holds
// what it has read. The library has set the deadline.
func (c *conn) look() error {
	var read bytes.Buffer
	in := io.TeeReader(c.Conn, &read)
	// The library tells HTTP from RTSP by the same four bytes.
	if _, err := io.ReadFull(in, make([]byte, 4)); err != nil {
		return err
	}
	if start := read.String(); start == "GET " || start == "POST" {
		request := io.LimitReader(io.MultiReader(strings.NewReader(start), in), maxTunnelRequest)
		req, err := http.ReadRequest(bufio.NewReader(request))
		if err == nil && !opensTunnel(req) {
			err = errors.New("it opens no tunnel")
		}
		if err != nil {
			// Nothing was written before, so this waits for nobody.
			_, failed := io.WriteString(c.Conn, badRequest)
			return errors.Join(fmt.Errorf("request of HTTP: %w", err), failed)
		}
	}
	c.held = read.Bytes()
	return nil
}

// opensTunnel tells whether a request is one of the two that open a tunnel of RTSP
// through HTTP, by the rule of the library: ONVIF Streaming section 5.1.1.4.
func opensTunnel(req *http.Request) bool {
	const tunnelled = "application/x-rtsp-tunnelled"
	return req.Header.Get("X-Sessioncookie") != "" &&
		(req.Method == http.MethodGet && req.Header.Get("Accept") == tunnelled ||
			req.Method == http.MethodPost && req.Header.Get("Content-Type") == tunnelled)
}
