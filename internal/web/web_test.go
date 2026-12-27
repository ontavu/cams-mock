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

package web_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/soap"
	"github.com/ontavu/cams-mock/internal/web"
)

// logged is the log of the package under test, a line of JSON for each entry.
var logged lines

func TestMain(m *testing.M) {
	utils.Logger = utils.Logger.Output(&logged)
	os.Exit(m.Run())
}

type lines struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

// line is an entry of the log.
type line struct {
	Level, Message string
	Count          int
}

// take empties the log, and gives what was there.
func (l *lines) take(t testing.TB) (all []line) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	for text := range strings.Lines(l.text.String()) {
		var entry line
		if err := json.Unmarshal([]byte(text), &entry); err != nil {
			t.Fatalf("log line %q: %v", text, err)
		}
		all = append(all, entry)
	}
	l.text.Reset()
	return all
}

// pipes is a listener whose connections are in memory, for a bubble of synctest. Who connects
// is in its queue until Accept, as in that of the system.
type pipes struct {
	arriving chan net.Conn
	broken   chan error // what Accept fails with
	closed   chan struct{}
	once     sync.Once
}

func newPipes() *pipes {
	return &pipes{arriving: make(chan net.Conn, 512), broken: make(chan error), closed: make(chan struct{})}
}

func (p *pipes) Accept() (net.Conn, error) {
	select {
	case c := <-p.arriving:
		return c, nil
	case err := <-p.broken:
		return nil, err
	case <-p.closed:
		return nil, net.ErrClosed
	}
}

func (p *pipes) Close() error {
	err := net.ErrClosed
	p.once.Do(func() {
		close(p.closed)
		err = nil
		for {
			select {
			case c := <-p.arriving:
				err = errors.Join(err, c.Close())
			default:
				return
			}
		}
	})
	return err
}

func (p *pipes) Addr() net.Addr { return &net.TCPAddr{} }

// dial connects a client, who gives up after an hour.
func (p *pipes) dial(t testing.TB) net.Conn {
	t.Helper()
	here, there := net.Pipe()
	if err := here.SetDeadline(time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := here.Close(); err != nil {
			t.Error(err)
		}
	})
	p.arriving <- there
	return here
}

// serve has a server answer on a listener in memory, until the test ends.
func serve(t testing.TB, l *web.Limits, h http.Handler) *pipes {
	t.Helper()
	p := newPipes()
	server, ended := l.On(p, h), make(chan error, 1)
	go func() { ended <- server.Serve() }()
	t.Cleanup(func() {
		server.Close()
		if err := <-ended; err != nil {
			t.Errorf("Serve gives %v after Close", err)
		}
	})
	return p
}

// answers replies to a request, once it has read all of it.
var answers = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	if _, err := io.Copy(io.Discard, r.Body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
	}
})

const (
	line1 = "GET / HTTP/1.1\r\n"
	rest  = "Host: a\r\n\r\n"
	get   = line1 + rest
)

func say(t testing.TB, c net.Conn, text string) {
	t.Helper()
	if _, err := io.WriteString(c, text); err != nil {
		t.Fatalf("write %.40q: %v", text, err)
	}
}

// status reads an answer, and gives its status.
func status(t testing.TB, from *bufio.Reader) int {
	t.Helper()
	got, _ := replied(t, from)
	return got
}

// replied is as status, and tells whether the answer says that its connection ends with it.
func replied(t testing.TB, from *bufio.Reader) (status int, last bool) {
	t.Helper()
	reply, err := http.ReadResponse(from, nil)
	if err != nil {
		t.Fatalf("no answer: %v", err)
	}
	if _, err := io.Copy(io.Discard, reply.Body); err != nil {
		t.Fatal(err)
	}
	if err := reply.Body.Close(); err != nil {
		t.Fatal(err)
	}
	return reply.StatusCode, reply.Close
}

// A client that is slow, or silent, is let go: each at its time.
func TestTimes(t *testing.T) {
	const second = time.Second
	for name, tc := range map[string]struct {
		says   []string      // one after the other, each once the last is answered
		after  time.Duration // it has said the last
		late   time.Duration // to say the first
		unread bool          // the client reads nothing
	}{
		"nothing said":                     {says: nil, after: 5 * second},
		"headers without an end":           {says: []string{"GET / HTTP/1.1\r\nHost: a\r\n"}, after: 5 * second},
		"a body without an end":            {says: []string{"POST / HTTP/1.1\r\nHost: a\r\nContent-Length: 9\r\n\r\nabc"}, after: 10 * second},
		"nothing more":                     {says: []string{get, get}, after: 60 * second},
		"headers without an end, later on": {says: []string{get, "GET / "}, after: 5 * second},
		// net/http leaves it a minute until the fourth byte, and nobody could have its place.
		"the first byte of another request": {says: []string{get, get[:1]}, after: 5 * second},
		// Five seconds for the headers, from when it came.
		"the first byte, late":             {says: []string{get[:1]}, late: 4 * second, after: 1 * second},
		"an answer of the server not read": {says: []string{"no HTTP\r\n\r\n"}, unread: true, after: 10 * second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := serve(t, new(web.Limits), answers).dial(t)
				from := bufio.NewReader(client)
				time.Sleep(tc.late)
				for i, text := range tc.says {
					say(t, client, text)
					if i < len(tc.says)-1 {
						if got := status(t, from); got != http.StatusOK {
							t.Fatalf("status %d", got)
						}
						synctest.Wait() // until the server is ready for the next
					}
				}
				start := time.Now()
				if tc.unread {
					// Only once it is over: the client reads nothing before.
					time.Sleep(tc.after - 1)
					synctest.Wait()
					if err := client.SetWriteDeadline(time.Now().Add(-1)); err != nil {
						t.Fatal(err)
					}
					if _, err := client.Write([]byte("a")); !errors.Is(err, os.ErrDeadlineExceeded) {
						t.Errorf("before %v the connection gives %v", tc.after, err)
					}
					time.Sleep(second) // net/http stays for a part of it
				}
				n, err := io.Copy(io.Discard, from)
				if err != nil {
					t.Fatal(err)
				}
				if tc.unread && n > 0 {
					t.Errorf("after %v the server still had %d bytes to write", time.Since(start), n)
				}
				if took := time.Since(start); took < tc.after || took > tc.after+second {
					t.Errorf("the connection is closed after %v, want %v", took, tc.after)
				}
			})
		})
	}
	logged.take(t)
}

// A body that comes slowly has no more time than one that does not, whichever request of its
// connection it is of.
func TestSlowBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := serve(t, new(web.Limits), answers).dial(t)
		from := bufio.NewReader(client)
		say(t, client, get)
		status(t, from)
		synctest.Wait() // until the server is ready for the next
		start := time.Now()
		say(t, client, "POST / HTTP/1.1\r\nHost: a\r\nContent-Length: 9\r\n\r\n")
		var speaks sync.WaitGroup
		speaks.Go(func() {
			for range 9 {
				time.Sleep(3 * time.Second)
				if _, err := io.WriteString(client, "a"); err != nil && !errors.Is(err, io.ErrClosedPipe) {
					t.Error(err)
				}
			}
		})
		if _, err := io.Copy(io.Discard, from); err != nil {
			t.Error(err)
		}
		if took := time.Since(start); took < 10*time.Second || took > 11*time.Second {
			t.Errorf("the connection is closed after %v, want 10s", took)
		}
		speaks.Wait()
	})
	logged.take(t)
}

func TestHeaderSize(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := serve(t, new(web.Limits), answers)
		// net/http takes 4 KB more than it is told.
		for size, want := range map[int]int{12 << 10: http.StatusOK, 21 << 10: http.StatusRequestHeaderFieldsTooLarge} {
			client := p.dial(t)
			go func() { // it is not all read
				_, err := io.WriteString(client, "GET / HTTP/1.1\r\nHost: a\r\nA: "+strings.Repeat("a", size)+"\r\n\r\n")
				if err != nil && !errors.Is(err, io.ErrClosedPipe) {
					t.Error(err)
				}
			}()
			if got := status(t, bufio.NewReader(client)); got != want {
				t.Errorf("headers of %d bytes: status %d, want %d", size, got, want)
			}
		}
	})
	logged.take(t)
}

