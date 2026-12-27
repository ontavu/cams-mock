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

package soap

import (
	"context"
	"crypto/rand"
	"net/http"
	"sync"
	"time"

	"github.com/ontavu/cams-go-utils/utils"
)

const (
	// freeBody is how much of a body is read for anybody, in bytes. An honest request
	// has less.
	freeBody = 16 << 10

	maxLargeBodies = 8 // over freeBody, in memory at once
	maxTrees       = 8 // requests that are read into a tree, judged and handled at once

	// writeTimeout is how long an answer may take to be written.
	writeTimeout = 10 * time.Second

	// refusalPeriod is the least time between two lines of the log on the bodies refused.
	refusalPeriod = 10 * time.Second
)

// Limits bounds what the requests of all the cameras of a process hold at once, for one
// of 256 KB can take some megabytes. NewLimits makes one for the process, whose NewHandler
// is called for each camera; the zero value has no place at all, and is of no use.
//
// Two things have eight places each. A body over 16 KB needs one from there on, until a
// tree is made of its bytes: without one free, it is refused at once, 503 with a
// Retry-After. A request whose body is there whole needs one to be read into a tree, judged
// and handled, until its reply is made: without one free, it waits for its turn, for as
// long as its client does. So who sends slowly, sends much or is slow to read keeps
// nobody else out.
//
// The time of the writing is bounded here too, for only here is it known when that begins:
// a client that has not taken its answer ten seconds later is let go. A ResponseWriter that
// is put around that of net/http needs an Unwrap for it, see http.ResponseController.
//
// The rest is for the http.Server to bound: how many connections there are, how long
// a body may take to come, the size of the headers, which net/http keeps until the
// request is answered, and the time of what net/http writes by itself, as to a request that
// is not HTTP. Its WriteTimeout does the last, and cuts no operation that waits: the
// deadline of an answer from here takes its place.
//
// The time holds for HTTP/1, which has to be all that the http.Server speaks, by its
// Protocols: over HTTP/2 a deadline to write that has passed cannot be set again, and an
// operation that has waited for longer than WriteTimeout would have no answer.
type Limits struct {
	bodies, trees chan struct{} // a value for each place that is taken
	refused       tally
}

// NewLimits gives limits with all their places free.
func NewLimits() *Limits {
	return &Limits{bodies: make(chan struct{}, maxLargeBodies), trees: make(chan struct{}, maxTrees)}
}

// NewHandler is as the function of that name, within these limits. It also panics when
// NewLimits has not made them.
func (l *Limits) NewHandler(d Device, noAuth bool, services ...Service) http.Handler {
	if l.bodies == nil {
		panic("soap: these Limits were not made by NewLimits")
	}
	return newHandler(l, d, noAuth, time.Now, rand.Text, services...)
}

// place is one of those of a channel, for one request and its goroutine alone.
type place struct {
	of   chan struct{}
	held bool
}

// take takes a place, and is false when none is free.
func (p *place) take() bool {
	select {
	case p.of <- struct{}{}:
		p.held = true
	default:
	}
	return p.held
}

// wait takes a place as soon as one is free, in the order in which they are asked for: so
// Go serves those who wait on a channel. It is false when ctx ends before.
//
// One that is free is taken whatever ctx is: that of a client who has closed its side, and
// reads the reply, is over, and select takes any of the cases that are ready.
func (p *place) wait(ctx context.Context) bool {
	if p.take() {
		return true
	}
	select {
	case p.of <- struct{}{}:
		p.held = true
	case <-ctx.Done():
	}
	return p.held
}

// giveBack gives the place back if it is held, so that it may be called on the way
// and again at the end.
func (p *place) giveBack() {
	if p.held {
		p.held = false
		<-p.of
	}
}

// tally counts refusals, for a log that nobody can flood: the first is told at once,
// then their number since the last line, with the first that comes after refusalPeriod.
type tally struct {
	mu    sync.Mutex
	count int
	next  time.Time // no line before
}

func (t *tally) add(now time.Time) {
	t.mu.Lock()
	t.count++
	count := t.count
	if now.Before(t.next) {
		t.mu.Unlock()
		return
	}
	t.count, t.next = 0, now.Add(refusalPeriod)
	t.mu.Unlock()
	utils.Logger.Warn().Int("count", count).Msg("large requests refused: there are too many at once")
}
