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

package soap_test

import (
	"bufio"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/soap"
)

const (
	places    = 8     // of each of the two sorts
	smallBody = 16384 // 16 KB, which need none
)

// lab is a camera within limits, for a test in a bubble of synctest: what takes
// time in it sleeps.
type lab struct {
	http.Handler
	limits   *soap.Limits
	camera   *restarting
	in, most atomic.Int32 // the requests that are in the operation Stay
}

// restarting is a camera that goes down when a test says so.
type restarting struct {
	device
	down atomic.Bool
}

func (r *restarting) Down() bool { return r.down.Load() }

func newLab() *lab {
	l := &lab{limits: soap.NewLimits(), camera: &restarting{}}
	free := func(handle func(context.Context, *soap.Request) (any, error)) soap.Operation {
		return soap.Operation{Access: soap.PreAuth, Handle: handle}
	}
	after := func(reply any, err error) soap.Operation { // a second
		return free(func(context.Context, *soap.Request) (any, error) {
			time.Sleep(time.Second)
			return reply, err
		})
	}
	panics := free(func(context.Context, *soap.Request) (any, error) {
		time.Sleep(time.Second)
		panic("no")
	})
	panicsWaiting := panics
	panicsWaiting.Waits = true
	l.Handler = l.limits.NewHandler(l.camera, false, soap.Service{Namespace: ns.Device, Operations: map[string]soap.Operation{
		"Get": operation(soap.PreAuth),
		"Stay": free(func(context.Context, *soap.Request) (any, error) {
			now := l.in.Add(1)
			defer l.in.Add(-1)
			for most := l.most.Load(); now > most && !l.most.CompareAndSwap(most, now); most = l.most.Load() {
			}
			time.Sleep(time.Minute)
			return done{}, nil
		}),
		"Pull": {Access: soap.PreAuth, Waits: true, Handle: func(_ context.Context, r *soap.Request) (any, error) {
			if soap.Text(r.Body, "a") != "" {
				return nil, nil
			}
			time.Sleep(5 * time.Minute)
			return done{}, nil
		}},
		"Follow": free(func(ctx context.Context, _ *soap.Request) (any, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}),
		"Kept":        operation(soap.WriteSystem),
		"Refuse":      after(nil, soap.Invalid("ter:No", "no")),
		"Fail":        after(nil, io.ErrUnexpectedEOF),
		"Nothing":     after(nil, nil),
		"NoDo":        after(soap.Then{Reply: done{}}, nil),
		"ThenNothing": after(soap.Then{Do: func() {}}, nil),
		"ThenPanic":   after(soap.Then{Reply: done{}, Do: func() { panic("no") }}, nil),
		"ThenSleep":   after(soap.Then{Reply: done{}, Do: func() { time.Sleep(time.Minute) }}, nil),
		"Exit": free(func(context.Context, *soap.Request) (any, error) {
			runtime.Goexit()
			return nil, nil
		}),
		"Panic":         panics,
		"PanicsWaiting": panicsWaiting,
	}})
	return l
}

// request is a good request of n bytes, or a few more, for an operation.
func request(operation string, n int) string {
	body := envelope("", "<d:"+operation+"/>")
	return body + strings.Repeat(" ", max(0, n-len(body)))
}

// largest is as much as a request may be: 256 KB, 4096 "<" and as many "=". Most of
// its bytes are white space around its identifier.
func largest(t testing.TB, operation string) string {
	t.Helper()
	const id = "<a:MessageID>m</a:MessageID>"
	bare := envelope(id, "<d:"+operation+"></d:"+operation+">")
	elements, attributes := 4096-strings.Count(bare, "<"), 4096-strings.Count(bare, "=")
	var b strings.Builder
	b.WriteString("<d:" + operation)
	for i := range attributes - elements {
		fmt.Fprintf(&b, " a%d=''", i)
	}
	b.WriteString(">" + strings.Repeat("<x b=''/>c", elements) + "</d:" + operation + ">")
	padding := strings.Repeat(" ", maxBody-len(envelope(id, b.String())))
	body := envelope("<a:MessageID>m"+padding+"</a:MessageID>", b.String())
	if len(body) != maxBody || strings.Count(body, "<") != 4096 || strings.Count(body, "=") != 4096 {
		t.Fatalf("the largest request has %d bytes, %d elements and %d attributes", len(body), strings.Count(body, "<"), strings.Count(body, "="))
	}
	return body
}

// dense has as many elements as a request may have, in what needs no place to be read.
func dense() string {
	bare := envelope("", "<d:Get></d:Get>")
	return envelope("", "<d:Get>"+strings.Repeat("<a/>", (smallBody-len(bare))/4)+"</d:Get>")
}

// slow is a body that comes a kilobyte a second.
type slow struct{ io.Reader }

func (s slow) Read(p []byte) (int, error) {
	time.Sleep(time.Second)
	return s.Reader.Read(p[:min(len(p), 1<<10)])
}

func slowly(r *http.Request) { r.Body = io.NopCloser(slow{r.Body}) }