type device struct{}

func (device) Account(string) (string, soap.Level, bool) { return "", "", false }
func (device) At(t time.Time) time.Time                  { return t }
func (device) Down() bool                                { return false }
func (device) Name() string                              { return "lab-1" }

type pulled struct {
	XMLName xml.Name `xml:"tds:Pulled"`
}

// pull is a request for an operation that waits, and it answers after some time.
func pull(after time.Duration) (handler http.Handler, request string) {
	body := `<s:Envelope xmlns:s="` + ns.SOAP + `"><s:Body><Pull xmlns="` + ns.Device + `"/></s:Body></s:Envelope>`
	return soap.NewHandler(device{}, true, soap.Service{Namespace: ns.Device, Operations: map[string]soap.Operation{
		"Pull": {Access: soap.PreAuth, Waits: true, Handle: func(ctx context.Context, _ *soap.Request) (any, error) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(after):
				return pulled{}, nil
			}
		}},
	}}), fmt.Sprintf("POST / HTTP/1.1\r\nHost: a\r\nContent-Type: application/soap+xml\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
}

// A pull of events waits for five minutes at most: neither the time that a request has to
// come, nor that of an answer to be written, is for it.
func TestPullIsNotCut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const wait = 5 * time.Minute
		handler, request := pull(wait)
		client := serve(t, new(web.Limits), handler).dial(t)
		from := bufio.NewReader(client)
		for range 2 {
			start := time.Now()
			say(t, client, request)
			if got := status(t, from); got != http.StatusOK {
				t.Errorf("status %d", got)
			}
			if took := time.Since(start); took != wait {
				t.Errorf("answered after %v, want %v", took, wait)
			}
		}
	})
	logged.take(t)
}

// Over HTTP/2 a deadline to write that has passed cannot be set again, and a pull would be
// cut.
func TestHTTP1Alone(t *testing.T) {
	server, err := new(web.Limits).Listen("127.0.0.1:0", answers)
	if err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- server.Serve() }()
	defer func() {
		server.Close()
		if err := <-ended; err != nil {
			t.Error(err)
		}
	}()
	for _, tc := range []struct {
		name  string
		speak func(*http.Protocols)
		want  bool
	}{
		{"HTTP/1", func(p *http.Protocols) { p.SetHTTP1(true) }, true},
		{"HTTP/2", func(p *http.Protocols) { p.SetUnencryptedHTTP2(true) }, false},
	} {
		transport := &http.Transport{Protocols: new(http.Protocols)}
		tc.speak(transport.Protocols)
		client := http.Client{Transport: transport, Timeout: 10 * time.Second}
		reply, err := client.Get("http://" + server.Address())
		if err == nil {
			if err := reply.Body.Close(); err != nil {
				t.Error(err)
			}
		}
		if (err == nil) != tc.want {
			t.Errorf("%s: %v, want an answer: %t", tc.name, err, tc.want)
		}
		transport.CloseIdleConnections()
	}
	if p := server.Protocols(); p == nil || !p.HTTP1() || p.HTTP2() || p.UnencryptedHTTP2() {
		t.Errorf("the server speaks %v", p)
	}
	logged.take(t)
}

// closed tells whether a connection is closed, and nothing was answered on it.
func closed(t testing.TB, c net.Conn) bool {
	t.Helper()
	synctest.Wait()
	// It cannot be set once the other end is closed, and is not needed.
	if err := c.SetReadDeadline(time.Now()); err != nil && !errors.Is(err, io.ErrClosedPipe) {
		t.Fatal(err)
	}
	_, err := c.Read(make([]byte, 1))
	if err != io.EOF && !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("the connection gives %v", err)
	}
	return err == io.EOF
}

// begun connects a client that has begun a request, and says no more of it.
func begun(t testing.TB, p *pipes) net.Conn {
	t.Helper()
	c := p.dial(t)
	say(t, c, line1)
	synctest.Wait() // until the server has read it
	return c
}

// asked connects a client that has had an answer, and asks for no more.
func asked(t testing.TB, p *pipes) net.Conn {
	t.Helper()
	c := p.dial(t)
	say(t, c, get)
	if got := status(t, bufio.NewReader(c)); got != http.StatusOK {
		t.Fatalf("status %d", got)
	}
	synctest.Wait() // until the server is ready for the next
	return c
}

// silent connects a client that says nothing.
func silent(t testing.TB, p *pipes) net.Conn {
	t.Helper()
	c := p.dial(t)
	synctest.Wait()
	return c
}

// guest is a client that begins a request, which is read once its connection has a place.
type guest struct {
	net.Conn
	read chan time.Time // when it was
}

func comes(t testing.TB, p *pipes) guest {
	t.Helper()
	g := guest{p.dial(t), make(chan time.Time, 1)}
	go func() {
		if _, err := io.WriteString(g, line1); err == nil {
			g.read <- time.Now()
		} else if !errors.Is(err, io.ErrClosedPipe) {
			t.Error(err)
		}
	}()
	synctest.Wait()
	return g
}

// placed tells whether it has a place, or had one.
func (g guest) placed() bool {
	synctest.Wait()
	return len(g.read) > 0
}

// leave closes the connection of a client.
func leave(t testing.TB, c net.Conn) {
	t.Helper()
	if err := c.Close(); err != nil {
		t.Error(err)
	}
	synctest.Wait()
}

// patience is how long a connection on which nothing is asked is sure of its place.
const patience = 500 * time.Millisecond

// Beyond the bound of its server, or of the process, a connection has no place as long as all
// have begun a request, and these are not touched. One that ends gives its place to who came
// first, among those that can take it.
func TestBounds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const each, all = 32, 256
		limits := new(web.Limits)
		var servers []*pipes
		for range all/each + 1 {
			servers = append(servers, serve(t, limits, answers))
		}
		busy := make([][]net.Conn, all/each)
		for i := range busy {
			for range each {
				busy[i] = append(busy[i], begun(t, servers[i]))
			}
		}
		var guests []guest
		for _, p := range servers {
			guests = append(guests, comes(t, p))
		}
		time.Sleep(time.Second)
		placed := map[int]bool{}
		check := func(when string) {
			t.Helper()
			for i, g := range guests {
				if g.placed() != placed[i] || closed(t, g) {
					t.Errorf("%s: the newcomer of server %d has a place: %t, or is closed", when, i, g.placed())
				}
			}
		}
		check("all have begun a request")
		for _, step := range []struct{ ends, placed int }{
			{3, 3},
			{3, 8}, // which has room, when the process has: the others came before, and their servers are full
			{5, 5},
			{0, 0},
		} {
			leave(t, busy[step.ends][0])
			busy[step.ends] = busy[step.ends][1:]
			placed[step.placed] = true
			check(fmt.Sprintf("one of server %d ends", step.ends))
		}
		// The process has a place, and those who wait cannot take it: somebody else can.
		leave(t, busy[3][0])
		busy[3] = busy[3][1:]
		check("the servers of who waits are full")
		if !comes(t, servers[3]).placed() {
			t.Error("there is a place, and who comes does not have it")
		}
		for i, clients := range busy {
			for _, c := range clients {
				if closed(t, c) {
					t.Errorf("a connection of server %d has begun a request, and is closed for another", i)
				}
			}
		}
		if open, _ := limits.Count(); open != all {
			t.Errorf("%d connections have a place, want %d", open, all)
		}
	})
	logged.take(t)
}

