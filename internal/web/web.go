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
type Limits struct {
	mu      sync.Mutex
	open    int       // connections, of all the servers
	refused int       // since the last line of the log
	next    time.Time // no line before
}

// Server is the HTTP server of a camera.
type Server struct {
	limits   *Limits
	http     *http.Server
	listener net.Listener
	tell     context.CancelFunc // the requests under way that it is over
	running  sync.WaitGroup     // the connections

	open int // connections, under the lock of the limits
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
		ConnState:         s.leaves,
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

// Close ends the server, and waits for all that it has started. The requests under way are
// told by their context, and have drainTime to be answered: the connections that are left
// are then cut. It may be called again, and without Serve.
func (s *Server) Close() {
	s.tell()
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

// bounded is a listener that gives the connections there is a place for, and closes the
// others at once. The errors of Accept that pass are for net/http to wait for.
type bounded struct {
	net.Listener
	server *Server
}

func (b *bounded) Accept() (net.Conn, error) {
	for {
		c, err := b.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if b.server.enters() {
			return c, nil
		}
		b.server.limits.refuse(time.Now())
		if err := c.Close(); err != nil {
			utils.Logger.Debug().Err(err).Msg("web connection refused, and not closed well")
		}
	}
}

// enters takes a place for a connection, and is false when there is none.
func (s *Server) enters() bool {
	l := s.limits
	l.mu.Lock()
	defer l.mu.Unlock()
	if s.open >= MaxConnectionsPerServer || l.open >= MaxConnections {
		return false
	}
	s.open++
	l.open++
	s.running.Add(1)
	return true
}

// leaves gives a place back when net/http has done with its connection, which it says once
// for each: its goroutine is over, or its handler has taken it, and answers for it from
// then on.
func (s *Server) leaves(_ net.Conn, state http.ConnState) {
	if state != http.StateClosed && state != http.StateHijacked {
		return
	}
	l := s.limits
	l.mu.Lock()
	defer l.mu.Unlock()
	s.open--
	l.open--
	s.running.Done()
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
