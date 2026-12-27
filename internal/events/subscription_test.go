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

package events_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/cams-mock/internal/events"
	"github.com/ontavu/cams-mock/internal/uuid"
)

// logged is what the package writes to the log, since TestMain.
var logged lines

type lines struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

// line is one of the log about a subscription.
type line struct {
	Level, Camera, Subscription, Error, Message string
	Dropped, Failures, Count                    int
	Time                                        time.Time
}

// of gives the lines about a subscription, those of a level alone.
func (l *lines) of(t testing.TB, s *events.Subscription, level string) []line {
	t.Helper()
	return l.where(t, func(got line) bool { return got.Subscription == s.ID() && got.Level == level })
}

// forget empties the log, for a test that reads more than the lines of its subscriptions.
func (l *lines) forget() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.text.Reset()
}

// where gives the lines that are wanted.
func (l *lines) where(t testing.TB, wanted func(line) bool) []line {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	var all []line
	for text := range strings.Lines(l.text.String()) {
		var got line
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatalf("log line %q: %v", text, err)
		}
		if wanted(got) {
			all = append(all, got)
		}
	}
	return all
}

func TestMain(m *testing.M) {
	utils.Logger = utils.Logger.Output(&logged)
	os.Exit(m.Run())
}

func TestPull_WhatWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := builtin(t, "steady")
		_, b := serve(t, p)
		sleepUntil(5 * time.Second)
		s := pullPoint(t, b, nil)
		sleepUntil(15 * time.Second)
		synctest.Wait()
		first, err := s.Pull(t.Context(), time.Minute, 3)
		if err != nil {
			t.Fatal(err)
		}
		second, err := s.Pull(t.Context(), time.Minute, 3)
		if err != nil {
			t.Fatal(err)
		}
		want(t, first, "5s MotionAlarm Initialized State=false", "10s MotionAlarm Changed State=true",
			crossed(t, p, 12*time.Second))
		want(t, second, "14s MotionAlarm Changed State=false")
		if since := time.Since(start); since != 15*time.Second {
			t.Errorf("two pulls of what waits returned after %v", since)
		}
	})
}

func TestPull_Waits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, b := serve(t, builtin(t, "steady"))
		sleepUntil(5 * time.Second)
		s := pullPoint(t, b, nil)
		drain(t, s)
		for _, tc := range []struct {
			timeout, returns time.Duration
			want             []string
		}{
			{time.Second, 6 * time.Second, nil}, // at the timeout, and not before
			{0, 6 * time.Second, nil},
			{time.Minute, 10 * time.Second, []string{"10s MotionAlarm Changed State=true"}},
		} {
			got, err := s.Pull(t.Context(), tc.timeout, 10)
			if since := time.Since(start); err != nil || since != tc.returns {
				t.Errorf("Pull() for %v returned after %v with error %v, want %v", tc.timeout, since, err, tc.returns)
			}
			want(t, got, tc.want...)
		}
	})
}

// A client asks for a synchronization point in the middle of a pull.
func TestPull_Synchronize(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, b := serve(t, builtin(t, "quiet"))
		s := pullPoint(t, b, nil)
		drain(t, s)
		time.AfterFunc(3*time.Second, s.Synchronize)
		got, err := s.Pull(t.Context(), time.Minute, 10)
		if err != nil {
			t.Fatal(err)
		}
		want(t, got, "3s MotionAlarm Initialized State=false")
	})
}

func TestPull_Busy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, b := serve(t, builtin(t, "quiet"))
		s, err := b.PullPoint(nil, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		drain(t, s)
		var first sync.WaitGroup
		first.Go(func() {
			if got, err := s.Pull(t.Context(), 10*time.Second, 10); err != nil || got != nil {
				t.Errorf("the first pull gives %v, %v, want nothing", got, err)
			}
			if since := time.Since(start); since != 10*time.Second {
				t.Errorf("the first pull returned after %v, want its 10s", since)
			}
		})
		sleepUntil(time.Second)
		if _, err := s.Pull(t.Context(), 5*time.Minute, 10); !errors.Is(err, events.ErrBusy) {
			t.Errorf("the second pull: %v, want %v", err, events.ErrBusy)
		}
		first.Wait()
		if got := s.Expires(); !got.Equal(start.Add(time.Minute)) {
			t.Errorf("a pull that was refused moved the end to %v", got)
		}
		if _, err := s.Pull(t.Context(), 0, 10); err != nil {
			t.Errorf("a pull after the first: %v", err)
		}
	})
}