// unsaid leaves out the length of a body, as a client that sends it in chunks.
func unsaid(r *http.Request) { r.ContentLength = -1 }

// cutAfter is a client that is gone before the end of its body.
func cutAfter(n int64) func(*http.Request) {
	return func(r *http.Request) {
		r.Body = io.NopCloser(io.MultiReader(io.LimitReader(r.Body, n), cutShort{}))
	}
}

// leaving is a client that waits for its reply so long, and no more.
func leaving(t testing.TB, after time.Duration) func(*http.Request) {
	return func(r *http.Request) {
		ctx, cancel := context.WithTimeout(t.Context(), after)
		t.Cleanup(cancel)
		*r = *r.WithContext(ctx)
	}
}

// ask is post, for a client that is patient but not for ever: a place that is never
// given back is then a wrong answer, and not a test that hangs.
func ask(t testing.TB, h http.Handler, body string, change ...func(*http.Request)) *httptest.ResponseRecorder {
	return post(h, body, append([]func(*http.Request){leaving(t, time.Hour)}, change...)...)
}

// together sends n requests at once, and waits until all of them wait for something.
// What it returns waits for their replies.
func together(t testing.TB, n int, send func() *httptest.ResponseRecorder) (replies func() []*httptest.ResponseRecorder) {
	all := make([]*httptest.ResponseRecorder, n)
	var wg sync.WaitGroup
	for i := range all {
		wg.Go(func() { all[i] = send() })
	}
	t.Cleanup(wg.Wait) // a test that fails would leave them in its bubble
	synctest.Wait()
	return func() []*httptest.ResponseRecorder {
		wg.Wait()
		return all
	}
}

// busy fails the test unless w tells the client to come again.
func busy(t testing.TB, w *httptest.ResponseRecorder) {
	t.Helper()
	plain(t, w, http.StatusServiceUnavailable)
	if got := w.Header().Get("Retry-After"); got != "1" {
		t.Errorf("Retry-After is %q", got)
	}
}

// atOnce fails the test unless an honest client has its reply without a wait.
func atOnce(t testing.TB, h http.Handler) {
	t.Helper()
	start := time.Now()
	ok(t, ask(t, h, request("Get", 0)), in(ns.Device, "Done"))
	if waited := time.Since(start); waited != 0 {
		t.Errorf("an honest client waits %v", waited)
	}
}

// intact fails the test unless all the places are free, and are as many as they were.
func (l *lab) intact(t testing.TB) {
	t.Helper()
	l.most.Store(0)
	for _, w := range together(t, places+1, func() *httptest.ResponseRecorder { return ask(t, l, request("Stay", 0)) })() {
		ok(t, w, in(ns.Device, "Done"))
	}
	if most := l.most.Load(); most != places {
		t.Errorf("%d requests were handled at once, want %d", most, places)
	}
	refused := 0
	for _, w := range together(t, places+1, func() *httptest.ResponseRecorder {
		return ask(t, l, request("Get", smallBody+1), slowly)
	})() {
		if w.Code == http.StatusServiceUnavailable {
			busy(t, w)
			refused++
			continue
		}
		ok(t, w, in(ns.Device, "Done"))
	}
	if refused != 1 {
		t.Errorf("of %d large requests at once %d are refused, want 1", places+1, refused)
	}
}

// counted tells how much of a body was read.
type counted struct {
	io.Reader
	read int
}

func (c *counted) Read(p []byte) (int, error) {
	n, err := c.Reader.Read(p)
	c.read += n
	return n, err
}

// The first 16 KB of a body are for anybody. What is more needs a place, and is not
// read without.
func TestLimits_Bodies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLab()
		service := soap.Service{Namespace: ns.Device, Operations: map[string]soap.Operation{"Get": operation(soap.PreAuth)}}
		sameProcess, another := l.limits.NewHandler(&device{}, false, service), soap.NewHandler(&device{}, false, service)
		large := request("Get", smallBody+1)
		senders := together(t, places, func() *httptest.ResponseRecorder { return ask(t, l, request("Get", maxBody), slowly) })
		for _, tc := range []struct {
			name   string
			h      http.Handler
			body   string
			change func(*http.Request)
			read   int // before it is refused for want of a place; -1 for a request that is not
		}{
			{"nothing", l, "", nil, -1},
			{"nothing, its length not said", l, "", unsaid, -1},
			{"small", l, request("Get", 0), slowly, -1},
			{"as large as can be without", l, request("Get", smallBody), nil, -1},
			{"the same, its length not said", l, request("Get", smallBody), unsaid, -1},
			{"one byte more", l, large, nil, 0},
			{"the same, its length not said", l, large, unsaid, smallBody + 1},
			{"the largest", l, request("Get", maxBody), nil, 0},
			{"the same, its length not said", l, request("Get", maxBody), unsaid, smallBody + 1},
			{"too long, its length not said", l, request("Get", maxBody+1), unsaid, smallBody + 1},
			{"of another camera", sameProcess, large, nil, 0},
			{"of another process", another, large, nil, -1},
		} {
			var body *counted
			w := ask(t, tc.h, tc.body, func(r *http.Request) {
				if tc.change != nil {
					tc.change(r)
				}
				body = &counted{Reader: r.Body}
				r.Body = io.NopCloser(body)
			})
			switch {
			case tc.body == "":
				challenged(t, w)
				continue
			case tc.read < 0:
				ok(t, w, in(ns.Device, "Done"))
				continue
			}
			busy(t, w)
			if body.read > tc.read {
				t.Errorf("%s: %d bytes are read, want %d", tc.name, body.read, tc.read)
			}
		}
		// It asks for no place, and is not read, when it says that it is too long.
		body := &counted{Reader: strings.NewReader(request("Get", maxBody+1))}
		plain(t, ask(t, l, "", func(r *http.Request) { r.Body, r.ContentLength = io.NopCloser(body), maxBody+1 }), http.StatusRequestEntityTooLarge)
		if body.read != 0 {
			t.Errorf("%d bytes are read of a body that is too long", body.read)
		}
		for _, w := range senders() {
			ok(t, w, in(ns.Device, "Done"))
		}
		ok(t, ask(t, l, large), in(ns.Device, "Done"))
		l.intact(t)
	})
}

