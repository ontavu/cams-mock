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

const get = "GET / HTTP/1.1\r\nHost: a\r\n\r\n"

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
		"an answer of the server not read": {[]string{"no HTTP\r\n\r\n"}, true, 10 * second},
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

// A connection over the bound of its server, or of the process, is closed at once, and
// those that are there are not touched. The place of one that ends is free again.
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
				clients = append(clients, p.dial(t))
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
		if refused(t, last.dial(t)) {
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
		end     func(*testing.T, net.Conn)
	}{
		"closed by the client": {answers, func(t *testing.T, c net.Conn) {
			if err := c.Close(); err != nil {
				t.Error(err)
			}
		}},
		"closed by the server": {answers, func(t *testing.T, c net.Conn) {
			say(t, c, "GET / HTTP/1.1\r\nHost: a\r\nConnection: close\r\n\r\n")
			status(t, bufio.NewReader(c))
		}},
		"a panic": {panics, func(t *testing.T, c net.Conn) { say(t, c, get) }},
		// It is of another server from then on, and counts no more here.
		"taken by the handler": {hijacks, func(t *testing.T, c net.Conn) {
			taken = nil
			say(t, c, get)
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
					clients = append(clients, p.dial(t))
				}
				for range 3 {
					for _, c := range clients[:2] {
						tc.end(t, c)
					}
					synctest.Wait()
					clients = append(clients[2:], p.dial(t), p.dial(t))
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
			after  time.Duration // the last step, whose connections have been silent for too long since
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
				for range 32 + step.excess {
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
// cut after three seconds.
func TestClose(t *testing.T) {
	waits, request := pull(time.Hour)
	for name, tc := range map[string]struct {
		handler http.Handler
		says    string
		least   time.Duration
		most    time.Duration
	}{
		"nobody":                  {answers, "", 0, 0},
		"a pull that waits":       {waits, request, 0, time.Second},
		"a client between two":    {answers, get, 0, time.Second},
		"a client who says less":  {answers, get[:9], 3 * time.Second, 3 * time.Second},
		"a client who sends less": {answers, "POST / HTTP/1.1\r\nHost: a\r\nContent-Length: 9\r\n\r\nabc", 3 * time.Second, 4 * time.Second},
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
				if tc.says != "" {
					client := p.dial(t)
					go func() {
						if _, err := io.Copy(io.Discard, client); err != nil && !errors.Is(err, io.ErrClosedPipe) {
							t.Error(err)
						}
					}()
					say(t, client, tc.says)
				}
				time.Sleep(time.Second)
				closing := time.Now()
				var wg sync.WaitGroup
				for range 2 { // whoever closes it waits
					wg.Go(func() {
						server.Close()
						if took := time.Since(closing); took < tc.least || took > tc.most {
							t.Errorf("Close takes %v, want %v to %v", took, tc.least, tc.most)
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
				server.Close()
				if took := time.Since(closing); took > tc.most {
					t.Errorf("another Close ends %v after the first", took)
				}
			})
		})
	}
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