// A pull extends the life of its subscription, ONVIF Core section 9.1.1, whatever it
// returns, and never shortens it. There is no end while it waits.
func TestPull_ExtendsLife(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, b := serve(t, builtin(t, "quiet"))
		s, err := b.PullPoint(nil, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		drain(t, s)
		expires := func(after string, since time.Duration) {
			t.Helper()
			if got := s.Expires().Sub(start); got != since {
				t.Errorf("after %s, it expires at %v, want %v", after, got, since)
			}
		}
		expires("a pull of no timeout", 2*time.Second)
		time.AfterFunc(5*time.Second, func() {
			if _, ok := b.Find(s.ID()); !ok {
				t.Error("it expired while a pull waited")
			}
			if _, err := b.PullPoint(nil, time.Minute); err != nil { // which looks for what has expired
				t.Error(err)
			}
		})
		if got, err := s.Pull(t.Context(), 10*time.Second, 1); err != nil || got != nil {
			t.Errorf("Pull() = %v, %v, want nothing", got, err)
		}
		expires("a pull of ten seconds", 20*time.Second)
		if _, err := s.Pull(t.Context(), time.Second, 1); err != nil {
			t.Error(err)
		}
		expires("one of a second", 20*time.Second)
		s.Synchronize()
		if got, err := s.Pull(t.Context(), time.Minute, 1); err != nil || len(got) != 1 {
			t.Errorf("Pull() = %v, %v, want an event", got, err)
		}
		expires("one that returned at once", 71*time.Second)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, err := s.Pull(ctx, 2*time.Minute, 1); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Pull() = %v, want %v", err, context.DeadlineExceeded)
		}
		expires("one whose client left", 132*time.Second)
	})
}

// A client that leaves takes nothing with it.
func TestPull_Cancelled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := builtin(t, "steady")
		_, b := serve(t, p)
		sleepUntil(5 * time.Second)
		s := pullPoint(t, b, nil)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if got, err := s.Pull(ctx, time.Minute, 10); !errors.Is(err, context.Canceled) || got != nil {
			t.Errorf("Pull() = %v, %v, want %v", got, err, context.Canceled)
		}
		want(t, drain(t, s), "5s MotionAlarm Initialized State=false")

		// It leaves at the very instant of an event: that is given once, now or then.
		for i := range 50 {
			beat := time.Duration(i+1) * 10 * time.Second
			ctx, cancel := context.WithCancel(t.Context())
			time.AfterFunc(time.Until(start.Add(beat)), cancel)
			got, err := s.Pull(ctx, time.Minute, 10)
			if err != nil && (!errors.Is(err, context.Canceled) || got != nil) {
				t.Fatalf("Pull() = %v, %v", got, err)
			}
			got = append(got, drain(t, s)...)
			want(t, got, beat.String()+" MotionAlarm Changed State=true")
			sleepUntil(beat + 5*time.Second)
			drain(t, s)
			cancel()
		}
	})
}