// The buffer of a body is made at its size when that is said: one that grows leaves as much
// again, and more, to be freed.
func TestLimits_Buffer(t *testing.T) {
	h := open("Get", uncalled(t))
	for _, n := range []int{smallBody, maxBody} {
		body := strings.Repeat("<", n) // refused before a tree is made of it
		said, grown := allocated(func() { post(h, body) }), allocated(func() { post(h, body, unsaid) })
		if said+uint64(n) > grown {
			t.Errorf("a body of %d bytes takes %d when its length is said, and %d when not", n, said, grown)
		}
	}
	logged.take()
}

// The place of a body is given back once there is a tree of it: until then it bounds
// what waits for its turn, and after that it is of no use.
func TestLimits_BodiesWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLab()
		large := func() *httptest.ResponseRecorder { return ask(t, l, request("Stay", smallBody+1)) }
		handled := together(t, places, large)
		waiting := together(t, places, large)
		busy(t, large())
		for _, w := range append(handled(), waiting()...) {
			ok(t, w, in(ns.Device, "Done"))
		}
		l.intact(t)
	})
}

// Eight requests of a process are handled at once, and the next wait for their turn.
func TestLimits_Trees(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLab()
		sameProcess := l.limits.NewHandler(&device{}, true, soap.Service{Namespace: ns.Device,
			Operations: map[string]soap.Operation{"Get": operation(soap.PreAuth)}})
		start := time.Now()
		all := together(t, 3*places, func() *httptest.ResponseRecorder { return ask(t, l, request("Stay", 0)) })
		if n := l.in.Load(); n != places {
			t.Errorf("%d are handled at once, want %d", n, places)
		}
		// Not before one of them is done, on another camera either.
		ok(t, ask(t, sameProcess, request("Get", 0)), in(ns.Device, "Done"))
		if waited := time.Since(start); waited < time.Minute {
			t.Errorf("a request waits %v for its turn, with all the places taken for a minute", waited)
		}
		for _, w := range all() {
			ok(t, w, in(ns.Device, "Done"))
		}
		if waited := time.Since(start); waited != 3*time.Minute {
			t.Errorf("%d requests of a minute took %v, want 3 minutes", 3*places, waited)
		}
		l.intact(t)
	})
}

// late is a client that takes a minute to read what it is sent.
type late struct{ http.ResponseWriter }

func (l late) Write(p []byte) (int, error) {
	time.Sleep(time.Minute)
	return l.ResponseWriter.Write(p)
}

// No request holds a place while it waits for its client, be it for a body or to be
// read, nor for what it does after its reply.
func TestLimits_NothingHeld(t *testing.T) {
	const many = 64
	for name, tc := range map[string]struct {
		body   string
		change func(*http.Request)
		after  time.Duration // when there is no more to do than to wait
		writer bool          // the client is late to read
		status int
	}{
		"a small body that comes":       {body: request("Get", smallBody), change: slowly, status: 200},
		"a reply that is read":          {body: request("Get", 0), writer: true, status: 200},
		"a fault":                       {body: request("Other", 0), writer: true, status: 500},
		"a challenge":                   {body: request("Kept", 0), writer: true, status: 401},
		"a challenge without a message": {writer: true, status: 401},
		"a failure":                     {body: request("Nothing", 0), after: time.Minute / 2, writer: true, status: 500},
		"a panic":                       {body: request("Panic", 0), after: time.Minute / 2, writer: true, status: 500},
		"what is done after":            {body: request("ThenSleep", 0), after: time.Minute / 2, status: 200},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := newLab()
				h := http.Handler(l)
				if tc.writer {
					h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { l.ServeHTTP(late{w}, r) })
				}
				all := together(t, many, func() *httptest.ResponseRecorder {
					if tc.change != nil {
						return ask(t, h, tc.body, tc.change)
					}
					return ask(t, h, tc.body)
				})
				time.Sleep(tc.after)
				synctest.Wait()
				atOnce(t, l)
				for _, w := range all() {
					if w.Code != tc.status {
						t.Errorf("status is %d, want %d", w.Code, tc.status)
					}
				}
				l.intact(t)
			})
		})
	}
	// The same for the place of a body, when it is too long.
	synctest.Test(t, func(t *testing.T) {
		l := newLab()
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { l.ServeHTTP(late{w}, r) })
		all := together(t, places, func() *httptest.ResponseRecorder { return ask(t, h, request("Get", maxBody+1), unsaid) })
		ok(t, ask(t, l, request("Get", smallBody+1)), in(ns.Device, "Done"))
		for _, w := range all() {
			plain(t, w, http.StatusRequestEntityTooLarge)
		}
		l.intact(t)
	})
	logged.take()
}

