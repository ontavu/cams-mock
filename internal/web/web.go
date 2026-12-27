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

// Package web answers HTTP for the cameras, each on a port of its own. It bounds what
// clients that are not trusted can hold: their connections, and the time that they take. It
// does not know what is served.
package web

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/ontavu/cams-go-utils/utils"
)

// The most connections at a time. A client of ONVIF has a few, and a pull of events holds
// one for minutes: a camera has ten subscriptions at most.
const (
	MaxConnections          = 256
	MaxConnectionsPerServer = 32
)

const (
	headerTimeout = 5 * time.Second

	// readTimeout is for a whole request. Eight clients that send a large body slowly keep
	// every other large one out for as long as it lets them, see soap.Limits.
	readTimeout = 10 * time.Second

	// writeTimeout is for what net/http answers by itself, as to a request that is not HTTP.
	// The soap package sets a deadline of its own when it begins to write, which takes the
	// place of this one: an operation may wait for longer.
	writeTimeout = 10 * time.Second

	idleTimeout = time.Minute // between two requests

	// maxHeader bounds the headers of a request, in bytes. net/http, which takes 4 KB more,
	// keeps them until it is answered, and a pull of events waits for minutes.
	maxHeader = 16 << 10

	// drainTime is how long the requests under way have to be answered, once the server is
	// told to end. The whole program has five seconds.
	drainTime = 3 * time.Second

	// refusalPeriod is the least time between two lines of the log on connections refused.
	refusalPeriod = 10 * time.Second
)

// Limits bounds the connections of all the servers of a process. The zero value is ready
// for use.
//
// A connection waits when nothing has been said on it, or nothing since its last answer: a
// client may leave one so for a minute, and take it again and again. When there is no place,
// the one that has waited longest gives its own to who comes. One on which a request has begun
// never does: the times above are what ends it.
//
// What holds, whenever mu is free: a connection that is in waiting is there once, and has a
// place. It leaves when a request begins, and is back, behind the others, when that is
// answered. Its place is given back once: by longest, which takes it from waiting and marks it
// out, or else by leaves. Nothing of net/http is called, and no connection is closed, with mu
// held.
type Limits struct {
	mu      sync.Mutex
	open    int       // the places taken, of all the servers
	waiting []*conn   // of all the servers, who has waited longest first
	refused int       // since the last line of the log
	next    time.Time // no line before
}

// Server is the HTTP server of a camera.
type Server struct {
	limits   *Limits
	http     *http.Server
	listener net.Listener
	tell     context.CancelFunc // the requests under way that it is over
	running  sync.WaitGroup     // the connections, those that are out included until net/http has done

	// Under the lock of the limits:
	open int  // the places taken
	over bool // nobody waits here any more
}

// Listen opens a port for a handler. Until Serve, who connects waits.
func (l *Limits) Listen(address string, handler http.Handler) (*Server, error) {
	ln, err := net.Listen("tcp", address)
	if err != nil {
		return nil, err // which says what it was doing, and names the address
	}
	return l.newServer(ln, handler), nil
}

func (l *Limits) newServer(ln net.Listener, handler http.Handler) *Server {
	requests, tell := context.WithCancel(context.Background())
	s := &Server{limits: l, tell: tell}
	s.listener = &bounded{Listener: ln, server: s}
	// Over HTTP/2 a deadline to write that has passed cannot be set again, and soap sets one
	// for each answer: whoever has waited for ten seconds would get none.
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	s.http = &http.Server{
		Handler:           handler,
		Protocols:         protocols,
		ReadHeaderTimeout: headerTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeader,
		BaseContext:       func(net.Listener) context.Context { return requests },
		ConnState:         s.follows,
		ErrorLog:          log.New(debugLog{}, "", 0),
	}
	return s
}

// Serve answers until Close, and then gives nil, or until it fails: Close is still needed
// then, for the connections there are.
func (s *Server) Serve() error {
	if err := s.http.Serve(s.listener); !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("web server: %w", err)
	}
	return nil
}

// Close ends the server, and waits for all that it has started. The connections that wait are
// closed at once. The requests under way are told by their context, and have drainTime to be
// answered: the connections that are left are then cut. It may be called again, and without
// Serve.
func (s *Server) Close() {
	s.tell()
	// Shutdown would wait for those that have said nothing, as for a request.
	for _, c := range s.ends() {
		c.drop()
	}
	drained, cancel := context.WithTimeout(context.Background(), drainTime)
	defer cancel()
	err := s.http.Shutdown(drained)
	if errors.Is(err, context.DeadlineExceeded) {
		err = s.http.Close()
	}
	// It is closed already when Serve was called.
	if closed := s.listener.Close(); !errors.Is(closed, net.ErrClosed) {
		err = errors.Join(err, closed)
	}
	if err != nil {
		// All is over nonetheless, and nobody could do more about it.
		utils.Logger.Warn().Err(err).Msg("web server not closed well")
	}
	s.running.Wait()
}

// bounded is a listener that gives the connections there is a place for, or for which
// another gives its own, and closes the others at once. The errors of Accept that pass are
// for net/http to wait for.
type bounded struct {
	net.Listener
	server *Server
}

func (b *bounded) Accept() (net.Conn, error) {
	for {
		accepted, err := b.Listener.Accept()
		if err != nil {
			return nil, err
		}
		c := &conn{Conn: accepted, server: b.server}
		out, ok := b.server.enters()
		if out != nil {
			out.drop()
			utils.Logger.Debug().Stringer("address", out.RemoteAddr()).
				Msg("web connection closed: there are too many, and it has waited longest")
		}
		if ok {
			return c, nil
		}
		c.drop()
		b.server.limits.refuse(time.Now())
	}
}