// A client asks a camera much, on more connections than there are places, and the others are
// those that it has left at eight cameras before. Each has at once the place of the one on
// which nothing was asked for longest. So nobody waits, and no answer ends its connection.
func TestNewcomer_AmongIdle(t *testing.T) {
	const each, all, free = 32, 256, 4
	for name, idle := range map[string][]func(testing.TB, *pipes) net.Conn{ // in turn
		"answered": {asked},
		"silent":   {silent},
		"both":     {silent, asked, asked, silent, asked},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				limits := new(web.Limits)
				var servers []*pipes
				for range all/each + 1 {
					servers = append(servers, serve(t, limits, answers))
				}
				var left []net.Conn
				for i := range all - free {
					left = append(left, idle[i%len(idle)](t, servers[i/each]))
					time.Sleep(time.Millisecond)
				}
				time.Sleep(patience)
				var clients []net.Conn
				for range each {
					clients = append(clients, servers[all/each].dial(t))
				}
				synctest.Wait()
				if n := limits.Newcomers(); n != 0 {
					t.Errorf("%d newcomer waits for a place", n)
				}
				for turn := range 10 {
					for i, c := range clients {
						say(t, c, get)
						if got, last := replied(t, bufio.NewReader(c)); got != http.StatusOK || last {
							t.Fatalf("turn %d, client %d: status %d, and it says that the connection ends: %t", turn, i, got, last)
						}
					}
					time.Sleep(time.Millisecond)
				}
				for i, c := range left {
					if closed(t, c) != (i < each-free) {
						t.Errorf("connection %d of those that are idle, for longest first: closed, or not, for %d newcomers", i, each-free)
					}
				}
			})
			for _, entry := range logged.take(t) {
				if entry.Level != "debug" {
					t.Errorf("logged %+v", entry)
				}
			}
		})
	}
}

// When no connection has been idle for that long, who comes has a place as soon as the first
// has, or as another ends before. When all have begun a request, it goes on waiting.
func TestNewcomer(t *testing.T) {
	answer := func(t *testing.T, c net.Conn) {
		if _, err := io.WriteString(c, rest); err != nil {
			t.Error(err)
		}
		if _, err := io.Copy(io.Discard, c); err != nil {
			t.Error(err)
		}
	}
	cut := func(t *testing.T, c net.Conn) {
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	}
	const second = time.Second
	for name, tc := range map[string]struct {
		idle  int                        // so many connections were answered, and the others have begun a request
		since time.Duration              // they were, as the newcomer comes
		at    time.Duration              // one of the others ends, so long after that
		ends  func(*testing.T, net.Conn) // it does
		after time.Duration              // it has a place
		gives []int                      // so many of the idle do: any of these numbers
	}{
		"idle for long":                      {31, second, 2 * second, cut, 0, []int{1}},
		"idle for as long as it takes":       {31, patience, 2 * second, cut, 0, []int{1}},
		"idle for less":                      {31, patience / 5, 2 * second, cut, patience * 4 / 5, []int{1}},
		"idle since then":                    {31, 0, 2 * second, cut, patience, []int{1}},
		"idle for less, and one is cut":      {31, patience / 5, patience / 5, cut, patience / 5, []int{0}},
		"idle for less, and one is answered": {31, patience / 5, patience / 5, answer, patience / 5, []int{0}},
		"idle for less, and one is cut then": {31, patience / 5, patience * 4 / 5, cut, patience * 4 / 5, []int{0, 1}},
		"none idle, and one is cut":          {0, 0, 2 * second, cut, 2 * second, []int{0}},
		"none idle, and one is answered":     {0, 0, 2 * second, answer, 2 * second, []int{0}},
	} {
		t.Run(name, func(t *testing.T) {
			for range 20 { // what comes first is not the same each time
				synctest.Test(t, func(t *testing.T) {
					limits := new(web.Limits)
					p := serve(t, limits, answers)
					var idle, busy []net.Conn
					for range tc.idle {
						idle = append(idle, asked(t, p))
					}
					for range 32 - tc.idle {
						busy = append(busy, begun(t, p))
					}
					time.Sleep(tc.since)
					start := time.Now()
					var ends sync.WaitGroup
					defer ends.Wait()
					ends.Go(func() {
						time.Sleep(tc.at)
						tc.ends(t, busy[0])
					})
					g := comes(t, p)
					if tc.after > 0 {
						time.Sleep(tc.after - 1)
						if g.placed() {
							t.Errorf("it has a place before %v", tc.after)
						}
						time.Sleep(1)
					}
					if !g.placed() {
						t.Fatalf("it has no place after %v", tc.after)
					}
					if took := (<-g.read).Sub(start); took != tc.after {
						t.Errorf("it has a place after %v, want %v", took, tc.after)
					}
					time.Sleep(second - patience) // and nothing more happens
					gave := 0
					for i, c := range idle {
						if closed(t, c) {
							gave++
							if i > 0 {
								t.Errorf("connection %d gives its place, and it is not the first", i)
							}
						}
					}
					if !slices.Contains(tc.gives, gave) {
						t.Errorf("%d connections give their place, want %v", gave, tc.gives)
					}
					want := 32
					if gave == 1 && tc.at <= tc.after { // and the other place is free
						want--
					}
					if open, _ := limits.Count(); open != want {
						t.Errorf("%d connections have a place, want %d", open, want)
					}
				})
			}
		})
	}
	logged.take(t)
}

// A request that is answered as a newcomer waits gives its place with its answer, which says
// so: its client does not ask again there. Only for one that could have the place.
func TestNewcomer_HasThatOfAnAnswer(t *testing.T) {
	const each, all = 32, 256
	for name, tc := range map[string]struct {
		full int  // so many servers are, and a client of the first has asked for something
		at   int  // the server of the newcomer, or -1: nobody comes
		last bool // the answer is the last of its connection, and the newcomer has the place
	}{
		"for one of its server":                                        {1, 0, true},
		"for one of its server, the process full too":                  {all / each, 0, true},
		"for one of another, the process full":                         {all / each, all / each, true},
		"for nobody":                                                   {all / each, -1, false},
		"for one of another that is full itself":                       {2, 1, false},
		"for one of another that is full itself, the process full too": {all / each, 1, false},
	} {
		for how, says := range map[string]func(http.ResponseWriter){
			"nothing":  func(http.ResponseWriter) {},
			"a status": func(w http.ResponseWriter) { w.WriteHeader(http.StatusOK) },
			"a text": func(w http.ResponseWriter) {
				if _, err := io.WriteString(w, "a"); err != nil {
					t.Error(err)
				}
			},
		} {
			t.Run(name+", by "+how, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					limits := new(web.Limits)
					slow := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						time.Sleep(time.Second) // the newcomer comes meanwhile
						says(w)
					})
					var servers []*pipes
					for range all/each + 1 {
						servers = append(servers, serve(t, limits, slow))
					}
					c := servers[0].dial(t)
					var busy []net.Conn
					for i := 1; i < tc.full*each; i++ {
						busy = append(busy, begun(t, servers[i/each]))
					}
					say(t, c, get)
					start := time.Now()
					time.Sleep(time.Second / 2)
					var g guest
					if tc.at >= 0 {
						g = comes(t, servers[tc.at])
						if g.placed() {
							t.Fatal("it has a place, and there is none")
						}
					}
					got, last := replied(t, bufio.NewReader(c))
					if took := time.Since(start); got != http.StatusOK || took != time.Second {
						t.Fatalf("status %d after %v", got, took)
					}
					if last != tc.last {
						t.Errorf("the answer says that the connection ends: %t, want %t", last, tc.last)
					}
					if closed(t, c) != tc.last {
						t.Errorf("the connection is closed: %t, want %t", !tc.last, tc.last)
					}
					if tc.at >= 0 && g.placed() != tc.last {
						t.Errorf("the newcomer has a place: %t, want %t", !tc.last, tc.last)
					} else if tc.last {
						if took := (<-g.read).Sub(start); took != time.Second {
							t.Errorf("it has it after %v, and the answer is there after 1s", took)
						}
					}
					for i, c := range busy {
						if closed(t, c) {
							t.Errorf("connection %d has begun a request, and is closed", i)
						}
					}
				})
			})
		}
	}
	logged.take(t)
}