// An operation that waits does it without a place, and its request is not kept
// meanwhile, wherever most of its bytes are.
func TestLimits_Waits(t *testing.T) {
	// full is a request as long as may be, by the white space in it.
	full := func(request func(space string) string) string {
		return request(strings.Repeat(" ", maxBody-len(request(""))))
	}
	shapes := []string{
		largest(t, "Pull"),
		full(func(space string) string { return envelope("<a:To>b"+space+"</a:To>", "<d:Pull/>") }),
		full(func(space string) string { return envelope("", "<d:Pull><b>"+space+"</b></d:Pull>") }),
		full(func(space string) string { return envelope("", "<d:Pull b='"+space+"'/>") }),
		full(func(space string) string {
			return envelope("<w:Security>"+space+"</w:Security>", "<d:Pull>"+strings.Repeat("<b/>", 4000)+"</d:Pull>")
		}),
	}
	synctest.Test(t, func(t *testing.T) {
		l := newLab()
		// Without the stacks, some 10 KB for each call: Go counts among them those that it keeps
		// for each processor.
		inUse := func() uint64 {
			var m runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&m)
			return m.HeapAlloc
		}
		before := inUse()
		var waiting []func() []*httptest.ResponseRecorder
		for _, body := range shapes { // each lets go of the place of its body before the next
			waiting = append(waiting, together(t, places, func() *httptest.ResponseRecorder { return ask(t, l, body) }))
		}
		if after := inUse(); after > before+1<<20 {
			t.Errorf("%d calls that wait hold %d bytes", len(shapes)*places, after-before)
		}
		atOnce(t, l)
		for i, replies := range waiting {
			for _, w := range replies() {
				ok(t, w, in(ns.Device, "Done"))
				if _, relatesTo := addressing(t, w); i == 0 && relatesTo != "m" {
					t.Fatalf("RelatesTo is %q", relatesTo)
				}
			}
		}
		l.intact(t)
	})
}

// The camera may go down while a request waits for its turn: it then answers nobody.
func TestLimits_Down(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLab()
		handled := together(t, places, func() *httptest.ResponseRecorder { return ask(t, l, request("Stay", 0)) })
		waiting := together(t, places, func() *httptest.ResponseRecorder { return ask(t, l, request("Get", smallBody+1)) })
		l.camera.down.Store(true)
		for _, w := range waiting() {
			plain(t, w, http.StatusServiceUnavailable)
		}
		for _, w := range handled() {
			ok(t, w, in(ns.Device, "Done"))
		}
		l.camera.down.Store(false)
		l.intact(t)
	})
}