func TestSubscription_OutOfRange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, b := serve(t, builtin(t, "quiet"))
		s := pullPoint(t, b, nil)
		for _, life := range []time.Duration{-1, 0, events.MaxLife + 1} {
			if got, err := b.PullPoint(nil, life); !errors.Is(err, events.ErrOutOfRange) || got != nil {
				t.Errorf("PullPoint(%v) = %v, %v, want %v", life, got, err, events.ErrOutOfRange)
			}
			if got, err := b.Push(nil, life, deliverNothing); !errors.Is(err, events.ErrOutOfRange) || got != nil {
				t.Errorf("Push(%v) = %v, %v, want %v", life, got, err, events.ErrOutOfRange)
			}
			if _, err := s.Renew(life); !errors.Is(err, events.ErrOutOfRange) {
				t.Errorf("Renew(%v): %v, want %v", life, err, events.ErrOutOfRange)
			}
		}
		for _, timeout := range []time.Duration{-1, events.MaxPullTimeout + 1} {
			if _, err := s.Pull(t.Context(), timeout, 1); !errors.Is(err, events.ErrOutOfRange) {
				t.Errorf("Pull() for %v: %v, want %v", timeout, err, events.ErrOutOfRange)
			}
		}
		for _, limit := range []int{-1, 0} {
			if _, err := s.Pull(t.Context(), 0, limit); !errors.Is(err, events.ErrOutOfRange) {
				t.Errorf("Pull() of %d: %v, want %v", limit, err, events.ErrOutOfRange)
			}
		}
		if got := s.Expires(); !got.Equal(start.Add(events.MaxLife)) {
			t.Errorf("what was refused moved the end to %v", got)
		}
		// The limits themselves are within, and more messages than there may be is no error,
		// ONVIF Core section 9.1.2.
		for range events.MaxQueued {
			s.Synchronize()
		}
		got, err := s.Pull(t.Context(), events.MaxPullTimeout, 1<<30)
		if err != nil || len(got) != events.MaxQueued {
			t.Errorf("Pull() = %d events, %v, want %d", len(got), err, events.MaxQueued)
		}
		if until, err := s.Renew(events.MaxLife); err != nil || !until.Equal(start.Add(events.MaxLife)) {
			t.Errorf("Renew() = %v, %v", until, err)
		}
	})
}

func TestSubscription_Limit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, b := serve(t, builtin(t, "quiet"))
		b.Watch(nil) // it does not count
		// Their ends are not at a whole minute, when the loop wakes up and would see them.
		life := func(i int) time.Duration { return time.Duration(i+1)*time.Minute + time.Second }
		var all []*events.Subscription
		seen := map[string]bool{}
		for i := range events.MaxSubscriptions {
			var s *events.Subscription
			var err error
			if i%2 == 0 {
				s, err = b.PullPoint(nil, life(i))
			} else {
				s, err = b.Push(nil, life(i), deliverNothing)
			}
			if err != nil {
				t.Fatalf("subscription %d: %v", i+1, err)
			}
			if id, err := uuid.Parse(s.ID()); err != nil || string(id) != s.ID() || seen[s.ID()] {
				t.Errorf("the identifier %q is not a UUID of its own: %v", s.ID(), err)
			}
			seen[s.ID()] = true
			all = append(all, s)
		}
		refused := func(when string) {
			t.Helper()
			if _, err := b.PullPoint(nil, time.Minute); !errors.Is(err, events.ErrTooManySubscriptions) {
				t.Errorf("a pull point %s: %v, want %v", when, err, events.ErrTooManySubscriptions)
			}
			if _, err := b.Push(nil, time.Minute, deliverNothing); !errors.Is(err, events.ErrTooManySubscriptions) {
				t.Errorf("a push %s: %v, want %v", when, err, events.ErrTooManySubscriptions)
			}
		}
		refused("at the limit")
		if len(drain(t, b.Watch(nil))) != 1 {
			t.Error("the metadata stream is refused at the limit")
		}
		sleepUntil(life(0) - 1)
		refused("just before the first expires")
		time.Sleep(1)
		all[0] = pullPoint(t, b, nil)
		refused("in the place of the first")
		all[4].Close()
		all[4].Close() // again, for nothing
		all[4] = pullPoint(t, b, nil)
		refused("in the place of one closed")
		for i, s := range all {
			if got, ok := b.Find(s.ID()); !ok || got != s {
				t.Errorf("subscription %d is not found", i+1)
			}
		}
	})
}