// A status of the 100s is not the last of its connection: the answer comes after it, or another
// protocol. Any other is, that of a refusal or of a fault too.
func TestNewcomer_NotBeforeTheAnswer(t *testing.T) {
	for name, statuses := range map[string][]int{
		"early hints":      {http.StatusEarlyHints, http.StatusOK},
		"another protocol": {http.StatusSwitchingProtocols},
		"a refusal":        {http.StatusUnauthorized},
		"a fault":          {http.StatusInternalServerError},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := serve(t, new(web.Limits), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					time.Sleep(time.Second) // the newcomer comes meanwhile
					for _, status := range statuses {
						w.WriteHeader(status)
					}
				}))
				c := p.dial(t)
				for range 31 {
					begun(t, p)
				}
				say(t, c, get)
				comes(t, p)
				from := bufio.NewReader(c)
				for _, want := range statuses {
					if got, last := replied(t, from); got != want || last != (want >= http.StatusOK) {
						t.Errorf("status %d, want %d, and it says that the connection ends: %t", got, want, last)
					}
				}
			})
		})
	}
	logged.take(t)
}

// An answer that begins before anybody waits does not say so: its connection is sure of its
// place then, for as long as another.
func TestNewcomer_AfterTheAnswer(t *testing.T) {
	const each, all = 32, 256
	for name, tc := range map[string]struct {
		full int // so many servers are, and a client of the first has asked for something
		at   int // the server of the newcomer
		idle int // so many connections of the last server are, whose places are of no use to the newcomer
	}{
		"for one of its server":                  {1, 0, 0},
		"for one of its server, and others idle": {1, 0, 1},
		"for one of another, the process full":   {all / each, all / each, 0},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				limits := new(web.Limits)
				var servers []*pipes
				for range all/each + 1 {
					servers = append(servers, serve(t, limits, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						w.WriteHeader(http.StatusOK)
						time.Sleep(time.Second)
					})))
				}
				for range tc.idle {
					silent(t, servers[all/each])
				}
				c := servers[0].dial(t)
				var busy []net.Conn
				for i := 1; i < tc.full*each; i++ {
					busy = append(busy, begun(t, servers[i/each]))
				}
				say(t, c, get)
				synctest.Wait()
				g := comes(t, servers[tc.at])
				time.Sleep(time.Second - 1)
				if g.placed() {
					t.Fatal("it has a place, and all have begun a request")
				}
				if got, last := replied(t, bufio.NewReader(c)); got != http.StatusOK || last {
					t.Errorf("status %d, and it says that the connection ends: %t", got, last)
				}
				time.Sleep(patience - 1)
				if g.placed() || closed(t, c) {
					t.Errorf("a connection gives its place before %v, and its client is not told", patience)
				}
				time.Sleep(1)
				if !g.placed() || !closed(t, c) {
					t.Errorf("nothing is asked on a connection for %v, and it does not give its place", patience)
				}
				if closed(t, busy[7]) || closed(t, g) {
					t.Error("another connection is closed")
				}
			})
		})
	}
	logged.take(t)
}

// A client that says a little on each of its connections, all along, does not keep others out:
// one of them has the place with the next answer, that to OPTIONS * too.
func TestNewcomer_AmongTalkers(t *testing.T) {
	for name, says := range map[string]string{"GET": get, "OPTIONS *": "OPTIONS * HTTP/1.1\r\n" + rest} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := serve(t, new(web.Limits), answers)
				ctx, stop := context.WithCancel(t.Context())
				var talkers sync.WaitGroup
				defer talkers.Wait()
				defer stop()
				for range 32 {
					c := p.dial(t)
					talkers.Go(func() {
						// Until it is closed for the newcomer, or the test ends.
						for from := bufio.NewReader(c); ctx.Err() == nil; time.Sleep(patience / 2) {
							if _, err := io.WriteString(c, says); err != nil {
								return
							}
							if _, err := http.ReadResponse(from, nil); err != nil {
								return
							}
						}
					})
				}
				time.Sleep(time.Second + patience/4)
				start := time.Now()
				g := comes(t, p)
				time.Sleep(patience)
				if !g.placed() {
					t.Fatalf("it has no place after %v", patience)
				}
				if took := (<-g.read).Sub(start); took != patience/4 {
					t.Errorf("it has a place after %v, and they speak again after %v", took, patience/4)
				}
			})
		})
	}
	logged.take(t)
}

// A crowd of silent connections in the queue before a client goes by as many at a time as the
// server has places, and not one after the other. None is closed for the next as soon as it
// has its place: it has patience too.
func TestNewcomer_BehindSilent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const each = 32
		p := serve(t, new(web.Limits), answers)
		var crowd []net.Conn
		for range 3 * each {
			crowd = append(crowd, p.dial(t))
		}
		g := comes(t, p)
		for i, step := range []struct {
			after time.Duration // the last step
			gone  int           // of the crowd
		}{
			{patience - 1, 0}, {1, each}, {patience - 1, each}, {1, 2 * each}, {patience - 1, 2 * each}, {1, 2*each + 1},
		} {
			time.Sleep(step.after)
			for j, c := range crowd {
				if closed(t, c) != (j < step.gone) {
					t.Errorf("step %d: connection %d of the crowd is closed, or not, and it is for the first %d", i, j, step.gone)
				}
			}
			if g.placed() != (step.gone > 2*each) {
				t.Errorf("step %d: who comes behind them has a place: %t", i, g.placed())
			}
		}
	})
	logged.take(t)
}

// The connection that is the next to give its place may not: whoever waits has that of the one
// after it, when it is its time.
func TestNewcomer_NextDoesNot(t *testing.T) {
	const each, later = 32, patience / 5
	for name, tc := range map[string]struct {
		does  func(testing.TB, net.Conn) // the next, just before it is its time
		after []time.Duration            // the newcomers have places, one behind the other
	}{
		"it speaks": {func(t testing.TB, c net.Conn) { say(t, c, line1) }, []time.Duration{patience + later}},
		"it leaves": {leave, []time.Duration{patience - 1, patience + later}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				limits := new(web.Limits)
				p := serve(t, limits, answers)
				elsewhere := silent(t, serve(t, limits, answers)) // whose place is of no use to who comes
				time.Sleep(time.Millisecond)
				start := time.Now()
				next := asked(t, p)
				time.Sleep(later)
				another := asked(t, p)
				for range each - 2 {
					begun(t, p)
				}
				var guests []guest
				for range len(tc.after) + 1 { // there is no place for the last
					guests = append(guests, comes(t, p))
				}
				time.Sleep(patience - later - 1)
				tc.does(t, next)
				time.Sleep(time.Second)
				for i, g := range guests {
					if g.placed() != (i < len(tc.after)) {
						t.Errorf("newcomer %d has a place: %t", i, g.placed())
					} else if g.placed() {
						if took := (<-g.read).Sub(start); took != tc.after[i] {
							t.Errorf("newcomer %d has a place after %v, want %v", i, took, tc.after[i])
						}
					}
				}
				if !closed(t, another) || closed(t, elsewhere) {
					t.Error("the one after it does not give its place, or that of another server does")
				}
			})
		})
	}
	logged.take(t)
}