// Whatever becomes of a request, its places are free after it. Each case takes all of
// them at once.
func TestLimits_WaysOut(t *testing.T) {
	const large = smallBody + 1
	long := func(body string) string { return body + strings.Repeat(" ", large-len(body)) }
	for name, tc := range map[string]struct {
		body   string
		change func(testing.TB) func(*http.Request)
		full   bool // the places of the trees are taken by others
		status int
	}{
		"a reply":                             {body: request("Stay", large), status: 200},
		"a reply that waited for its turn":    {body: request("Get", large), full: true, status: 200},
		"an operation that waits":             {body: request("Pull", large), status: 200},
		"a fault":                             {body: request("Refuse", large), status: 400},
		"a failure":                           {body: request("Fail", large), status: 500},
		"no reply":                            {body: request("Nothing", large), status: 500},
		"a panic":                             {body: request("Panic", large), status: 500},
		"a panic of an operation that waits":  {body: request("PanicsWaiting", large), status: 500},
		"nothing to do after":                 {body: request("NoDo", large), status: 500},
		"no reply, and something to do after": {body: request("ThenNothing", large), status: 500},
		"a panic after the reply":             {body: request("ThenPanic", large), status: 200},
		"something long after the reply":      {body: request("ThenSleep", large), status: 200},
		"not offered":                         {body: request("Other", large), status: 500},
		"no credential":                       {body: request("Kept", large), status: 401},
		"a wrong credential":                  {body: long(envelope(token("u", "p"), "<d:Kept/>")), status: 400},
		"not XML":                             {body: strings.Repeat("a", large), status: 400},
		"too many elements":                   {body: envelope("", strings.Repeat("<a/>", 5000)), status: 400},
		"another envelope":                    {body: long("<a/>"), status: 500},
		"nothing in the envelope":             {body: long(envelope("", "")), status: 400},
		"no message":                          {status: 401},
		"too long":                            {body: request("Get", maxBody+1), status: 413},
		"too long, its length not said": {body: request("Get", maxBody+1), status: 413,
			change: func(testing.TB) func(*http.Request) { return unsaid }},
		"a body that comes slowly": {body: request("Get", large), status: 200,
			change: func(testing.TB) func(*http.Request) { return slowly }},
		"a body cut short": {body: request("Get", 2*large), status: 400,
			change: func(testing.TB) func(*http.Request) { return cutAfter(large) }},
		"a small body cut short": {body: request("Get", 0), status: 400,
			change: func(testing.TB) func(*http.Request) { return cutAfter(10) }},
		"a client that leaves before its turn": {body: request("Get", large), full: true, status: 503,
			change: func(t testing.TB) func(*http.Request) { return leaving(t, time.Second) }},
		"a client that leaves while it is handled": {body: request("Follow", large), status: 500,
			change: func(t testing.TB) func(*http.Request) { return leaving(t, time.Second) }},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := newLab()
				others := func() []*httptest.ResponseRecorder { return nil }
				if tc.full {
					others = together(t, places, func() *httptest.ResponseRecorder { return ask(t, l, request("Stay", 0)) })
				}
				for _, w := range together(t, places, func() *httptest.ResponseRecorder {
					if tc.change != nil {
						return ask(t, l, tc.body, tc.change(t))
					}
					return ask(t, l, tc.body)
				})() {
					if w.Code != tc.status {
						t.Errorf("status is %d, want %d: %s", w.Code, tc.status, w.Body)
					}
				}
				others()
				l.intact(t)
			})
		})
	}
	// Without an answer: the operation ends its goroutine, as testing.T.Fatal does.
	synctest.Test(t, func(t *testing.T) {
		l := newLab()
		together(t, places, func() *httptest.ResponseRecorder { return ask(t, l, request("Exit", large)) })()
		l.intact(t)
	})
	logged.take()
}

// An honest client is answered while others hold all that they can.
func TestLimits_Honest(t *testing.T) {
	const each = 64
	for name, senders := range map[string]int{"slow senders of large bodies": each, "none of them": 0} {
		t.Run(name+", and fast ones of the largest trees", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l, over := newLab(), make(chan struct{})
				slowOnes := together(t, senders, func() *httptest.ResponseRecorder { return ask(t, l, request("Get", maxBody), slowly) })
				time.Sleep(20 * time.Second) // they are past the 16 KB
				atOnce(t, l)
				var wg sync.WaitGroup
				var sent atomic.Int32
				// The slow ones have all the places for the largest, but not for the dense.
				largest, dense := largest(t, "Get"), dense()
				for range each {
					wg.Go(func() {
						for {
							select {
							case <-over:
								return
							default:
								ask(t, l, largest)
								ask(t, l, dense)
								sent.Add(1)
							}
						}
					})
				}
				for sent.Load() < each {
					runtime.Gosched()
				}
				// The time is that of the bubble: it stands still while any of them is at work.
				atOnce(t, l)
				close(over)
				wg.Wait()
				taken := 0
				for _, w := range slowOnes() {
					if w.Code == http.StatusOK {
						taken++
					}
				}
				if taken != min(places, senders) {
					t.Errorf("%d of the slow senders held a place, want %d", taken, min(places, senders))
				}
				l.intact(t)
			})
		})
	}
	logged.take()
}

// The log has the refusals by their number, a line every ten seconds at most.
func TestLimits_Log(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLab()
		senders := together(t, places, func() *httptest.ResponseRecorder { return ask(t, l, request("Get", maxBody), slowly) })
		logged.take()
		for _, step := range []struct {
			after time.Duration
			times int
			count float64 // in the line that is logged, 0 for none
		}{
			{0, 1, 1},
			{0, 1, 0},
			{10*time.Second - 1, 98, 0},
			{1, 1, 100},
			{time.Second, 5, 0},
			{time.Minute, 1, 6},
		} {
			time.Sleep(step.after)
			for range step.times {
				busy(t, ask(t, l, request("Get", smallBody+1)))
			}
			var counts []float64
			for line := range strings.Lines(logged.take()) {
				var entry struct {
					Level string
					Count float64
				}
				if err := json.Unmarshal([]byte(line), &entry); err != nil || entry.Level != "warn" {
					t.Errorf("logged %s", line)
				}
				counts = append(counts, entry.Count)
			}
			if want := fmt.Sprint([]float64{step.count}); step.count == 0 && len(counts) != 0 || step.count != 0 && fmt.Sprint(counts) != want {
				t.Errorf("after %d more, %v later: logged the numbers %v, want %v", step.times, step.after, counts, step.count)
			}
		}
		senders()
	})
}

// pipes is a listener whose connections are in memory, for a server in a bubble of
// synctest.
type pipes chan net.Conn

