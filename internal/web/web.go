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
	"io"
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

	// patience is how long a connection on which nothing is asked is sure of its place. A slow
	// client needs some of it: to ask on one that it has just opened, or to read an answer.
	patience = 500 * time.Millisecond

	// crowdPeriod is the least time between two lines of the log on who has to wait for a place.
	crowdPeriod = 10 * time.Second
)

// Limits bounds the connections of all the servers of a process. The zero value is ready
// for use.
//
// Nobody is refused. Who finds no place, at its server or in the process, is a newcomer until
// it has one: the loop that accepts waits with it, and those behind it are in the queue of the
// system. The first that came is served first, as soon as there is a place that it can take:
//   - One that is given back. An answer that begins while a newcomer could have its place says
//     that the connection ends with it, and the client does not ask there again.
//   - That of a connection on which nothing was asked for patience, since its last answer or
//     since it came: the one that has waited longest. A client may leave one so for a minute,
//     and those that it has left at other cameras would else keep it out. It is not told: then,
//     and only then, the request that it sends as the place is given may be lost.
//
// No other connection gives its place. One on which a request has begun is ended by the times
// above, but for a request that its handler answers when it wants, as a pull of events.
//
// What holds, whenever mu is free:
//   - No newcomer could have a place. As long as there is one, the clock is set for when the
//     next connection will have waited for patience. So whatever changes this calls settle
//     before it frees mu: comes, waits, leaves, ends, and looks for the clock. Not begins: it
//     takes a connection from waiting, and the clock looks once for nothing.
//   - A connection is in waiting once at most, and has a place then. It leaves when a request
//     begins, and is back, behind the others, when that is answered: they are in the order of
//     until. Its place is given back once: by longest, which marks it out, or else by leaves.
//
// Nothing of net/http is called, and no connection is closed, with mu held.
type Limits struct {
	mu        sync.Mutex
	open      int         // the places taken, of all the servers
	waiting   []*conn     // of all the servers, who has waited longest first
	newcomers []*newcomer // one for a server at most, who came first first
	clock     *time.Timer // calls looks, as long as there are newcomers
	crowd     int         // newcomers that had to wait, since the last line of the log
	next      time.Time   // no line before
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
	over bool // nobody waits here any more, nor has a place given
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
		Handler:           s.warning(handler),
		Protocols:         protocols,
		ReadHeaderTimeout: headerTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeader,
		BaseContext:       func(net.Listener) context.Context { return requests },
		ConnState:         s.follows,
		ErrorLog:          log.New(debugLog{}, "", 0),

		// net/http would answer OPTIONS * itself, past warning: who asks nothing else, again and
		// again, would keep its places for ever.
		DisableGeneralOptionsHandler: true,
	}
	return s
}

// warning has the answers of a handler say that their connection ends with them, when a
// newcomer could have its place.
func (s *Server) warning(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a := answer{w, s}
		handler.ServeHTTP(a, r)
		a.warns() // for a handler that writes nothing: net/http answers then
	})
}

// answer is a ResponseWriter that looks for a newcomer when the answer begins, and not before:
// a request may wait for minutes, and one come meanwhile. What else that of net/http can do, as
// Flush and Hijack, a handler asks of http.ResponseController.
type answer struct {
	http.ResponseWriter
	server *Server
}

// Unwrap is for http.ResponseController.
func (a answer) Unwrap() http.ResponseWriter { return a.ResponseWriter }

func (a answer) WriteHeader(status int) {
	if status >= http.StatusOK { // or it is not the answer yet
		a.warns()
	}
	a.ResponseWriter.WriteHeader(status)
}

func (a answer) Write(p []byte) (int, error) {
	a.warns()
	return a.ResponseWriter.Write(p)
}

// warns sets the header by which net/http, and the client, end the connection after the answer,
// RFC 9112 section 9.6. Once the headers are written it changes nothing. A client that has sent
// more meanwhile may find the connection reset, and lose the end of an answer of 100 KB or
// more: none is as large here.
func (a answer) warns() {
	if a.server.limits.wants(a.server) {
		a.Header().Set("Connection", "close")
	}
}

// Serve answers until Close, and then gives nil, or until it fails: Close is still needed
// then, for the connections there are.
func (s *Server) Serve() error {
	if err := s.http.Serve(s.listener); !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("web server: %w", err)
	}
	return nil
}

// Close ends the server, and waits for all that it has started. The connections that wait, or
// that have no place yet, are closed at once. The requests under way are told by their
// context, and have drainTime to be answered: the connections that are left are then cut. It
// may be called again, and without Serve.
func (s *Server) Close() {
	// Before the requests are told: a place that one leaves would go to a newcomer.
	waited := s.ends()
	s.tell()
	// Shutdown would wait for those that have said nothing, as for a request.
	for _, c := range waited {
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

// bounded is a listener that gives connections once they have a place. The errors of Accept
// that pass are for net/http to wait for.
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
		out, ok := c.enters()
		if out != nil {
			out.drop()
			utils.Logger.Debug().Stringer("address", out.RemoteAddr()).
				Msg("web connection closed: there are too many, and nothing is asked on it")
		}
		if ok {
			return c, nil
		}
		c.drop() // the server is over, and its listener closed, or about to be
	}
}

// newcomer is a connection that has no place yet.
type newcomer struct {
	conn    *conn
	settled chan struct{} // closed once it has a place, or never will: its server is over

	// Once it is settled:
	placed bool
	out    *conn // who gave its place, if any
}