// The newcomers of 32 servers, when the process is full, have their places in the order in
// which they came. None is closed for another: it has just come, and nobody has heard it.
func TestNewcomersOfAll(t *testing.T) {
	const servers, all = 32, 256
	// fill has all the places taken, and then a newcomer at each server, the last first.
	fill := func(t *testing.T, limits *web.Limits, connect func(testing.TB, *pipes) net.Conn) (clients []net.Conn, guests []guest) {
		var ports []*pipes
		for range servers {
			ports = append(ports, serve(t, limits, answers))
		}
		for i := range all {
			clients = append(clients, connect(t, ports[i%servers]))
			synctest.Wait()
		}
		for _, p := range slices.Backward(ports) {
			guests = append(guests, comes(t, p))
		}
		if n := limits.Newcomers(); n != servers {
			t.Fatalf("there are %d newcomers, want %d", n, servers)
		}
		return clients, guests
	}
	t.Run("all wait", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			limits := new(web.Limits)
			start := time.Now()
			clients, guests := fill(t, limits, func(t testing.TB, p *pipes) net.Conn {
				time.Sleep(time.Millisecond)
				return p.dial(t)
			})
			time.Sleep(patience)
			for i, g := range guests {
				if !g.placed() || closed(t, g) {
					t.Fatalf("newcomer %d has no place, or is closed", i)
				}
				// As soon as another connection has waited for patience.
				if took, want := (<-g.read).Sub(start), time.Duration(1+i)*time.Millisecond+patience; took != want {
					t.Errorf("newcomer %d has a place after %v, want %v", i, took, want)
				}
			}
			for i, c := range clients {
				if closed(t, c) != (i < servers) {
					t.Errorf("connection %d of those that wait, who has waited longest first: closed, or not", i)
				}
			}
			if open, _ := limits.Count(); open != all {
				t.Errorf("%d connections have a place, want %d", open, all)
			}
		})
	})
	t.Run("none waits", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			limits := new(web.Limits)
			clients, guests := fill(t, limits, begun)
			time.Sleep(time.Second)
			for i := range guests {
				leave(t, clients[i])
				for j, g := range guests {
					if g.placed() != (j <= i) || closed(t, g) {
						t.Fatalf("%d places are given back: newcomer %d has one: %t, or is closed", i+1, j, g.placed())
					}
				}
			}
		})
	})
}

// A client that has left while it waited has a place like another, and gives it back at once.
func TestLeftAsItWaited(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limits := new(web.Limits)
		p := serve(t, limits, answers)
		var busy []net.Conn
		for range 32 {
			busy = append(busy, begun(t, p))
		}
		leave(t, comes(t, p))
		g := comes(t, p) // it is in the queue behind it
		time.Sleep(time.Second)
		leave(t, busy[0])
		if !g.placed() {
			t.Error("a place is given back, and who comes after one that has left does not have it")
		}
		if open, _ := limits.Count(); open != 32 {
			t.Errorf("%d connections have a place, want 32", open)
		}
	})
	logged.take(t)
}

// The timer is for who waits: once nobody does any more, it is stopped.
func TestNoTimerIsLeft(t *testing.T) {
	for name, tc := range map[string]struct {
		ends func(*testing.T, *web.Server, net.Conn) // a connection of the server has begun a request
		want bool
	}{
		"a newcomer waits":           {func(*testing.T, *web.Server, net.Conn) {}, true},
		"it has a place":             {func(t *testing.T, _ *web.Server, c net.Conn) { leave(t, c) }, false},
		"it has that of an idle one": {func(*testing.T, *web.Server, net.Conn) { time.Sleep(patience) }, false},
		"its server is over":         {func(_ *testing.T, s *web.Server, _ net.Conn) { s.Close() }, false},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				limits, p := new(web.Limits), newPipes()
				silent(t, serve(t, limits, answers)) // it waits on, at a server that goes on
				server, ended := limits.On(p, answers), make(chan error, 1)
				go func() { ended <- server.Serve() }()
				defer func() {
					server.Close()
					if err := <-ended; err != nil {
						t.Errorf("Serve gives %v", err)
					}
				}()
				c := begun(t, p)
				for range 31 {
					silent(t, p)
					time.Sleep(time.Millisecond)
				}
				comes(t, p)
				tc.ends(t, server, c)
				synctest.Wait()
				if got := limits.Looks(); got != tc.want {
					t.Errorf("the timer is to look again: %t, want %t", got, tc.want)
				}
			})
		})
	}
	logged.take(t)
}

// waits answers /wait after an hour, or when it is told to end, and all else at once.
var waits = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/wait" {
		select {
		case <-r.Context().Done():
		case <-time.After(time.Hour):
		}
		return
	}
	answers(w, r)
})

// Those that have said nothing, and those that are between two requests, give their places
// alike: who has waited longest first. One that has begun a request keeps its place, and when
// all have, who comes waits.
func TestLongestWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := serve(t, new(web.Limits), waits)
		asks := func(c net.Conn, says string) { // for one answer
			say(t, c, says)
			if got := status(t, bufio.NewReader(c)); got != http.StatusOK {
				t.Fatalf("status %d", got)
			}
			synctest.Wait() // until the server is ready for the next
		}
		clients := map[string]net.Conn{}
		for _, step := range []struct{ who, says string }{ // in 0.1 s each
			{"in its headers", "GET / HTTP/1.1\r\nHost: a\r\n"},
			{"in its body", "POST / HTTP/1.1\r\nHost: a\r\nContent-Length: 9\r\n\r\nabc"},
			{"not answered yet", "GET /wait HTTP/1.1\r\nHost: a\r\n\r\n"},
			{"not answered yet, but for the first of two sent at once", get + "GET /wait HTTP/1.1\r\nHost: a\r\n\r\n"},
			{"silent", ""},
			{"asked twice", get},
			{"asked once", get},
			{"asked, and in its next headers", get},
			{"silent, the second", ""},
			{"asked, and has said a byte more", get},
			{"asked twice", get},
			{"asked, and in its next headers", "GET / HTTP/1.1\r\n"},
			{"asked, and has said a byte more", "G"},
		} {
			c, ok := clients[step.who]
			if !ok {
				c = p.dial(t)
				clients[step.who] = c
			}
			if strings.HasPrefix(step.says, get) {
				asks(c, step.says)
			} else if step.says != "" {
				say(t, c, step.says)
			}
			synctest.Wait()
			time.Sleep(100 * time.Millisecond)
		}
		for i := range 32 - len(clients) {
			clients[fmt.Sprintf("another, %d", i)] = begun(t, p)
		}
		time.Sleep(patience)
		for _, want := range []string{"silent", "asked once", "silent, the second", "asked twice", ""} {
			g := comes(t, p)
			if g.placed() != (want != "") || closed(t, g) {
				t.Errorf("who comes for the place of %q has it: %t, or is closed", want, g.placed())
			}
			for who, c := range clients {
				if closed(t, c) != (who == want) {
					t.Errorf("%q: closed, or not, for who comes for the place of %q", who, want)
				}
			}
			delete(clients, want)
			clients["for "+want] = g
		}
	})
	gave, waited := 0, 0
	for _, entry := range logged.take(t) {
		switch {
		case entry.Level == "debug" && strings.HasPrefix(entry.Message, "web connection closed: "):
			gave++
		case entry.Level == "warn" && strings.HasPrefix(entry.Message, "web connections have to wait"):
			waited += entry.Count
		default:
			t.Errorf("logged %+v", entry)
		}
	}
	if gave != 4 || waited != 1 {
		t.Errorf("the log tells of %d connections closed for another and of %d that wait, want 4 and 1", gave, waited)
	}
}

// Where the places of the server are taken, that of another would not do; where those of the
// process are, any will.
func TestLongestWait_OfWhom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const each, all = 32, 256
		limits := new(web.Limits)
		first, second := serve(t, limits, answers), serve(t, limits, answers)
		oldest, next := first.dial(t), first.dial(t)
		var busy []net.Conn
		for range each - 1 {
			busy = append(busy, begun(t, second))
		}
		own := second.dial(t)
		after := func(p *pipes) guest { // patience: all that wait have waited for as long
			g := comes(t, p)
			time.Sleep(patience)
			return g
		}
		if !after(second).placed() || !closed(t, own) {
			t.Error("a server that is full does not take the place of its own that waits")
		}
		if after(second).placed() {
			t.Error("a server that is full takes one more, for one of another that waits")
		}
		if closed(t, oldest) || closed(t, next) {
			t.Error("a connection is closed for one of another server, which it leaves no place")
		}
		// The others of the process: with these two and the 32 there are 256.
		for range all/each - 2 {
			p := serve(t, limits, answers)
			for range each {
				busy = append(busy, begun(t, p))
			}
		}
		for range each - 2 {
			busy = append(busy, begun(t, first))
		}
		last := serve(t, limits, answers)
		var g guest
		for i, c := range []net.Conn{oldest, next} {
			if closed(t, c) {
				t.Fatalf("the connection %d that waits is closed, and there is a place", i)
			}
			if g = after(last); !g.placed() || !closed(t, c) {
				t.Errorf("a server that has room does not take the place of the connection %d of another", i)
			}
		}
		say(t, g, rest)
		status(t, bufio.NewReader(g))
		if !after(last).placed() || !closed(t, g) {
			t.Error("a server that has room does not take the place of its own that waits, and no other does")
		}
		if after(last).placed() {
			t.Error("all have begun a request, and one more is taken")
		}
		for i, c := range busy {
			if closed(t, c) {
				t.Errorf("connection %d has begun a request, and is closed for another", i)
			}
		}
	})
	logged.take(t)
}

