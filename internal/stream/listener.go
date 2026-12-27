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
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/ontavu/cams-go-utils/utils"
)

const (
	// maxTunnelRequest bounds the request that opens a tunnel, up to the end of its
	// headers. The library, which reads it again, would take 64 KB.
	maxTunnelRequest = 8 << 10

	// maxWithoutLogin bounds what a connection sends from one request with a right login
	// to the next: the library keeps up to 800 KB of a request that has not ended. A
	// viewer sends under 3 KB before it plays, and has no bound from then on.
	maxWithoutLogin = 16 << 10

	// The pause after an error of Accept, which doubles: that of net/http.
	minAcceptPause = 5 * time.Millisecond
	maxAcceptPause = time.Second
)

// badRequest is the answer to a request of HTTP that opens no tunnel.
const badRequest = "HTTP/1.1 400 Bad Request\r\nConnection: close\r\nContent-Length: 0\r\n\r\n"

// listener gives the library its connections, and keeps them until they are closed. It
// bounds their number, looks at the first request of each, and goes on after an error
// that passes, with which the library would end the server.
type listener struct {
	net.Listener
	s *Server

	closing context.Context // ends the pause of Accept
	close   context.CancelFunc

	mu    sync.Mutex // nothing else is locked, nor waited for, with it held
	given map[*conn]struct{}

	// Of the goroutine that accepts:
	told time.Time // the last line of the log on an error
}

// listen is what the library listens with.
func (s *Server) listen(network, address string) (net.Listener, error) {
	ln, err := s.listenTCP(network, address)
	if err != nil {
		return nil, err
	}
	s.listener = newListener(s, ln)
	return s.listener, nil
}

func newListener(s *Server, ln net.Listener) *listener {
	l := &listener{Listener: ln, s: s, given: map[*conn]struct{}{}}
	l.closing, l.close = context.WithCancel(context.Background())
	return l
}

// Close closes the connections too. The library, which calls it when the server ends,
// would else wait ten seconds for each client who reads nothing of what it is written.
// It closes by itself one that is accepted meanwhile.
func (l *listener) Close() error {
	l.close()
	err := l.Listener.Close()
	l.mu.Lock()
	given := slices.Collect(maps.Keys(l.given))
	l.mu.Unlock()
	for _, c := range given {
		if err := c.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			utils.Logger.Debug().Err(err).Msg("RTSP connection not closed well")
		}
	}
	return err
}

// take keeps a connection, when there is room for it.
func (l *listener) take(c *conn) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.given) >= MaxConnections {
		return false
	}
	l.given[c] = struct{}{}
	return true
}

// of gives the connection that one of the library's reads from, or nil once that is
// closed. For a viewer through HTTP it is the half that sends the requests, whose address
// the library gives. The addresses are compared as pointers, each of one connection: a
// client may be back from the same port before its last connection is closed here.
func (l *listener) of(sc *gortsplib.ServerConn) *conn {
	address := sc.NetConn().RemoteAddr()
	l.mu.Lock()
	defer l.mu.Unlock()
	for c := range l.given {
		if c.RemoteAddr() == address {
			return c
		}
	}
	return nil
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
		given := &conn{Conn: c, l: l}
		if !l.take(given) {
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
		return given, nil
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
// v5.8.0. Nor does it give more than maxWithoutLogin.
type conn struct {
	net.Conn
	l *listener

	sent  atomic.Int64 // bytes, since the last request with a right login
	plays atomic.Bool  // since the first PLAY, and for good: sent has no bound then

	// Of the goroutine that reads:
	seen bool   // the first request has been looked at
	held []byte // what was read of it, that the library has not
}

func (c *conn) Close() error {
	err := c.Conn.Close()
	c.l.mu.Lock()
	defer c.l.mu.Unlock()
	delete(c.l.given, c)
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
	n, err := c.Conn.Read(p)
	if c.sent.Add(int64(n)) > maxWithoutLogin && !c.plays.Load() {
		return 0, errors.New("too much is sent without a login") // for which the library closes it
	}
	return n, err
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
	c.sent.Add(int64(len(c.held)))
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
