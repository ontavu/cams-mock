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

	// maxHanded bounds the connections of the web that wait for the library to take them,
	// which it does in microseconds: one for each viewer there may be, who opens one at a
	// time.
	maxHanded = MaxSessions

	// maxAccepted is the room for those of the port of RTSP that wait for the library: none.
	maxAccepted = 0

	// The pause after an error of Accept, which doubles: that of net/http.
	minAcceptPause = 5 * time.Millisecond
	maxAcceptPause = time.Second
)

// badRequest is the answer to a request of HTTP that opens no tunnel.
const badRequest = "HTTP/1.1 400 Bad Request\r\nConnection: close\r\nContent-Length: 0\r\n\r\n"

// listener gives the library its connections, and keeps them until they are closed: those
// that come to the port of RTSP, and those that the web hands over. It bounds their number,
// looks at the first request of each, and goes on after an error that passes, with which the
// library would end the server.
type listener struct {
	net.Listener
	s *Server

	// closing ends with the error that Accept gives from then on: nothing is taken any more.
	closing context.Context
	close   context.CancelCauseFunc

	// What waits for the library, with its place already, so that Close finds it.
	accepted  chan *conn     // without room: accept waits with one, and the others in the system
	handed    chan *conn     // of the web: what finds it full is closed
	accepting sync.WaitGroup // the goroutine of accept

	mu    sync.Mutex // nothing else is locked, nor waited for, with it held
	given map[*conn]struct{}

	// Of the goroutine of accept:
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
	l := &listener{Listener: ln, s: s, given: map[*conn]struct{}{},
		accepted: make(chan *conn, maxAccepted), handed: make(chan *conn, maxHanded)}
	l.closing, l.close = context.WithCancelCause(context.Background())
	l.accepting.Go(l.accept)
	return l
}

// Close closes the connections too, those that wait for the library included. The library,
// which calls it when the server ends, would else wait ten seconds for each client who reads
// nothing of what it is written. None is taken from then on.
func (l *listener) Close() error {
	l.close(net.ErrClosed)
	err := l.Listener.Close()
	l.accepting.Wait()
	l.mu.Lock()
	given := slices.Collect(maps.Keys(l.given))
	l.mu.Unlock()
	for _, c := range given {
		drop(c)
	}
	return err
}

// drop closes a connection that nobody reads any more. It may be closed already.
func drop(c net.Conn) {
	if err := c.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		utils.Logger.Debug().Err(err).Msg("RTSP connection not closed well")
	}
}

// take makes a connection of a socket and of what was read of it before, whichever port it
// came by, and gives it a place. It closes the socket, and gives nil, when there is none, or
// when the listener is closed.
func (l *listener) take(socket net.Conn, read []byte) *conn {
	c := &conn{Conn: socket, l: l, in: socket}
	if len(read) > 0 {
		c.in = io.MultiReader(bytes.NewReader(read), socket)
	}
	if !l.keep(c) {
		if l.closing.Err() == nil {
			l.s.refuse()
		}
		drop(socket)
		return nil
	}
	if socket, ok := socket.(*net.TCPConn); ok {
		if err := socket.SetWriteBuffer(l.s.writeBuffer); err != nil {
			// The client is gone already, or the system has no such setting: the
			// viewer is served all the same.
			utils.Logger.Debug().Err(err).Msg("RTSP connection without a bound on its write buffer")
		}
	}
	return c
}

// keep gives a connection a place, when there is one. As closing is asked with the lock
// held, one that is kept is there when Close, which ends it before, looks at them all.
func (l *listener) keep(c *conn) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closing.Err() != nil || len(l.given) >= MaxConnections {
		return false
	}
	l.given[c] = struct{}{}
	return true
}

// hand gives the library a connection of the web, and what was read of it. It waits for
// nothing.
func (l *listener) hand(socket net.Conn, read []byte) {
	c := l.take(socket, read)
	if c == nil {
		return
	}
	select {
	case l.handed <- c:
	default:
		l.s.refuse()
		drop(c)
	}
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

// Accept gives the next connection that there is room for, from either side.
func (l *listener) Accept() (net.Conn, error) {
	select {
	case c := <-l.accepted:
		return c, nil
	case c := <-l.handed:
		return c, nil
	case <-l.closing.Done():
		return nil, context.Cause(l.closing)
	}
}

// accept takes what comes to the port of RTSP, until the listener is closed or an error that
// does not pass.
func (l *listener) accept() {
	var pause time.Duration
	for {
		socket, err := l.Listener.Accept()
		if err != nil {
			// As net/http.Server.Serve does: too few file descriptors, or a client that
			// is gone already, is no reason to end.
			var passing net.Error
			if !errors.As(err, &passing) || !passing.Temporary() {
				l.close(err) // which changes nothing once Close has
				return
			}
			pause = min(max(2*pause, minAcceptPause), maxAcceptPause)
			l.tell(err)
			select {
			case <-l.closing.Done():
				return
			case <-time.After(pause):
			}
			continue
		}
		pause = 0
		c := l.take(socket, nil)
		if c == nil {
			continue
		}
		select {
		case l.accepted <- c:
		case <-l.closing.Done():
			return // and Close closes it, for it has a place
		}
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
	l  *listener
	in io.Reader // the connection, after what the web has read of it if it comes from there

	sent  atomic.Int64 // bytes, since the last request with a right login
	plays atomic.Bool  // since the first PLAY, and for good: sent has no bound then
	asked atomic.Bool  // for a login, once: it had sent none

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
	n, err := c.in.Read(p)
	if c.sent.Add(int64(n)) > maxWithoutLogin && !c.plays.Load() {
		return 0, errors.New("too much is sent without a login") // for which the library closes it
	}
	return n, err
}

// look reads enough of the first request to tell whether it may pass, and holds
// what it has read. The library has set the deadline.
func (c *conn) look() error {
	var read bytes.Buffer
	in := io.TeeReader(c.in, &read)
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

// opensTunnel tells whether a request is one of the two that open a tunnel of RTSP through
// HTTP. The rule is that of the library, isHTTPTunnel of gortsplib v5.8.0, which reads the
// request again. ONVIF Streaming section 5.1.1.4 names no header: for the tunnel it refers to
// "RTSP over HTTP" of Apple.
func opensTunnel(req *http.Request) bool {
	const tunnelled = "application/x-rtsp-tunnelled"
	return req.Header.Get("X-Sessioncookie") != "" &&
		(req.Method == http.MethodGet && req.Header.Get("Accept") == tunnelled ||
			req.Method == http.MethodPost && req.Header.Get("Content-Type") == tunnelled)
}