func TestSubscription_Expires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, b := serve(t, builtin(t, "quiet"))
		s, err := b.PullPoint(nil, 10*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if got := s.Expires(); !got.Equal(start.Add(10 * time.Second)) {
			t.Errorf("Expires() = %v", got)
		}
		sleepUntil(5 * time.Second)
		if got, err := s.Renew(20 * time.Second); err != nil || !got.Equal(start.Add(25*time.Second)) || !s.Expires().Equal(got) {
			t.Errorf("Renew() = %v, %v, want 25s after the start", got, err)
		}
		sleepUntil(20 * time.Second)
		if got, err := s.Renew(2 * time.Second); err != nil || !got.Equal(start.Add(22*time.Second)) {
			t.Errorf("Renew() for less = %v, %v, want 22s after the start", got, err)
		}
		sleepUntil(22*time.Second - 1)
		if got, ok := b.Find(s.ID()); !ok || got != s {
			t.Error("it is gone before its time")
		}
		time.Sleep(1)
		if _, ok := b.Find(s.ID()); ok {
			t.Error("it is found after its time")
		}
		if _, err := s.Renew(time.Minute); !errors.Is(err, events.ErrClosed) {
			t.Errorf("Renew(): %v, want %v", err, events.ErrClosed)
		}
		if _, err := s.Pull(t.Context(), time.Minute, 1); !errors.Is(err, events.ErrClosed) {
			t.Errorf("Pull(): %v, want %v", err, events.ErrClosed)
		}
		s.Synchronize()
		if n := s.Queued(); n != 0 {
			t.Errorf("Synchronize() put %d events in the queue of one that is over", n)
		}
		if _, ok := b.Find("nothing"); ok {
			t.Error("an unknown identifier is found")
		}
	})
	// None of the calls needs another to have seen that it is over.
	for name, call := range map[string]func(context.Context, *events.Subscription) error{
		"Renew": func(_ context.Context, s *events.Subscription) error { _, err := s.Renew(time.Minute); return err },
		"Pull":  func(ctx context.Context, s *events.Subscription) error { _, err := s.Pull(ctx, 0, 1); return err },
	} {
		t.Run(name+" alone", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := events.New(newCamera(t, cameraName), builtin(t, "quiet"))
				s, err := b.PullPoint(nil, time.Second)
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Second)
				if err := call(t.Context(), s); !errors.Is(err, events.ErrClosed) {
					t.Errorf("%s(): %v, want %v", name, err, events.ErrClosed)
				}
			})
		})
	}
}

// The subscription of the metadata stream has no end but Close, or a reboot.
func TestWatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, b := serve(t, builtin(t, "quiet"))
		s := b.Watch(nil)
		time.Sleep(3 * events.MaxLife)
		want(t, drain(t, s), "0s MotionAlarm Initialized State=false")
		if _, err := s.Renew(time.Minute); err != nil {
			t.Error(err)
		}
		time.Sleep(events.MaxLife)
		drain(t, s)
		if !s.Expires().IsZero() {
			t.Errorf("Expires() = %v, want none", s.Expires())
		}
		time.AfterFunc(time.Second, s.Close)
		if _, err := s.Pull(t.Context(), time.Minute, 1); !errors.Is(err, events.ErrClosed) {
			t.Errorf("the pull that waits when it is closed: %v, want %v", err, events.ErrClosed)
		}
	})
}

func TestQueue_DropsTheOldest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, b := serve(t, builtin(t, "quiet"))
		s := pullPoint(t, b, nil)
		for range events.MaxQueued - 1 {
			time.Sleep(time.Second)
			s.Synchronize()
		}
		time.Sleep(2 * time.Minute)
		if got := logged.of(t, s, "warn"); len(got) != 0 {
			t.Errorf("logged before anything was dropped: %v", got)
		}
		s.Synchronize() // the 101st
		time.Sleep(2 * time.Minute)
		if got := logged.of(t, s, "warn"); len(got) != 1 || got[0].Dropped != 1 || got[0].Camera != cameraName {
			t.Errorf("logged %+v, want one dropped", got)
		}
		all := drain(t, s)
		if len(all) != events.MaxQueued {
			t.Fatalf("%d events wait, want %d", len(all), events.MaxQueued)
		}
		want(t, all[:2], "1s MotionAlarm Initialized State=false", "2s MotionAlarm Initialized State=false")
	})
}

// However fast events are dropped, the log has a line a minute, and counts them all.
func TestQueue_LogsOnceAMinute(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, b := serve(t, policy(t, "motion 500ms 1s")) // two events a second
		s := pullPoint(t, b, nil)
		sleepUntil(4 * time.Minute)
		synctest.Wait()
		// With the state it first gets, the 101st event comes after fifty seconds.
		var got, want []string
		for _, l := range logged.of(t, s, "warn") {
			got = append(got, fmt.Sprint(l.Time.Sub(start), " ", l.Dropped))
		}
		want = []string{"50s 1", "1m50s 120", "2m50s 120", "3m50s 120"}
		if !slices.Equal(got, want) {
			t.Errorf("logged %q, want %q", got, want)
		}
	})
}