// conn is a connection of a server. For net/http, one is active once the headers of a
// request are all there: that a request has begun is seen here, by its first byte.
type conn struct {
	net.Conn
	server *Server

	// Under the lock of the limits:
	out      bool // it has given its place, and is closed or about to be
	answered bool // it waits for another request, of which nothing has come
}

func (c *conn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n == 0 {
		return 0, err
	}
	out, another := c.server.limits.begins(c)
	if out {
		return 0, net.ErrClosed // too late: the answer would be lost
	}
	if another {
		// net/http leaves it idleTimeout until the fourth byte: whoever stops before that would
		// hold, for as long, a place that nobody can have.
		if err := c.SetReadDeadline(time.Now().Add(headerTimeout)); err != nil {
			return 0, err
		}
	}
	return n, err
}

// CloseWrite is how net/http ends an answer when it closes without reading all of the
// request, if the connection can: the client sees at once that the answer is whole.
func (c *conn) CloseWrite() error {
	if half, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return half.CloseWrite()
	}
	return errors.ErrUnsupported
}

// drop closes a connection that has no place. net/http may have closed it already.
func (c *conn) drop() {
	if err := c.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		utils.Logger.Debug().Err(err).Msg("web connection not closed well")
	}
}

// enters takes a place for a connection. When there is none, the one that has waited longest
// gives its own, and is for the caller to close: where the places of the server are taken,
// one of this server, for that of another would not do. It is false when none waits.
func (s *Server) enters() (out *conn, ok bool) {
	l := s.limits
	l.mu.Lock()
	defer l.mu.Unlock()
	var among *Server // of all
	if s.open >= MaxConnectionsPerServer {
		among = s
	}
	if among != nil || l.open >= MaxConnections {
		if out = l.longest(among); out == nil {
			return nil, false
		}
	}
	s.open++
	l.open++
	s.running.Add(1)
	return out, true
}

// ends has nobody wait at a server any more, and gives those who did, for the caller to
// close.
func (s *Server) ends() (out []*conn) {
	l := s.limits
	l.mu.Lock()
	defer l.mu.Unlock()
	s.over = true
	for c := l.longest(s); c != nil; c = l.longest(s) {
		out = append(out, c)
	}
	return out
}

// longest takes the place of the connection that has waited longest, among those of a server
// or, for nil, of all. It gives nil when none waits. The lock is held.
func (l *Limits) longest(among *Server) *conn {
	i := slices.IndexFunc(l.waiting, func(c *conn) bool { return among == nil || c.server == among })
	if i < 0 {
		return nil
	}
	c := l.waiting[i]
	l.waiting = slices.Delete(l.waiting, i, i+1)
	c.out = true
	c.server.open--
	l.open--
	return c
}

// follows is what net/http calls when the state of a connection changes, on the goroutine
// that serves it or, for a new one, that of Accept. It may hold a lock of the connection
// then, which nobody takes with that of the limits held.
func (s *Server) follows(accepted net.Conn, state http.ConnState) {
	c := accepted.(*conn) // as Accept gives them
	switch state {
	case http.StateNew, http.StateIdle:
		if !s.limits.waits(c, state == http.StateIdle) {
			c.drop()
		}
	case http.StateActive:
		// It is known already, but for a request that was read along with the one before it: the
		// connection has waited in between, all the same. A client that sends requests ahead has
		// to expect that it is closed before they are all answered: RFC 9112 section 9.3.2.
		s.limits.begins(c)
	case http.StateHijacked, http.StateClosed:
		// Once for each: its goroutine is over, or its handler has taken it, and answers for
		// it from then on.
		s.limits.leaves(c)
		s.running.Done()
	}
}

// waits puts a connection behind those that wait. It is false when it may not wait, and is
// to be closed.
func (l *Limits) waits(c *conn, answered bool) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if c.out || c.server.over {
		return false
	}
	c.answered = answered
	l.waiting = append(l.waiting, c)
	return true
}

// begins has a connection wait no more, if it did: something is said on it. It tells whether
// it is out, and whether this is the first of another request.
func (l *Limits) begins(c *conn) (out, another bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	another, c.answered = c.answered, false
	l.waitsNoMore(c)
	return c.out, another
}

// leaves gives back the place of a connection, unless it was taken from it.
func (l *Limits) leaves(c *conn) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.waitsNoMore(c)
	if !c.out {
		c.server.open--
		l.open--
	}
}

// waitsNoMore takes a connection from those that wait, if it is there. The lock is held.
func (l *Limits) waitsNoMore(c *conn) {
	if i := slices.Index(l.waiting, c); i >= 0 {
		l.waiting = slices.Delete(l.waiting, i, i+1)
	}
}

// refuse counts a connection refused, for a log that nobody can flood: the first is told
// at once, then their number, with the first that comes after refusalPeriod.
func (l *Limits) refuse(now time.Time) {
	l.mu.Lock()
	l.refused++
	count := l.refused
	early := now.Before(l.next)
	if !early {
		l.refused, l.next = 0, now.Add(refusalPeriod)
	}
	l.mu.Unlock()
	if !early {
		utils.Logger.Warn().Int("count", count).Msg("web connections refused: there are too many")
	}
}

// debugLog has net/http, which prints a line for whatever a client sends, write to the log
// at debug.
type debugLog struct{}

func (debugLog) Write(line []byte) (int, error) {
	utils.Logger.Debug().Msg(string(bytes.TrimSpace(line)))
	return len(line), nil
}