func (p pipes) Accept() (net.Conn, error) {
	if c, open := <-p; open {
		return c, nil
	}
	return nil, net.ErrClosed
}
func (p pipes) Close() error { close(p); return nil }
func (pipes) Addr() net.Addr { return &net.TCPAddr{} }

// connect serves h, by a server with changes made to it, and gives a function that
// connects to it. A client gives up after an hour.
func connect(t testing.TB, h http.Handler, change ...func(*http.Server)) (dial func() net.Conn) {
	t.Helper()
	listener, over := make(pipes), make(chan error)
	server := &http.Server{Handler: h}
	for _, f := range change {
		f(server)
	}
	go func() { over <- server.Serve(listener) }()
	t.Cleanup(func() {
		if err := server.Close(); err != nil {
			t.Error(err)
		}
		if err := <-over; err != http.ErrServerClosed {
			t.Error(err)
		}
		time.Sleep(time.Minute) // Close does not wait for the goroutines of its connections
	})
	return func() net.Conn {
		here, there := net.Pipe()
		if err := here.SetDeadline(time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := here.Close(); err != nil {
				t.Error(err)
			}
		})
		listener <- there
		return here
	}
}

// head starts a request over a connection.
const head = "POST / HTTP/1.1\r\nHost: a\r\nContent-Type: text/xml\r\n"

// sent is a request as a connection has it.
func sent(body string) string {
	return head + fmt.Sprintf("Content-Length: %d\r\n\r\n", len(body)) + body
}

// Over a connection: the refusal does not wait for the rest of the body, and what
// comes of it later is not taken for another request.
func TestLimits_Refused(t *testing.T) {
	large := request("Get", 100_000)
	for name, tc := range map[string]struct{ first, rest string }{
		"nothing of it sent": {head + "Content-Length: 100000\r\n\r\n", large},
		"a part of it sent":  {head + "Content-Length: 100000\r\n\r\n" + large[:4000], large[4000:]},
		"asked for first":    {head + "Content-Length: 100000\r\nExpect: 100-continue\r\n\r\n", large},
		"its length not said": {head + "Transfer-Encoding: chunked\r\n\r\n" + fmt.Sprintf("%x\r\n", len(large)) + large[:smallBody+1],
			large[smallBody+1:] + "\r\n0\r\n\r\n"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := newLab()
				senders := together(t, places, func() *httptest.ResponseRecorder { return ask(t, l, request("Get", maxBody), slowly) })
				start, client := time.Now(), connect(t, l)()
				send := func(text string) {
					if _, err := io.WriteString(client, text); err != nil && err != io.ErrClosedPipe {
						t.Error(err)
					}
				}
				var wg sync.WaitGroup
				wg.Go(func() { send(tc.first) })
				from := bufio.NewReader(client)
				reply, err := http.ReadResponse(from, nil)
				if err != nil {
					t.Fatal(err)
				}
				if waited := time.Since(start); waited != 0 {
					t.Errorf("the client is told after %v", waited)
				}
				if !reply.Close {
					t.Error("the connection is said to go on")
				}
				busy(t, recorded(t, reply))
				wg.Wait()
				wg.Go(func() { send(tc.rest + head + "Content-Length: 0\r\n\r\n") })
				if more, err := io.ReadAll(from); err != nil || len(more) != 0 {
					t.Errorf("after the refusal comes %q, %v", more, err)
				}
				wg.Wait()
				senders()
				l.intact(t)
			})
		})
	}
	logged.take()
}

// A client that goes away while its request waits leaves its places at once.
func TestLimits_Gone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLab()
		dial := connect(t, l)
		handled := together(t, places, func() *httptest.ResponseRecorder { return ask(t, l, request("Stay", 0)) })
		start := time.Now()
		var clients []net.Conn
		for range places {
			client := dial()
			body := request("Get", smallBody+1)
			if _, err := io.WriteString(client, sent(body)); err != nil {
				t.Fatal(err)
			}
			clients = append(clients, client)
		}
		synctest.Wait()
		large := func() *httptest.ResponseRecorder { return ask(t, l, request("Get", smallBody+1)) }
		busy(t, large())
		for _, client := range clients {
			if err := client.Close(); err != nil {
				t.Fatal(err)
			}
		}
		synctest.Wait()
		ok(t, large(), in(ns.Device, "Done"))
		if waited := time.Since(start); waited > time.Minute {
			t.Errorf("the place of a client that is gone is free after %v", waited)
		}
		handled()
		l.intact(t)
	})
	logged.take()
}

// noticed is a body whose end comes once net/http has seen that the client closed its side.
type noticed struct {
	io.ReadCloser
	r *http.Request
}

func (n noticed) Read(p []byte) (int, error) {
	read, err := n.ReadCloser.Read(p)
	if err == io.EOF {
		<-n.r.Context().Done()
	}
	return read, err
}