// delivery is a call to a consumer.
type delivery struct {
	at   time.Duration // since start
	all  []*events.Event
	ends time.Time
}

// consumer is one of Push, which does as its answer says.
type consumer struct {
	mu     sync.Mutex
	got    []delivery
	answer func(ctx context.Context, n int) error // of the n-th call, from 0
}

func (c *consumer) deliver(ctx context.Context, all []*events.Event) error {
	ends, _ := ctx.Deadline()
	c.mu.Lock()
	n := len(c.got)
	c.got = append(c.got, delivery{time.Since(start), all, ends})
	c.mu.Unlock()
	if c.answer == nil {
		return nil
	}
	return c.answer(ctx, n)
}

func (c *consumer) calls() []delivery {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.got)
}

func push(t testing.TB, b *events.Broker, life time.Duration, c *consumer) *events.Subscription {
	t.Helper()
	s, err := b.Push(nil, life, c.deliver)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func wantCalls(t testing.TB, got []delivery, at ...time.Duration) {
	t.Helper()
	var when []time.Duration
	for _, d := range got {
		when = append(when, d.at)
	}
	if !slices.Equal(when, at) {
		t.Fatalf("the consumer was called at %v, want %v", when, at)
	}
}

// A consumer that hangs is given five seconds. It then gets all that waited, and nobody
// else has waited for it.
func TestPush_Hangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := builtin(t, "steady")
		_, b := serve(t, p)
		sleepUntil(9 * time.Second)
		hanging := &consumer{answer: func(ctx context.Context, n int) error {
			if n == 1 {
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		}}
		prompt := &consumer{}
		s := push(t, b, events.MaxLife, hanging)
		push(t, b, events.MaxLife, prompt)
		if _, err := s.Pull(t.Context(), 0, 1); !errors.Is(err, events.ErrBusy) {
			t.Errorf("Pull() on a push: %v, want %v", err, events.ErrBusy)
		}
		sleepUntil(19 * time.Second)

		got := hanging.calls()
		wantCalls(t, got, 9*time.Second, 10*time.Second, 15*time.Second)
		want(t, got[0].all, "9s MotionAlarm Initialized State=false")
		want(t, got[1].all, "10s MotionAlarm Changed State=true")
		if ends := got[1].ends.Sub(start); ends != 15*time.Second {
			t.Errorf("the call is given until %v, want 15s", ends)
		}
		want(t, got[2].all, crossed(t, p, 12*time.Second), "14s MotionAlarm Changed State=false")
		wantCalls(t, prompt.calls(), 9*time.Second, 10*time.Second, 12*time.Second, 14*time.Second)
	})
}

// Without a consumer nobody would ever take the events: it is a mistake of the program,
// told at once and whatever else is wrong with the call.
func TestPush_NoConsumer(t *testing.T) {
	b := events.New(newCamera(t, cameraName), builtin(t, "quiet"))
	defer func() {
		if got := fmt.Sprint(recover()); !strings.Contains(got, "deliver") {
			t.Errorf("Push() without a consumer panics with %q, want that deliver is nil", got)
		}
	}()
	s, err := b.Push(nil, 0, nil)
	t.Errorf("Push() without a consumer = %v, %v, want a panic", s, err)
}

func TestPush_FiveFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, b := serve(t, builtin(t, "steady"))
		sleepUntil(9 * time.Second)
		refused := errors.New("refused" + strings.Repeat("!", 10_000))
		failing := &consumer{answer: func(context.Context, int) error { return refused }}
		// Four failures, a success, and so on.
		wavering := &consumer{answer: func(_ context.Context, n int) error {
			if n%5 == 4 {
				return nil
			}
			return refused
		}}
		gone, kept := push(t, b, events.MaxLife, failing), push(t, b, events.MaxLife, wavering)
		sleepUntil(20*time.Second - 1)
		if _, ok := b.Find(gone.ID()); !ok {
			t.Error("four failures closed the subscription")
		}
		sleepUntil(59 * time.Second)
		if _, ok := b.Find(gone.ID()); ok {
			t.Error("five failures did not close the subscription")
		}
		// What failed is not sent again.
		wantCalls(t, failing.calls(), 9*time.Second, 10*time.Second, 12*time.Second, 14*time.Second, 20*time.Second)
		for i, d := range failing.calls() {
			if len(d.all) != 1 {
				t.Errorf("call %d has %d events, want 1", i, len(d.all))
			}
		}
		if _, ok := b.Find(kept.ID()); !ok {
			t.Error("four failures at a time closed the subscription")
		}
		if n := len(wavering.calls()); n != 16 {
			t.Errorf("%d calls, want 16", n)
		}
		got := logged.of(t, gone, "warn")
		if len(got) != 1 || got[0].Failures != 5 || !strings.HasPrefix(got[0].Error, "refused!") || len(got[0].Error) > 500 {
			t.Errorf("logged %+v, want one line with the five failures and the start of the last error", got)
		}
	})
}