// late is a connection whose client speaks as it is closed: what it says is read, and comes
// back from Read when the test says so.
type late struct {
	net.Conn
	comes  chan string
	closed chan struct{}
	once   sync.Once
}

func (l *late) Read(p []byte) (int, error) {
	text, ok := <-l.comes
	if !ok {
		return 0, io.EOF
	}
	return copy(p, text), nil
}

func (l *late) Close() error {
	l.once.Do(func() { close(l.closed) })
	return l.Conn.Close()
}

// A request that comes as its connection is given up is not begun: it would be cut.
func TestSpeaksTooLate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var handled atomic.Int32
		p := serve(t, new(web.Limits), http.HandlerFunc(func(http.ResponseWriter, *http.Request) { handled.Add(1) }))
		client, there := net.Pipe()
		defer func() {
			if err := client.Close(); err != nil {
				t.Error(err)
			}
		}()
		c := &late{Conn: there, comes: make(chan string, 1), closed: make(chan struct{})}
		t.Cleanup(func() { close(c.comes) })
		p.arriving <- c
		for range 31 {
			begun(t, p)
		}
		comes := p.dial(t)
		<-c.closed
		c.comes <- get
		synctest.Wait()
		if n := handled.Load(); n != 0 {
			t.Errorf("%d requests are begun on a connection that is closed", n)
		}
		// It has given its place back once: this one has that of who came.
		if begun(t, p); !closed(t, comes) {
			t.Error("there is a place too many")
		}
	})
	logged.take(t)
}

// stuck is a connection that is closed once the test says so.
type stuck struct {
	net.Conn
	once          sync.Once
	closing, goes chan struct{}
}

func (s *stuck) Close() error {
	s.once.Do(func() { close(s.closing) })
	<-s.goes
	return s.Conn.Close()
}

// Nor is it answered: its client would take that for the answer to its request.
func TestSpeaksTooLate_NoAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := serve(t, new(web.Limits), answers)
		client, there := net.Pipe()
		c := &stuck{Conn: there, closing: make(chan struct{}), goes: make(chan struct{})}
		p.arriving <- c
		synctest.Wait()
		for range 31 {
			begun(t, p)
		}
		p.dial(t)
		<-c.closing
		say(t, client, get)
		synctest.Wait()
		if err := client.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if answer, err := io.ReadAll(client); len(answer) > 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Errorf("it is answered %q, %v", answer, err)
		}
		close(c.goes)
		if !closed(t, client) {
			t.Error("the connection is not closed")
		}
		leave(t, client)
	})
	logged.take(t)
}

// deaf is a connection that takes whatever is written, once it is closed too. It is held
// where net/http, that has just answered on it, is about to wait for another request.
type deaf struct {
	net.Conn
	idle, goes chan struct{}
}

func (d *deaf) Write(p []byte) (int, error) { return len(p), nil }

func (d *deaf) SetReadDeadline(at time.Time) error {
	if time.Until(at) == time.Minute {
		d.idle <- struct{}{}
		<-d.goes
	}
	return d.Conn.SetReadDeadline(at)
}

// A connection that is given up between two requests that were read at once has given its
// place, and is not to have it again when the second is answered.
func TestGivenUpBetweenTwo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limits := new(web.Limits)
		var handled atomic.Int32
		p := serve(t, limits, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { handled.Add(1) }))
		client, there := net.Pipe()
		defer func() {
			if err := client.Close(); err != nil {
				t.Error(err)
			}
		}()
		c := &deaf{Conn: there, idle: make(chan struct{}), goes: make(chan struct{})}
		p.arriving <- c
		say(t, client, get+get)
		<-c.idle
		for range 31 {
			begun(t, p)
		}
		g := p.dial(t)
		time.Sleep(patience)
		if closed(t, g) || !closed(t, client) {
			t.Error("who comes does not have the place of who waits")
		}
		c.goes <- struct{}{}
		<-c.idle // the second is answered, to nobody
		if n := handled.Load(); n != 2 {
			t.Errorf("%d requests are handled, want 2", n)
		}
		if open, waiting := limits.Count(); open != 32 || waiting != 1 {
			t.Errorf("%d connections have a place and %d wait, want 32 and 1", open, waiting)
		}
		c.goes <- struct{}{}
	})
	logged.take(t)
}

// A connection that its handler has taken is of another server: it is neither closed for
// who comes, nor kept from reading.
func TestTakenIsNotClosed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		taken := make(chan net.Conn, 1)
		p := serve(t, new(web.Limits), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			taken <- c
		}))
		client := p.dial(t)
		say(t, client, get)
		server := <-taken
		for range 32 + 32 {
			p.dial(t)
		}
		time.Sleep(patience)
		synctest.Wait()
		go func() { say(t, client, "more") }()
		heard := make([]byte, 9)
		if n, err := server.Read(heard); err != nil || string(heard[:n]) != "more" {
			t.Errorf("it reads %q, %v", heard[:n], err)
		}
		if err := server.Close(); err != nil {
			t.Error(err)
		}
	})
	logged.take(t)
}

// Whatever its clients do at the same time, a server has all its places again when they have
// left, and no more.
func TestPlacesAfterCrowd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const each, all = 32, 256
		limits := new(web.Limits)
		var servers []*pipes
		for range all/each + 1 {
			servers = append(servers, serve(t, limits, answers))
		}
		var crowd sync.WaitGroup
		for i := range 2 * all {
			crowd.Go(func() {
				for turn := range 8 {
					c := servers[(i+turn)%len(servers)].dial(t)
					// Silent, or in its headers, or answered once or twice. Any may be closed
					// for another at any time, but for the second.
					if says := []string{"", line1, get, get + get}[(i+turn)%4]; says != "" {
						if _, err := io.WriteString(c, says); err != nil && !errors.Is(err, io.ErrClosedPipe) {
							t.Error(err)
						}
					}
					if i%3 > 0 { // the others stay until they are closed, for another or for their silence
						if err := c.Close(); err != nil {
							t.Error(err)
						}
					}
				}
			})
		}
		crowd.Wait()
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if open, waiting := limits.Count(); open != 0 || waiting != 0 || limits.Newcomers() != 0 {
			t.Errorf("all have left, and %d connections are counted, %d as waiting, %d as newcomers", open, waiting, limits.Newcomers())
		}
		start := time.Now()
		for _, p := range servers[:all/each] {
			for range each {
				begun(t, p)
			}
		}
		if took := time.Since(start); took > 0 {
			t.Errorf("a place is lost: the last is had after %v", took)
		}
		var guests []guest
		for _, p := range servers {
			guests = append(guests, comes(t, p))
		}
		time.Sleep(time.Second)
		for i, g := range guests {
			if g.placed() {
				t.Errorf("server %d has a place too many", i)
			}
		}
	})
	logged.take(t)
}

// halves is a connection that can be ended for writing alone, as one of TCP.
type halves struct {
	net.Conn
	ended atomic.Bool
}

func (h *halves) CloseWrite() error { h.ended.Store(true); return nil }

