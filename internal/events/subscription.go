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

package events

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/ontavu/cams-go-utils/utils"
)

const (
	// A consumer of Push has this long for a call, and loses its subscription after that
	// many that failed in a row.
	deliverTimeout = 5 * time.Second
	maxFailures    = 5

	// wakeUps is room for the one signal it takes: whoever gets it looks at the queue.
	wakeUps = 1

	// lossPeriod is the least time between two lines of the log on the subscriptions that
	// the failures of their consumers have closed.
	lossPeriod = 10 * time.Second
)

// losses are the subscriptions that the failures of their consumers have closed, for a log
// that nobody can flood by subscribing, again and again, a consumer that is not there: the
// first is told at once, then their number, a line for each lossPeriod at most.
type losses struct {
	count                int       // since the last line
	subscription, reason string    // of the last of them
	next                 time.Time // no line before
}

// Subscription is a queue of the events that a client asked for. It ends when it is
// closed, when its life is over unless renewed, or when the camera reboots. The oldest
// event is dropped when there are too many.
//
// It has no goroutine nor timer for its life: it is seen to be over when it is looked for,
// when another needs the room, before any event is given to it, and at each step of the
// loop, which is a minute later at most.
type Subscription struct {
	broker *Broker
	id     string
	filter *Filter
	pushed bool // made by Push

	ctx    context.Context // ends when the subscription is closed
	cancel context.CancelFunc
	wake   chan struct{} // something was put in the queue

	// What follows is guarded by the lock of the broker. The end is compared by its
	// monotonic reading: when the host's date is set, nobody loses a subscription, and
	// nobody keeps one longer.
	expires time.Time // zero for one of Watch
	pulling bool      // a Pull is under way
	queue   []*Event  // at most MaxQueued, the oldest first
	dropped int       // since the log told of it
	logged  time.Time // when it did
}

// ID identifies the subscription, for Broker.Find.
func (s *Subscription) ID() string { return s.id }

// Expires is when the subscription ends unless it is renewed or pulled, by the host's
// clock: camera.At gives what the camera's shows. It is zero for one of Watch.
func (s *Subscription) Expires() time.Time {
	s.broker.mu.Lock()
	defer s.broker.mu.Unlock()
	if s.endless() {
		return s.expires
	}
	// By what is left: the date it was given may be wrong since, as after the host slept.
	now := time.Now()
	return now.Add(s.expires.Sub(now))
}

// Renew has the subscription live for that long from now, be it less than it had, and
// gives the end of it as Expires does. It changes nothing to one of Watch.
func (s *Subscription) Renew(life time.Duration) (time.Time, error) {
	if err := checkLife(life); err != nil {
		return time.Time{}, err
	}
	s.broker.mu.Lock()
	defer s.broker.mu.Unlock()
	now := time.Now()
	if s.isOver(now) {
		return time.Time{}, s.closed()
	}
	if !s.endless() {
		s.expires = now.Add(life)
	}
	return s.expires, nil
}

// Synchronize gives the state of the properties once more, ONVIF Core section 9.5.
func (s *Subscription) Synchronize() {
	s.broker.mu.Lock()
	defer s.broker.mu.Unlock()
	if now := time.Now(); !s.isOver(now) {
		s.synchronize(now)
	}
}

// Close ends the subscription, and with it the Pull that waits on it or the call to its
// consumer, which it does not wait for.
func (s *Subscription) Close() {
	s.broker.mu.Lock()
	defer s.broker.mu.Unlock()
	s.close()
}

// Pull takes the events that wait, up to limit, and at once when there are any. Else it
// waits for some, and gives none when nothing comes within timeout, ONVIF Core section
// 9.1.2. The subscription does not expire meanwhile, and then lives for timeout at
// least, whatever Pull returns (section 9.1.1). When ctx ends first, nothing is taken.
func (s *Subscription) Pull(ctx context.Context, timeout time.Duration, limit int) ([]*Event, error) {
	if timeout < 0 || timeout > MaxPullTimeout {
		return nil, fmt.Errorf("timeout %v %w: want 0 to %v", timeout, ErrOutOfRange, MaxPullTimeout)
	}
	if limit < 1 {
		return nil, fmt.Errorf("limit of %d events %w: want 1 or more", limit, ErrOutOfRange)
	}
	if err := s.beginPull(); err != nil {
		return nil, err
	}
	defer s.endPull(timeout)
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for last := timeout == 0; ; {
		all, err := s.take(ctx, limit)
		if err != nil || len(all) > 0 || last {
			return all, err
		}
		select {
		case <-ctx.Done():
		case <-s.ctx.Done():
		case <-s.wake:
		case <-timer.C:
			last = true // with what came at that very instant
		}
	}
}

