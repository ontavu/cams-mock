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

// pipes is a listener whose connections are in memory, for a bubble of synctest.
type pipes struct {
	arriving chan net.Conn
	broken   chan error // what Accept fails with
	closed   chan struct{}
	once     sync.Once
}

func newPipes() *pipes {
	return &pipes{arriving: make(chan net.Conn), broken: make(chan error), closed: make(chan struct{})}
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
	p.once.Do(func() { close(p.closed); err = nil })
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
	return reply.StatusCode
}

// A client that is slow, or silent, is let go: each at its time.
func TestTimes(t *testing.T) {
	const second = time.Second
	for name, tc := range map[string]struct {
		says   []string // one after the other, each once the last is answered
		unread bool     // the client reads nothing
		after  time.Duration
	}{
		"nothing said":                     {nil, false, 5 * second},
		"headers without an end":           {[]string{"GET / HTTP/1.1\r\nHost: a\r\n"}, false, 5 * second},
		"a body without an end":            {[]string{"POST / HTTP/1.1\r\nHost: a\r\nContent-Length: 9\r\n\r\nabc"}, false, 10 * second},
		"nothing more":                     {[]string{get, get}, false, 60 * second},
		"headers without an end, later on": {[]string{get, "GET / "}, false, 5 * second},
		// net/http leaves it a minute until the fourth byte, and nobody could have its place.
		"the first byte of another request": {[]string{get, get[:1]}, false, 5 * second},
		"an answer of the server not read":  {[]string{"no HTTP\r\n\r\n"}, true, 10 * second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := serve(t, new(web.Limits), answers).dial(t)
				from := bufio.NewReader(client)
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

// refused tells whether a connection was closed at once, without an answer.
func refused(t testing.TB, c net.Conn) bool {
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

// A connection over the bound of its server, or of the process, is closed at once when all
// have begun a request, and those that are there are not touched. The place of one that ends
// is free again.
func TestBounds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const each, all = 32, 256
		limits := new(web.Limits)
		var servers []*pipes
		for range all/each + 1 {
			servers = append(servers, serve(t, limits, answers))
		}
		full := servers[:all/each]
		last := servers[all/each]
		var clients []net.Conn
		for i, p := range full {
			for range each {
				clients = append(clients, begun(t, p))
			}
			if !refused(t, p.dial(t)) {
				t.Errorf("server %d has %d connections, and takes one more", i, each)
			}
		}
		for i, c := range clients {
			if refused(t, c) {
				t.Fatalf("connection %d is refused", i)
			}
		}
		if !refused(t, last.dial(t)) {
			t.Errorf("the process has %d connections, and takes one more", all)
		}
		// One ends: there is one place for the process, for the server that has room.
		if err := clients[0].Close(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if !refused(t, full[1].dial(t)) {
			t.Error("a server takes the place of another")
		}
		if refused(t, begun(t, last)) {
			t.Error("the place of a connection that ended is not free")
		}
		for i, p := range servers {
			if !refused(t, p.dial(t)) {
				t.Errorf("server %d takes one more than the process may have", i)
			}
		}
	})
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

// When there is no place, whoever comes has that of the connection that has waited longest:
// one that has said nothing, or that is between two requests. One that has begun a request
// keeps its place, and when all have, who comes is refused.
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
		for _, want := range []string{"silent", "asked once", "silent, the second", "asked twice", ""} {
			comes := p.dial(t)
			if got := refused(t, comes); got != (want == "") {
				t.Errorf("who comes for the place of %q is refused: %t", want, got)
			}
			for who, c := range clients {
				if refused(t, c) != (who == want) {
					t.Errorf("%q: closed, or not, for who comes for the place of %q", who, want)
				}
			}
			delete(clients, want)
			if want != "" { // it is served, and stays
				if err := comes.SetDeadline(time.Now().Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
				asks(comes, get)
				say(t, comes, line1)
				synctest.Wait()
				clients["for "+want] = comes
			}
		}
	})
	closed, refused := 0, 0
	for _, entry := range logged.take(t) {
		switch {
		case entry.Level == "debug" && strings.HasPrefix(entry.Message, "web connection closed: "):
			closed++
		case entry.Level == "warn" && strings.HasPrefix(entry.Message, "web connections refused: "):
			refused += entry.Count
		default:
			t.Errorf("logged %+v", entry)
		}
	}
	if closed != 4 || refused != 1 {
		t.Errorf("the log tells of %d connections closed for another and of %d refused, want 4 and 1", closed, refused)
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
		if refused(t, begun(t, second)) || !refused(t, own) {
			t.Error("a server that is full does not take the place of its own that waits")
		}
		if !refused(t, second.dial(t)) {
			t.Error("a server that is full takes one more, for one of another that waits")
		}
		if refused(t, oldest) || refused(t, next) {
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
		for i, c := range []net.Conn{oldest, next} {
			if refused(t, c) {
				t.Fatalf("the connection %d that waits is closed, and there is a place", i)
			}
			if refused(t, begun(t, last)) || !refused(t, c) {
				t.Errorf("a server that has room does not take the place of the connection %d of another", i)
			}
		}
		if !refused(t, last.dial(t)) {
			t.Error("all have begun a request, and one more is taken")
		}
		for i, c := range busy {
			if refused(t, c) {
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
		if refused(t, comes) {
			t.Fatal("who comes is refused, and one waits")
		}
		<-c.closed
		c.comes <- get
		synctest.Wait()
		if n := handled.Load(); n != 0 {
			t.Errorf("%d requests are begun on a connection that is closed", n)
		}
		// It has given its place back once: this one has that of who came.
		if refused(t, begun(t, p)) || !refused(t, comes) {
			t.Error("there is a place too many")
		}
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
		if refused(t, p.dial(t)) || !refused(t, client) {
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
		if open, waiting := limits.Count(); open != 0 || waiting != 0 {
			t.Errorf("all have left, and %d connections are counted, %d as waiting", open, waiting)
		}
		for i, p := range servers {
			for range each {
				if i < all/each && refused(t, begun(t, p)) {
					t.Fatalf("server %d has lost a place", i)
				}
			}
			if !refused(t, p.dial(t)) {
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
				for range 3 {
					for _, c := range clients[:2] {
						tc.end(t, c)
					}
					synctest.Wait()
					clients = append(clients[2:], begun(t, p), begun(t, p))
					if refused(t, clients[each-1]) {
						t.Fatal("a connection has ended, and its place is not free")
					}
					if !refused(t, p.dial(t)) {
						t.Fatal("two connections have ended, and three places are free")
					}
				}
			})
		})
	}
	logged.take(t)
}

// Whoever floods a port does not flood the log: the first refusal is told at once, then
// their number, every ten seconds at most, for all the servers together.
func TestRefusalsInTheLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limits := new(web.Limits)
		servers := []*pipes{serve(t, limits, answers), serve(t, limits, answers)}
		for i, step := range []struct {
			after  time.Duration // the last step, whose requests have been too long to come since
			excess int           // for each server
			counts []int
		}{
			{0, 1, []int{1}},
			{9 * time.Second, 5, nil},
			{6 * time.Second, 1, []int{1 + 10 + 1}},
			{6 * time.Second, 1, nil},
			{time.Minute, 1, []int{1 + 2 + 1}},
		} {
			time.Sleep(step.after)
			for _, p := range servers {
				for range 32 {
					begun(t, p)
				}
				for range step.excess {
					p.dial(t)
				}
			}
			synctest.Wait()
			var counts []int
			for _, entry := range logged.take(t) {
				if entry.Level != "warn" || !strings.Contains(entry.Message, "connections refused") {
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
		server := limits.On(&gate{newPipes(), there}, answers)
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
		if !refused(t, client) {
			t.Error("the connection outlives Close")
		}
		if refused(t, elsewhere) {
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

// stuck is a connection whose first Close takes until the test says so.
type stuck struct {
	net.Conn
	once          sync.Once
	closing, goes chan struct{}
}

func (s *stuck) Close() error {
	s.once.Do(func() {
		close(s.closing)
		<-s.goes
	})
	return s.Conn.Close()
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
		closed := make(chan struct{})
		go func() { server.Close(); close(closed) }()
		synctest.Wait()
		select {
		case <-closed:
			t.Error("Close is over before a connection is closed")
		default:
		}
		close(c.goes)
		<-closed
		if err := <-ended; err != nil {
			t.Errorf("Serve gives %v", err)
		}
		if !refused(t, client) || !refused(t, comes) {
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
		if !refused(t, client) {
			t.Error("a connection outlives Close")
		}
	})
	logged.take(t)
}