// net/http ends so an answer after which it closes, for the client to see that it is whole.
func TestAnswerIsEnded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := serve(t, new(web.Limits), answers)
		client, there := net.Pipe()
		defer func() {
			if err := client.Close(); err != nil {
				t.Error(err)
			}
		}()
		c := &halves{Conn: there}
		p.arriving <- c
		go func() { // it is not all read
			_, err := io.WriteString(client, "GET / HTTP/1.1\r\nHost: a\r\nA: "+strings.Repeat("a", 21<<10)+"\r\n\r\n")
			if err != nil && !errors.Is(err, io.ErrClosedPipe) {
				t.Error(err)
			}
		}()
		if got := status(t, bufio.NewReader(client)); got != http.StatusRequestHeaderFieldsTooLarge {
			t.Errorf("status %d", got)
		}
		if !c.ended.Load() {
			t.Error("the answer is not ended before the connection is closed")
		}
	})
	logged.take(t)
}

// A place is given back once, however its connection ends, and however often it is closed.
func TestPlaceGivenBackOnce(t *testing.T) {
	const each = 32
	var taken []net.Conn // by the handler, from the server
	hijacks := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		taken = append(taken, c)
	})
	panics := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
	for name, tc := range map[string]struct {
		handler http.Handler
		end     func(*testing.T, net.Conn) // one that has said the first line of get
	}{
		"closed by the client": {answers, func(t *testing.T, c net.Conn) {
			if err := c.Close(); err != nil {
				t.Error(err)
			}
		}},
		"closed by the server": {answers, func(t *testing.T, c net.Conn) {
			say(t, c, "Connection: close\r\n"+rest)
			status(t, bufio.NewReader(c))
		}},
		"a panic": {panics, func(t *testing.T, c net.Conn) { say(t, c, rest) }},
		// It is of another server from then on, and counts no more here.
		"taken by the handler": {hijacks, func(t *testing.T, c net.Conn) {
			taken = nil
			say(t, c, rest)
			synctest.Wait()
			for range 2 {
				if err := taken[0].Close(); err != nil {
					t.Error(err)
				}
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := serve(t, new(web.Limits), tc.handler)
				var clients []net.Conn
				for range each {
					clients = append(clients, begun(t, p))
				}
				start := time.Now()
				for range 3 {
					for _, c := range clients[:2] {
						tc.end(t, c)
					}
					synctest.Wait()
					clients = append(clients[2:], begun(t, p), begun(t, p))
					if took := time.Since(start); took > 0 {
						t.Fatalf("a connection has ended, and its place is not free for %v", took)
					}
					g := comes(t, p)
					if g.placed() {
						t.Fatal("two connections have ended, and three places are free")
					}
					leave(t, g)
				}
			})
		})
	}
	logged.take(t)
}

// A handler that takes a connection finds the socket of the client, with what only that has.
func TestNetConn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		found := make(chan net.Conn, 1)
		p := serve(t, new(web.Limits), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			c, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			found <- c.(interface{ NetConn() net.Conn }).NetConn()
		}))
		client, there := net.Pipe()
		p.arriving <- there
		say(t, client, get)
		if c := <-found; c != there {
			t.Errorf("the handler finds %T, want the %T that was accepted", c, there)
		}
		for _, c := range []net.Conn{client, there} {
			if err := c.Close(); err != nil {
				t.Error(err)
			}
		}
	})
}

// Whoever floods a port does not flood the log: the first that has to wait is told at once,
// then their number, every ten seconds at most, for all the servers together.
func TestCrowdInTheLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limits := new(web.Limits)
		var servers []*pipes
		for range 8 + 10 {
			servers = append(servers, serve(t, limits, answers))
		}
		for i, step := range []struct {
			after  time.Duration // the last step
			excess int
			counts []int
		}{
			{0, 2, []int{1}},
			{9 * time.Second, 10, nil},
			{6 * time.Second, 2, []int{1 + 10 + 1}},
			{6 * time.Second, 2, nil},
			{time.Minute, 2, []int{1 + 2 + 1}},
		} {
			time.Sleep(step.after)
			var all []net.Conn
			for i := range 256 {
				all = append(all, begun(t, servers[i%8]))
			}
			for _, p := range servers[8:][:step.excess] {
				all = append(all, comes(t, p))
			}
			for _, c := range all {
				leave(t, c)
			}
			var counts []int
			for _, entry := range logged.take(t) {
				if entry.Level != "warn" || !strings.Contains(entry.Message, "have to wait") {
					t.Errorf("logged %+v", entry)
				}
				counts = append(counts, entry.Count)
			}
			if !slices.Equal(counts, step.counts) {
				t.Errorf("step %d: logged the numbers %v, want %v", i, counts, step.counts)
			}
		}
	})
}

// What net/http says of its clients is for debug.
func TestErrorLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := serve(t, new(web.Limits), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.WriteHeader(http.StatusOK)
		})).dial(t)
		say(t, client, get)
		status(t, bufio.NewReader(client))
	})
	all := logged.take(t)
	if len(all) != 1 || all[0].Level != "debug" || !strings.HasPrefix(all[0].Message, "http: superfluous") || strings.HasSuffix(all[0].Message, "\n") {
		t.Errorf("logged %+v", all)
	}
}

// Close tells the requests under way, by their context, and waits for them; who is slow is
// cut after three seconds, and who waits, at once.
func TestClose(t *testing.T) {
	const second = time.Second
	type client struct {
		says        string
		least, most time.Duration // until its connection is closed
	}
	pulls, request := pull(time.Hour)
	unfinished := client{"POST / HTTP/1.1\r\nHost: a\r\nContent-Length: 9\r\n\r\nabc", 3 * second, 4 * second}
	for name, tc := range map[string]struct {
		handler http.Handler
		clients []client
	}{
		"nobody":                      {answers, nil},
		"a pull that waits":           {pulls, []client{{request, 0, second}}},
		"a client between two":        {answers, []client{{get, 0, 0}}},
		"a silent client":             {answers, []client{{"", 0, 0}}},
		"a client who says less":      {answers, []client{{get[:9], 3 * second, 3 * second}}},
		"a client who sends less":     {answers, []client{unfinished}},
		"silent ones, and one slower": {answers, []client{{"", 0, 0}, unfinished, {"", 0, 0}, {get, 0, 0}, {"", 0, 0}}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newPipes()
				var busy atomic.Int32
				server := new(web.Limits).On(p, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					busy.Add(1)
					defer busy.Add(-1)
					tc.handler.ServeHTTP(w, r)
					time.Sleep(100 * time.Millisecond) // as one that has more to do
				}))
				ended := make(chan error, 1)
				go func() { ended <- server.Serve() }()
				var closing time.Time
				var wg sync.WaitGroup
				var least, most time.Duration
				for _, who := range tc.clients {
					least, most = max(least, who.least), max(most, who.most)
					client := p.dial(t)
					wg.Go(func() {
						if _, err := io.Copy(io.Discard, client); err != nil && !errors.Is(err, io.ErrClosedPipe) {
							t.Error(err)
						}
						if took := time.Since(closing); took < who.least || took > who.most {
							t.Errorf("who says %.20q is let go after %v, want %v to %v", who.says, took, who.least, who.most)
						}
					})
					if who.says != "" {
						say(t, client, who.says)
					}
				}
				time.Sleep(second)
				synctest.Wait()
				closing = time.Now()
				for range 2 { // whoever closes it waits
					wg.Go(func() {
						server.Close()
						// Shutdown looks whether all is over from time to time.
						if took := time.Since(closing); took < least || took > most+10*time.Millisecond {
							t.Errorf("Close takes %v, want %v to %v", took, least, most)
						}
						if busy.Load() != 0 {
							t.Error("Close is over before a request is")
						}
					})
				}
				wg.Wait()
				if err := <-ended; err != nil {
					t.Errorf("Serve gives %v", err)
				}
				again := time.Now()
				server.Close()
				if took := time.Since(again); took > 0 {
					t.Errorf("another Close takes %v", took)
				}
			})
		})
	}
	logged.take(t)
}

// gate is a listener that has one connection more to give when it is closed.
type gate struct {
	*pipes
	last net.Conn
}