func (s *Subscription) beginPull() error {
	s.broker.mu.Lock()
	defer s.broker.mu.Unlock()
	if s.isOver(time.Now()) {
		return s.closed()
	}
	if s.pushed || s.pulling {
		return fmt.Errorf("subscription %s: %w", s.id, ErrBusy)
	}
	s.pulling = true
	return nil
}

func (s *Subscription) endPull(timeout time.Duration) {
	s.broker.mu.Lock()
	defer s.broker.mu.Unlock()
	s.pulling = false
	if least := time.Now().Add(timeout); !s.endless() && s.expires.Before(least) {
		s.expires = least
	}
}

// take gives what waits, up to limit and with no wait. Once ctx has ended nobody is
// there to get it, so it stays.
func (s *Subscription) take(ctx context.Context, limit int) ([]*Event, error) {
	s.broker.mu.Lock()
	defer s.broker.mu.Unlock()
	if s.isOver(time.Now()) {
		return nil, s.closed()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	n := min(limit, len(s.queue))
	if n == 0 {
		return nil, nil
	}
	all := slices.Clone(s.queue[:n])
	s.queue = slices.Delete(s.queue, 0, n)
	return all, nil
}

// push gives the events to a consumer until the subscription is over, or closes it when
// the consumer has failed too often.
func (s *Subscription) push(deliver func(context.Context, []*Event) error) {
	log := utils.Logger.With().Str("camera", s.broker.cam.Name()).Str("subscription", s.id).Logger()
	for failures := 0; ; {
		select {
		case <-s.ctx.Done():
			return
		case <-s.wake:
		}
		all, err := s.take(s.ctx, MaxQueued)
		if err != nil {
			return // it is over, which is no error here
		}
		if len(all) == 0 {
			continue
		}
		ctx, cancel := context.WithTimeout(s.ctx, deliverTimeout)
		err = deliver(ctx, all)
		cancel()
		if err == nil {
			failures = 0
			continue
		}
		if s.ctx.Err() != nil {
			return // it was cut short, and has not failed
		}
		failures++
		text := fmt.Sprintf("%.256s", err) // it may quote an address of any length
		log.Debug().Int("failures", failures).Str("error", text).Msg("events not delivered")
		if failures == maxFailures {
			s.broker.lose(s.id, text)
			s.Close()
			return
		}
	}
}

// lose counts a subscription that is closed for the failures of its consumer, and tells of it.
func (b *Broker) lose(subscription, reason string) {
	b.mu.Lock()
	b.losses.count++
	b.losses.subscription, b.losses.reason = subscription, reason
	b.mu.Unlock()
	b.tellLosses(time.Now())
}

// tellLosses logs the subscriptions lost since the last line, unless it is too soon.
func (b *Broker) tellLosses(now time.Time) {
	b.mu.Lock()
	lost := b.losses
	if lost.count == 0 || now.Before(lost.next) {
		b.mu.Unlock()
		return
	}
	b.losses = losses{next: now.Add(lossPeriod)}
	b.mu.Unlock()
	utils.Logger.Warn().Str("camera", b.cam.Name()).Int("count", lost.count).Str("subscription", lost.subscription).
		Int("failures", maxFailures).Str("error", lost.reason).
		Msg("subscriptions closed: their consumers have failed too many times in a row")
}

// The methods below are called with the lock of the broker held.

// isOver tells whether the subscription is closed, and closes it if its life is over.
func (s *Subscription) isOver(now time.Time) bool {
	if !s.pulling && !s.endless() && !now.Before(s.expires) {
		s.close()
	}
	return s.ctx.Err() != nil
}

// endless tells whether it is one of Watch.
func (s *Subscription) endless() bool { return s.expires.IsZero() }

func (s *Subscription) close() {
	s.cancel()
	s.queue = nil
	delete(s.broker.subscriptions, s.id)
}

func (s *Subscription) closed() error { return fmt.Errorf("subscription %s: %w", s.id, ErrClosed) }

func (s *Subscription) synchronize(now time.Time) {
	stamp := s.broker.stamp(now)
	for i := range s.broker.properties {
		if e := s.broker.properties[i].event(stamp, initialized); s.filter.Match(e) {
			s.put(e)
		}
	}
}

// put adds an event to the queue, in the place of the oldest when it is full.
func (s *Subscription) put(e *Event) {
	if len(s.queue) == MaxQueued {
		s.queue = slices.Delete(s.queue, 0, 1)
		s.dropped++
	}
	s.queue = append(s.queue, e)
	select {
	case s.wake <- struct{}{}:
	default: // it is awake already
	}
}

func checkLife(life time.Duration) error {
	if life <= 0 || life > MaxLife {
		return fmt.Errorf("life of %v %w: want over 0, up to %v", life, ErrOutOfRange, MaxLife)
	}
	return nil
}