// A client may close its side once its request is sent, and read the reply: net/http then
// ends the context of the request. It has a place all the same when one is free.
func TestLimits_HalfClosed(t *testing.T) {
	h := soap.NewHandler(&device{}, false, soap.Service{Namespace: ns.Device, Operations: map[string]soap.Operation{"Get": operation(soap.PreAuth)}})
	over, end := context.WithCancel(t.Context())
	end()
	statuses := map[int]int{}
	for range 1000 {
		statuses[post(h, request("Get", 0), func(r *http.Request) { *r = *r.WithContext(over) }).Code]++
	}
	if statuses[http.StatusOK] != 1000 {
		t.Errorf("a context that is over beforehand: the answers are %v", statuses)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = noticed{r.Body, r}
		h.ServeHTTP(w, r)
	}))
	defer server.Close()
	clear(statuses)
	for range 100 {
		client, err := net.Dial("tcp", server.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(client, sent(request("Get", 0))); err != nil {
			t.Fatal(err)
		}
		if err := client.(*net.TCPConn).CloseWrite(); err != nil {
			t.Fatal(err)
		}
		reply, err := http.ReadResponse(bufio.NewReader(client), nil)
		if err != nil {
			t.Fatal(err)
		}
		statuses[recorded(t, reply).Code]++
		if err := client.Close(); err != nil {
			t.Error(err)
		}
	}
	if statuses[http.StatusOK] != 100 {
		t.Errorf("a side that is closed: the answers are %v", statuses)
	}
	logged.take()
}

// A client that reads nothing of its answer is let go ten seconds after it is made, whatever
// it is and however long that took; and what was to be done after it is done then.
func TestWriting_NeverRead(t *testing.T) {
	long := struct {
		XMLName xml.Name `xml:"tds:Done"`
		Text    string   `xml:",chardata"`
	}{Text: strings.Repeat("a", 100_000)} // more than net/http keeps until the handler is over
	for name, tc := range map[string]struct {
		request string
		reply   any
		then    bool
		after   time.Duration // the operation waits for so long
	}{
		"a reply":                       {request: sent(request("Get", 0)), reply: done{}},
		"a long reply":                  {request: sent(request("Get", 0)), reply: long},
		"what is done after":            {request: sent(request("Get", 0)), reply: done{}, then: true},
		"what is done after a long one": {request: sent(request("Get", 0)), reply: long, then: true},

		// Apart from the others: the gofmt of Go 1.26 and that of 1.27, which the CI both has,
		// do not align them alike with this one beside them.
		"a long reply, and a long wait before it": {request: sent(request("Get", 0)), reply: long, then: true, after: 5 * time.Minute},

		"a failure":      {request: sent(request("Get", 0))},
		"a fault":        {request: sent(request("Other", 0))},
		"a challenge":    {request: sent(request("Kept", 0))},
		"another method": {request: "GET / HTTP/1.1\r\nHost: a\r\n\r\n"},
		"too long":       {request: head + "Content-Length: 300000\r\n\r\n"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				did, over := make(chan time.Duration, 1), make(chan time.Duration, 1)
				h := soap.NewHandler(&device{}, false, soap.Service{Namespace: ns.Device, Operations: map[string]soap.Operation{
					"Kept": operation(soap.WriteSystem),
					"Get": {Access: soap.PreAuth, Waits: true, Handle: func(context.Context, *soap.Request) (any, error) {
						time.Sleep(tc.after)
						if tc.then {
							return soap.Then{Reply: tc.reply, Do: func() { did <- time.Since(start) }}, nil
						}
						return tc.reply, nil
					}},
				}})
				client := connect(t, h, func(s *http.Server) {
					s.ConnState = func(_ net.Conn, state http.ConnState) {
						if state == http.StateClosed {
							over <- time.Since(start)
						}
					}
				})()
				if _, err := io.WriteString(client, tc.request); err != nil {
					t.Fatal(err)
				}
				time.Sleep(tc.after + time.Minute)
				want := tc.after + 10*time.Second
				select {
				case after := <-over:
					// net/http stays for half a second more when it has not read all of the request.
					if after < want || after > want+time.Second/2 {
						t.Errorf("the connection is closed after %v, want %v", after, want)
					}
				default:
					t.Error("the connection is there after a minute")
				}
				select {
				case after := <-did:
					if !tc.then || after != want {
						t.Errorf("what comes after the reply is done after %v, want %v", after, want)
					}
				default:
					if tc.then {
						t.Error("what comes after the reply is not done")
					}
				}
			})
		})
	}
	logged.take()
}