// Whoever subscribes a consumer that is not there, again and again, does not fill the log: the
// first subscription that is closed for it is told at once, then the number of the others, once
// in ten seconds at most. Each call that fails is there at debug.
func TestPush_ClosedToldInNumber(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logged.forget()
		_, b := serve(t, builtin(t, "quiet"))
		absent := &consumer{answer: func(context.Context, int) error { return errors.New("refused") }}
		var closed []*events.Subscription
		lose := func(n int) {
			for range n {
				s := push(t, b, events.MaxLife, absent)
				for range 4 { // a call for the state at first, then one for each time it is told again
					synctest.Wait()
					s.Synchronize()
				}
				synctest.Wait()
				if _, ok := b.Find(s.ID()); ok {
					t.Fatal("five failures did not close the subscription")
				}
				closed = append(closed, s)
			}
		}
		sleepUntil(time.Second)
		lose(3)
		sleepUntil(11*time.Second - 1)
		lose(1)
		sleepUntil(11 * time.Second)
		lose(1)
		sleepUntil(12 * time.Second)
		lose(2)
		sleepUntil(5 * time.Minute) // the loop of the broker looks every minute

		var got []string
		for _, l := range logged.where(t, func(l line) bool { return l.Level == "warn" }) {
			last := slices.IndexFunc(closed, func(s *events.Subscription) bool { return s.ID() == l.Subscription })
			got = append(got, fmt.Sprintf("%v: %d, the last is %d: %s %s %d", l.Time.Sub(start), l.Count, last, l.Camera, l.Error, l.Failures))
		}
		want := []string{
			"1s: 1, the last is 0: lab-1 refused 5",
			"11s: 4, the last is 4: lab-1 refused 5", // with the first that comes ten seconds after
			"1m0s: 2, the last is 6: lab-1 refused 5",
		}
		if !slices.Equal(got, want) {
			t.Errorf("logged\n\t%s\nwant\n\t%s", strings.Join(got, "\n\t"), strings.Join(want, "\n\t"))
		}
		if n := len(logged.of(t, closed[0], "debug")); n != 5 {
			t.Errorf("%d calls of the first are told at debug, want 5", n)
		}
	})
}

// The call that is under way ends with the subscription, which is no failure.
func TestPush_Closed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, b := serve(t, builtin(t, "quiet"))
		var ended time.Duration
		c := &consumer{answer: func(ctx context.Context, _ int) error {
			<-ctx.Done()
			ended = time.Since(start)
			return ctx.Err()
		}}
		s := push(t, b, events.MaxLife, c)
		sleepUntil(2 * time.Second)
		s.Close()
		synctest.Wait()
		if ended != 2*time.Second {
			t.Errorf("the call ended at %v, want with the subscription, at 2s", ended)
		}
		sleepUntil(time.Minute)
		wantCalls(t, c.calls(), 0)
		if got := logged.of(t, s, "debug"); len(got) != 0 {
			t.Errorf("logged %+v, want nothing", got)
		}
	})
}

// A push gets nothing after its end, though it did not have to be looked for.
func TestPush_Expires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, b := serve(t, builtin(t, "steady"))
		sleepUntil(9 * time.Second)
		c := &consumer{}
		push(t, b, 4*time.Second, c)
		sleepUntil(time.Minute)
		wantCalls(t, c.calls(), 9*time.Second, 10*time.Second, 12*time.Second)
	})
}