// seen is a connection that knows whether net/http has it, which asks for its address.
type seen struct {
	net.Conn
	served atomic.Bool
}

func (s *seen) RemoteAddr() net.Addr { s.served.Store(true); return s.Conn.RemoteAddr() }

func (g *gate) Accept() (net.Conn, error) {
	c, err := g.pipes.Accept()
	if err != nil && g.last != nil {
		c, err, g.last = g.last, nil, nil
	}
	return c, err
}

// Who comes as the server ends, and says nothing, does not hold it. Who waits at another
// server is not closed.
func TestCloseAsOneComes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limits := new(web.Limits)
		elsewhere := serve(t, limits, answers).dial(t)
		client, there := net.Pipe()
		last := &seen{Conn: there}
		server := limits.On(&gate{newPipes(), last}, answers)
		ended := make(chan error, 1)
		go func() { ended <- server.Serve() }()
		synctest.Wait()
		start := time.Now()
		server.Close()
		if took := time.Since(start); took > 10*time.Millisecond {
			t.Errorf("Close takes %v", took)
		}
		if err := <-ended; err != nil {
			t.Errorf("Serve gives %v", err)
		}
		if !closed(t, client) {
			t.Error("the connection outlives Close")
		}
		if last.served.Load() {
			t.Error("it has a place, and the server is over")
		}
		if closed(t, elsewhere) {
			t.Error("the end of a server closes a connection of another")
		}
		if err := client.Close(); err != nil {
			t.Error(err)
		}
	})
	if all := logged.take(t); len(all) != 0 {
		t.Errorf("logged %+v", all)
	}
}

// The end of a server that is closing a connection for another waits for both.
func TestCloseAsOneIsGivenUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limits, p := new(web.Limits), newPipes()
		server, ended := limits.On(p, answers), make(chan error, 1)
		go func() { ended <- server.Serve() }()
		client, there := net.Pipe()
		c := &stuck{Conn: there, closing: make(chan struct{}), goes: make(chan struct{})}
		p.arriving <- c
		for range 31 {
			p.dial(t)
		}
		comes := p.dial(t)
		<-c.closing
		over := make(chan struct{})
		go func() { server.Close(); close(over) }()
		synctest.Wait()
		select {
		case <-over:
			t.Error("Close is over before a connection is closed")
		default:
		}
		start := time.Now()
		close(c.goes)
		<-over
		if took := time.Since(start); took > 10*time.Millisecond {
			t.Errorf("Close takes %v more, for who had its place just before", took)
		}
		if err := <-ended; err != nil {
			t.Errorf("Serve gives %v", err)
		}
		if !closed(t, client) || !closed(t, comes) {
			t.Error("a connection outlives Close")
		}
		if open, waiting := limits.Count(); open != 0 || waiting != 0 {
			t.Errorf("all is over, and %d connections are counted, %d as waiting", open, waiting)
		}
		if err := client.Close(); err != nil {
			t.Error(err)
		}
	})
	logged.take(t)
}

// A newcomer does not keep a server from its end, nor does who is in the queue behind it: they
// are closed, and have no place. That of another server waits on.
func TestCloseAsOneWaits(t *testing.T) {
	const each, all = 32, 256
	ends := func(t *testing.T, ofProcess bool, waited time.Duration) {
		limits, p := new(web.Limits), newPipes()
		server, ended := limits.On(p, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
			// Or its place would be for the newcomer.
			if n := limits.Newcomers(); n != 1 {
				t.Errorf("a request is told of the end, and there are %d newcomers, want 1", n)
			}
		})), make(chan error, 1)
		go func() { ended <- server.Serve() }()
		full := 1
		if ofProcess {
			full = all / each
		}
		var others []net.Conn
		var other *pipes
		for range full {
			other = serve(t, limits, waits)
			for range each {
				others = append(others, begun(t, other))
			}
		}
		if !ofProcess {
			for range each { // they are told of the end, and answered then
				c := p.dial(t)
				say(t, c, get)
				go func() {
					if _, err := io.Copy(io.Discard, c); err != nil && !errors.Is(err, io.ErrClosedPipe) {
						t.Error(err)
					}
				}()
			}
		}
		elsewhere, g, behind := comes(t, other), comes(t, p), p.dial(t)
		time.Sleep(waited)
		if n := limits.Newcomers(); n != 2 {
			t.Fatalf("there are %d newcomers, want 2", n)
		}
		start := time.Now()
		server.Close()
		if took := time.Since(start); took > 10*time.Millisecond { // Shutdown looks from time to time
			t.Errorf("Close takes %v", took)
		}
		if err := <-ended; err != nil {
			t.Errorf("Serve gives %v", err)
		}
		if g.placed() || !closed(t, g) || !closed(t, behind) {
			t.Error("who waits for a place has one, or is not closed")
		}
		if elsewhere.placed() || closed(t, elsewhere) {
			t.Error("who waits at another server has a place, or is closed")
		}
		for i, c := range others {
			if closed(t, c) {
				t.Errorf("the connection %d of another server is closed", i)
			}
		}
		if open, _ := limits.Count(); open != len(others) || limits.Newcomers() != 1 {
			t.Errorf("%d connections have a place, want %d, and there are %d newcomers, want 1", open, len(others), limits.Newcomers())
		}
	}
	for name, ofProcess := range map[string]bool{"for a place of the server": false, "for one of the process": true} {
		for _, waited := range []time.Duration{0, time.Second} {
			t.Run(fmt.Sprintf("%s, for %v", name, waited), func(t *testing.T) {
				for range 10 { // the requests that are told may be answered at any time
					synctest.Test(t, func(t *testing.T) { ends(t, ofProcess, waited) })
				}
			})
		}
	}
	logged.take(t)
}

// The places of a server that ends are for the newcomers of the others.
func TestCloseGivesPlaces(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limits, p := new(web.Limits), newPipes()
		server, ended := limits.On(p, answers), make(chan error, 1)
		go func() { ended <- server.Serve() }()
		for range 32 {
			p.dial(t)
		}
		synctest.Wait()
		for range 256/32 - 1 {
			other := serve(t, limits, answers)
			for range 32 {
				begun(t, other)
			}
		}
		comes(t, p) // before the other, and it goes with its server
		g := comes(t, serve(t, limits, answers))
		start := time.Now()
		server.Close()
		if !g.placed() {
			t.Fatal("a server is over, and who waits for a place does not have one of its own")
		}
		if took := (<-g.read).Sub(start); took > 0 {
			t.Errorf("it has it after %v", took)
		}
		if err := <-ended; err != nil {
			t.Errorf("Serve gives %v", err)
		}
	})
	logged.take(t)
}

// A port that was opened and not served is free again.
func TestCloseBeforeServe(t *testing.T) {
	limits := new(web.Limits)
	server, err := limits.Listen("127.0.0.1:0", answers)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := limits.Listen(server.Address(), answers); !errors.Is(err, syscall.EADDRINUSE) {
		t.Errorf("a port that is taken gives %v", err)
	}
	server.Close()
	server.Close()
	again, err := limits.Listen(server.Address(), answers)
	if err != nil {
		t.Fatalf("the port is still taken: %v", err)
	}
	again.Close()
	if err := server.Serve(); err != nil {
		t.Errorf("Serve after Close gives %v", err)
	}
	if all := logged.take(t); len(all) != 0 {
		t.Errorf("logged %+v", all)
	}
}

func TestServeFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, broken := newPipes(), errors.New("broken")
		server := new(web.Limits).On(p, answers)
		ended := make(chan error, 1)
		go func() { ended <- server.Serve() }()
		client := p.dial(t)
		p.broken <- broken
		if err := <-ended; !errors.Is(err, broken) || !strings.HasPrefix(err.Error(), "web server: ") {
			t.Errorf("Serve gives %v", err)
		}
		server.Close()
		if !closed(t, client) {
			t.Error("a connection outlives Close")
		}
	})
	logged.take(t)
}