// net/http writes "100 Continue" at the first read of a body, for which its request has a
// place already. A client that does not read it gives the place back when the server's
// ReadTimeout is over.
func TestWriting_ContinueNeverRead(t *testing.T) {
	const readTimeout = 15 * time.Second
	synctest.Test(t, func(t *testing.T) {
		l := newLab()
		dial := connect(t, l, func(s *http.Server) { s.ReadTimeout = readTimeout })
		for range places {
			if _, err := io.WriteString(dial(), head+"Expect: 100-continue\r\nContent-Length: 100000\r\n\r\n"); err != nil {
				t.Fatal(err)
			}
		}
		synctest.Wait()
		busy(t, ask(t, l, request("Get", smallBody+1)))
		time.Sleep(readTimeout)
		l.intact(t)
	})
	// A small body has no place to give back, but its connection is let go as well.
	synctest.Test(t, func(t *testing.T) {
		client := connect(t, newLab(), func(s *http.Server) { s.ReadTimeout = readTimeout })()
		if _, err := io.WriteString(client, head+"Expect: 100-continue\r\nContent-Length: 1000\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(readTimeout + time.Second) // net/http stays for a part of a second more
		if n, err := client.Write([]byte("<")); err != io.ErrClosedPipe {
			t.Errorf("the connection takes %d bytes more, %v", n, err)
		}
	})
	logged.take()
}

// The ten seconds are those of one answer: a connection goes on after them, and neither a
// body, nor an operation, nor what is done after a reply has to be over within them. A
// WriteTimeout of the server, which starts with the request, cuts none of these either.
func TestWriting_Kept(t *testing.T) {
	for _, writeTimeout := range []time.Duration{0, 10 * time.Second} {
		t.Run(fmt.Sprintf("WriteTimeout %v", writeTimeout), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := connect(t, newLab(), func(s *http.Server) { s.WriteTimeout = writeTimeout })()
				from := bufio.NewReader(client)
				var wg sync.WaitGroup
				defer wg.Wait()
				// send writes the parts of a request, with six seconds after each.
				send := func(parts ...string) {
					wg.Go(func() {
						for _, part := range parts {
							if _, err := io.WriteString(client, part); err != nil {
								t.Error(err)
							}
							time.Sleep(6 * time.Second)
						}
					})
				}
				answer := func(what string) *httptest.ResponseRecorder {
					reply, err := http.ReadResponse(from, nil)
					if err != nil {
						t.Fatalf("%s: %v", what, err)
					}
					return recorded(t, reply)
				}
				get := request("Get", 1000)

				send(sent(get))
				ok(t, answer("the first request"), in(ns.Device, "Done"))
				time.Sleep(time.Minute)
				send(head + fmt.Sprintf("Expect: 100-continue\r\nContent-Length: %d\r\n\r\n", len(get)))
				if w := answer("a minute later"); w.Code != http.StatusContinue {
					t.Fatalf("status is %d, want 100", w.Code)
				}
				send(get)
				ok(t, answer("its body"), in(ns.Device, "Done"))
				send(sent(request("ThenSleep", 0)))
				ok(t, answer("a minute of work after the reply"), in(ns.Device, "Done"))
				send(sent(get))
				ok(t, answer("a request sent meanwhile"), in(ns.Device, "Done"))
				send(sent(request("Pull", 0)))
				ok(t, answer("an operation of five minutes"), in(ns.Device, "Done"))
				whole := sent(get)
				send(whole[:500], whole[500:600], whole[600:700], whole[700:])
				ok(t, answer("a slow body"), in(ns.Device, "Done"))

				// What is refused keeps the connection too: a client of HTTP Digest logs in on it.
				send(sent(request("Kept", 1000)))
				challenged(t, answer("no login"))
				send(sent(request("Refuse", 1000)))
				fault(t, answer("a fault"), http.StatusBadRequest, "s:Sender", "ter:InvalidArgVal", "ter:No")
				whole = sent(request("Refuse", 1000))
				send(whole[:500], whole[500:600], whole[600:700], whole[700:])
				fault(t, answer("a fault, after a slow body"), http.StatusBadRequest, "s:Sender", "ter:InvalidArgVal", "ter:No")
				send(sent(get))
				ok(t, answer("the last request"), in(ns.Device, "Done"))
			})
		})
	}
}

// What is refused before its body is read is answered at once. If net/http first read the
// rest, the time that the client has to read the answer would go by.
func TestWriting_NotRead(t *testing.T) {
	for name, tc := range map[string]struct {
		head   string
		down   bool
		status int
	}{
		"another method":        {strings.Replace(head, "POST", "PUT", 1), false, http.StatusMethodNotAllowed},
		"another type":          {strings.Replace(head, "text/xml", "text/html", 1), false, http.StatusUnsupportedMediaType},
		"a camera that is down": {head, true, http.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := newLab()
				l.camera.down.Store(tc.down)
				start, client := time.Now(), connect(t, l)()
				var wg sync.WaitGroup
				defer wg.Wait()
				wg.Go(func() {
					for _, part := range []string{tc.head + "Content-Length: 1000\r\n\r\n", request("Get", 990), strings.Repeat(" ", 10)} {
						if _, err := io.WriteString(client, part); err != nil && err != io.ErrClosedPipe {
							t.Error(err)
						}
						time.Sleep(15 * time.Second)
					}
				})
				reply, err := http.ReadResponse(bufio.NewReader(client), nil)
				if err != nil {
					t.Fatal(err)
				}
				plain(t, recorded(t, reply), tc.status)
				if waited := time.Since(start); waited != 0 {
					t.Errorf("the client is told after %v", waited)
				}
			})
		})
	}
	logged.take()
}