// conn is a connection of a server. For net/http, one is active once the headers of a
// request are all there: that a request has begun is seen here, by its first byte.
type conn struct {
	net.Conn
	server *Server

	// Under the lock of the limits:
	until    time.Time // when it waits: it is sure of its place until then
	out      bool      // it has given its place, and is closed or about to be
	answered bool      // it waits for another request, of which nothing has come
}

func (c *conn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n == 0 {
		return 0, err
	}
	out, another := c.server.limits.begins(c)
	if out {
		// Too late: the answer would be lost. To another error net/http would answer 400.
		return 0, io.EOF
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

// NetConn is the connection below, as that of crypto/tls.Conn, for a handler that takes this
// one from net/http.
func (c *conn) NetConn() net.Conn { return c.Conn }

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

// enters waits until a connection has a place, on the loop that accepts. It gives the one
// that gave its own, if any, for the caller to close. It is false when the server is over.
func (c *conn) enters() (out *conn, ok bool) {
	l := c.server.limits
	n := &newcomer{conn: c, settled: make(chan struct{})}
	if !l.comes(n) {
		l.tell(time.Now())
		<-n.settled
	}
	return n.out, n.placed
}

// comes puts a newcomer behind the others. It tells whether it is settled at once.
func (l *Limits) comes(n *newcomer) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.newcomers = append(l.newcomers, n)
	l.settle()
	return n.placed || n.conn.server.over
}

// looks is what the clock calls: a connection has waited for patience.
func (l *Limits) looks() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.settle()
}

// settle lets go of the newcomers that have a place now, or never will, and sets the clock for
// the others. The lock is held.
func (l *Limits) settle() {
	// Once for all: a connection whose time comes between two looks at it would be too early for
	// place and too late for the clock, and who waits be forgotten.
	now := time.Now()
	left := l.newcomers[:0]
	for _, n := range l.newcomers {
		if n.placed = l.place(n, now); n.placed || n.conn.server.over {
			close(n.settled)
		} else {
			left = append(left, n)
		}
	}
	clear(l.newcomers[len(left):])
	l.newcomers = left
	if l.clock != nil {
		l.clock.Stop()
	}
	next := slices.IndexFunc(l.waiting, func(c *conn) bool { return now.Before(c.until) })
	if next >= 0 && len(left) > 0 {
		l.clock = time.AfterFunc(l.waiting[next].until.Sub(now), l.looks)
	}
}

// place gives a place to a newcomer, if it can have one: when none is free, that of who has
// waited longest, for patience at least. Where the places of its server are taken, this has to
// be one of them: that of another server would not do. The lock is held.
func (l *Limits) place(n *newcomer, now time.Time) bool {
	s := n.conn.server
	if s.over {
		return false
	}
	full := s.open >= MaxConnectionsPerServer
	if full || l.open >= MaxConnections {
		n.out = l.longest(func(c *conn) bool { return (!full || c.server == s) && !now.Before(c.until) })
		if n.out == nil {
			return false
		}
	}
	s.open++
	l.open++
	s.running.Add(1)
	return true
}

// wants tells whether a newcomer could have the place of a connection of a server, if it was
// given back.
func (l *Limits) wants(s *Server) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.ContainsFunc(l.newcomers, func(n *newcomer) bool {
		return n.conn.server == s || n.conn.server.open < MaxConnectionsPerServer
	})
}

// ends has nobody wait at a server any more, nor for a place there. It gives the connections
// that waited, for the caller to close.
func (s *Server) ends() (out []*conn) {
	l := s.limits
	l.mu.Lock()
	defer l.mu.Unlock()
	s.over = true
	here := func(c *conn) bool { return c.server == s }
	for c := l.longest(here); c != nil; c = l.longest(here) {
		out = append(out, c)
	}
	l.settle()
	return out
}

// longest takes the place of the connection that has waited longest, among those that will
// do. It gives nil when none waits. The lock is held.
func (l *Limits) longest(will func(*conn) bool) *conn {
	i := slices.IndexFunc(l.waiting, will)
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
	c.answered, c.until = answered, time.Now().Add(patience)
	l.waiting = append(l.waiting, c)
	l.settle()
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
		l.settle()
	}
}

// waitsNoMore takes a connection from those that wait, if it is there. The lock is held.
func (l *Limits) waitsNoMore(c *conn) {
	if i := slices.Index(l.waiting, c); i >= 0 {
		l.waiting = slices.Delete(l.waiting, i, i+1)
	}
}

// tell counts a newcomer that has to wait, for a log that nobody can flood: the first is told
// at once, then their number, with the first that comes after crowdPeriod.
func (l *Limits) tell(now time.Time) {
	l.mu.Lock()
	l.crowd++
	count := l.crowd
	early := now.Before(l.next)
	if !early {
		l.crowd, l.next = 0, now.Add(crowdPeriod)
	}
	l.mu.Unlock()
	if !early {
		utils.Logger.Warn().Int("count", count).Msg("web connections have to wait for a place: there are too many")
	}
}

// debugLog has net/http, which prints a line for whatever a client sends, write to the log
// at debug.
type debugLog struct{}

func (debugLog) Write(line []byte) (int, error) {
	utils.Logger.Debug().Msg(string(bytes.TrimSpace(line)))
	return len(line), nil
}
