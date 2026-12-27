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

package stream_test

import (
	"bufio"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/conn"
	"github.com/ontavu/cams-mock/internal/media"
	"github.com/ontavu/cams-mock/internal/stream"
)

// The two requests of HTTP that open a tunnel, and the one for a WebSocket.
const (
	tunnelGet = "GET /lab/sd HTTP/1.1\r\nHost: lab\r\nAccept: application/x-rtsp-tunnelled\r\n" +
		"X-Sessioncookie: a1\r\n\r\n"
	tunnelPost = "POST /lab/sd HTTP/1.0\r\nContent-Type: application/x-rtsp-tunnelled\r\n" +
		"X-Sessioncookie: a1\r\nContent-Length: 32767\r\n\r\n"
	upgrade = "GET / HTTP/1.1\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Protocol: rtsp.onvif.org\r\n\r\n"
)

var (
	// What a WebSocket is asked for with, and the cookie of a tunnel.
	upgradeWithCookie = strings.TrimSuffix(upgrade, "\r\n") + "X-Sessioncookie: a1\r\n\r\n"

	// The library looks for a tunnel through HTTP first.
	tunnelAndUpgrade = strings.TrimSuffix(tunnelGet, "\r\n") + strings.TrimPrefix(upgrade, "GET / HTTP/1.1\r\n")
)

// padded is a request that opens a tunnel, of a size up to the end of its headers.
func padded(size int) string {
	start := strings.TrimSuffix(tunnelGet, "\r\n") + "X-Padding: "
	return start + strings.Repeat("x", size-len(start)-4) + "\r\n\r\n"
}

func send(t testing.TB, to io.Writer, pieces ...string) {
	t.Helper()
	for _, piece := range pieces {
		if _, err := io.WriteString(to, piece); err != nil {
			t.Fatal(err)
		}
	}
}

// refusedByHTTP reads an answer 400, and then the end of the connection.
func refusedByHTTP(t testing.TB, r *raw) {
	t.Helper()
	answer, err := io.ReadAll(r.Conn)
	if err != nil && !errors.Is(err, syscall.ECONNRESET) {
		t.Errorf("the connection stays open: %v", err)
	}
	if !strings.HasPrefix(string(answer), "HTTP/1.1 400 ") {
		t.Errorf("the answer is %q, want 400", answer)
	}
}

// One request for a WebSocket, without a password, would end the process.
func TestNoWebSocket(t *testing.T) {
	t.Parallel()
	source := newSource(t, builtin(t, "bars"), "")
	s := serve(t, setting{}, source)
	for name, pieces := range map[string][]string{
		"alone":              {upgrade},
		"with one more byte": {upgrade + "x"},
		"byte by byte":       strings.Split(upgrade, ""),
		"with a frame":       {upgrade + "\x82\x85\x00\x00\x00\x00hello"},
		"without a key":      {strings.Replace(upgrade, "Key", "Kez", 1)},
		"with a cookie":      {upgradeWithCookie + "x"},
		"any other GET":      {"GET / HTTP/1.1\r\nHost: lab\r\n\r\n"},
	} {
		r := dial(t, s)
		send(t, r.Conn, pieces...)
		t.Run(name, func(t *testing.T) { refusedByHTTP(t, r) })
		other := dial(t, s)
		other.do(base.StatusUnauthorized, base.Describe, s.url(source, sd), nil)
		closeIt(t, other.Conn)
	}
	eventually(t, "every place given back", func() bool { return s.Connections() == 0 && s.Newcomers() == 0 })

	r := dial(t, s)
	send(t, r.Conn, tunnelAndUpgrade+"x")
	if res, err := http.ReadResponse(bufio.NewReader(r.Conn), nil); err != nil || res.StatusCode != http.StatusOK {
		t.Errorf("a tunnel that asks for an upgrade as well: %v, %v, want 200", res, err)
	}
}

// offer is a listener that gives what a test puts in it: connections and errors.
type offer chan any

func (o offer) Accept() (net.Conn, error) {
	switch next := (<-o).(type) {
	case net.Conn:
		return next, nil
	case error:
		return nil, next
	default: // it is closed
		return nil, net.ErrClosed
	}
}

func (o offer) Close() error   { close(o); return nil }
func (o offer) Addr() net.Addr { return &net.TCPAddr{} }

// offered is a listener of a server, that the test closes, and what it accepts from.
func offered(t testing.TB) (*stream.Server, net.Listener, offer) {
	t.Helper()
	s, err := stream.New(stream.Options{Host: "127.0.0.1"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	from := make(offer, 100)
	return s, s.Listener(from), from
}

func accept(t testing.TB, ln net.Listener) net.Conn {
	t.Helper()
	c, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// The library reads every byte once, however they come, or none of them.
func TestFirstRequest(t *testing.T) {
	t.Parallel()
	s, ln, from := offered(t)
	defer closeIt(t, ln)
	for _, test := range []struct {
		name, sent string
		passes     bool
	}{
		{"OPTIONS", "OPTIONS * RTSP/1.0\r\nCSeq: 1\r\n\r\n", true},
		{"GET_PARAMETER", "GET_PARAMETER rtsp://lab/lab/sd RTSP/1.0\r\nCSeq: 1\r\n\r\n", true},
		{"a frame", "$\x00\x00\x04abcd", true},
		{"GET", tunnelGet, true},
		{"POST", tunnelPost, true},
		{"POST and a long body", tunnelPost + strings.Repeat("T1BU", 2<<10), true},
		{"headers of 8 KB", padded(8 << 10), true},
		{"headers of a byte more", padded(8<<10 + 1), false},
		{"upgrade", upgrade, false},
		{"upgrade and more", upgrade + "x", false},
		{"upgrade with a cookie", upgradeWithCookie, false},
		{"tunnel that asks for an upgrade", tunnelAndUpgrade, true},
		{"a page", "GET / HTTP/1.1\r\nHost: lab\r\n\r\n", false},
		{"no cookie", strings.Replace(tunnelGet, "X-Sessioncookie", "X-Other", 1), false},
		{"GET with the type of a POST", strings.Replace(tunnelGet, "Accept", "Content-Type", 1), false},
		{"POST with that of a GET", strings.Replace(tunnelPost, "Content-Type", "Accept", 1), false},
		{"GET of another type", strings.Replace(tunnelGet, "x-rtsp-tunnelled", "sdp", 1), false},
		{"POST of another type", strings.Replace(tunnelPost, "x-rtsp-tunnelled", "sdp", 1), false},
		{"another method", strings.Replace(tunnelPost, "POST", "POSTS", 1), false},
		{"GET of RTSP", "GET rtsp://lab/lab/sd RTSP/1.0\r\nCSeq: 1\r\n\r\n", false},
	} {
		cuts := [][]string{{test.sent}, strings.Split(test.sent, "")}
		for i := 1; i < min(len(test.sent), 300); i++ {
			cuts = append(cuts, []string{test.sent[:i], test.sent[i:]})
		}
		for i, pieces := range cuts {
			read, answer := pass(t, s, ln, from, append(pieces, "what follows"))
			want := ""
			if test.passes {
				want = test.sent + "what follows"
			}
			if read != want || strings.HasPrefix(answer, "HTTP/1.1 400 ") == test.passes {
				t.Fatalf("%s, cut %d: the library reads %.300q, the client %q", test.name, i, read, answer)
			}
		}
	}
}

// pass sends pieces on a connection, one after the other has been read. It gives
// what the library reads of them, and what the client is answered.
func pass(t testing.TB, s *stream.Server, ln net.Listener, from offer, pieces []string) (read, answer string) {
	t.Helper()
	client, server := net.Pipe()
	from <- server
	c := accept(t, ln)
	if err := c.SetDeadline(time.Now().Add(patience)); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		for _, piece := range pieces {
			if _, err := io.WriteString(client, piece); err != nil {
				if !errors.Is(err, io.ErrClosedPipe) {
					t.Error(err)
				}
				return
			}
		}
	})
	wg.Go(func() {
		all, err := io.ReadAll(client)
		if err != nil {
			t.Error(err)
		}
		answer = string(all)
	})
	// As the library does: four bytes first.
	got := make([]byte, len(strings.Join(pieces, "")))
	n, err := io.ReadFull(c, got[:4])
	if err == nil {
		var more int
		more, err = io.ReadFull(c, got[4:])
		n += more
	}
	if open := s.Connections(); err != nil && open != 0 {
		t.Errorf("%d connections after a refusal", open)
	}
	closeIt(t, c)
	wg.Wait()
	return string(got[:n]), answer
}

func TestPlaceIsGivenBackOnce(t *testing.T) {
	s, ln, from := offered(t)
	defer closeIt(t, ln)
	var both []net.Conn
	for range 2 {
		client, server := net.Pipe()
		defer closeIt(t, client)
		from <- server
		both = append(both, accept(t, ln))
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { closeIt(t, both[0]) })
	}
	wg.Wait()
	if n := s.Connections(); n != 1 {
		t.Errorf("%d connections counted once one of two is closed, want 1", n)
	}
	closeIt(t, both[1])
}

// errTooManyFiles is what Accept gives a process that has no file descriptor left.
var errTooManyFiles = &net.OpError{Op: "accept", Net: "tcp", Err: os.NewSyscallError("accept4", syscall.EMFILE)}

func TestAcceptTriesAgain(t *testing.T) {
	told := func() (n int) {
		for _, line := range stream.Log.Of("") {
			if strings.Contains(line.Message, "accepted") {
				n++
			}
		}
		return n
	}
	synctest.Test(t, func(t *testing.T) {
		_, ln, from := offered(t)
		client, server := net.Pipe()
		defer closeIt(t, client)
		defer closeIt(t, server)
		before := told()
		for _, test := range []struct {
			errors int
			after  time.Duration
			lines  int
		}{
			{10, (5 + 10 + 20 + 40 + 80 + 160 + 320 + 640 + 1000 + 1000) * ms, 1},
			{1, 5 * ms, 1}, // the pauses begin again
			{15, (1275 + 7*1000) * ms, 2},
		} {
			for range test.errors {
				from <- errTooManyFiles
			}
			from <- server
			start := time.Now()
			accept(t, ln)
			if d := time.Since(start); d != test.after {
				t.Errorf("a connection %v after %d errors, want %v", d, test.errors, test.after)
			}
			if n := told() - before; n != test.lines {
				t.Errorf("%d lines in the log after %d more errors, want %d", n, test.errors, test.lines)
			}
		}

		for _, lasting := range []error{
			errors.New("broken"),
			&net.OpError{Op: "accept", Net: "tcp", Err: os.NewSyscallError("accept4", syscall.EBADF)},
		} {
			_, ln, from := offered(t)
			from <- lasting
			if _, err := ln.Accept(); !errors.Is(err, lasting) {
				t.Errorf("error %v, want %v, which does not pass", err, lasting)
			}
			closeIt(t, ln)
		}

		for range 20 {
			from <- errTooManyFiles
		}
		ended := make(chan error, 1)
		go func() {
			_, err := ln.Accept()
			ended <- err
		}()
		time.Sleep(5 * time.Second) // in a pause of a second
		closeIt(t, ln)
		synctest.Wait()
		select {
		case err := <-ended:
			if !errors.Is(err, net.ErrClosed) {
				t.Errorf("error %v once it is closed", err)
			}
		default:
			t.Error("Close does not end the pause")
			<-ended
		}
	})
}

// late is a listener whose Accept returns some time after Close.
type late struct {
	offer
	returns chan struct{}
}

func (l late) Accept() (net.Conn, error) {
	defer func() { <-l.returns }()
	return l.offer.Accept()
}

// Nothing of the listener is left when Close returns.
func TestCloseWaitsForAccept(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := stream.New(stream.Options{Host: "127.0.0.1"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		from := late{make(offer), make(chan struct{})}
		ln := s.Listener(from)
		closed := make(chan struct{})
		go func() {
			closeIt(t, ln)
			close(closed)
		}()
		synctest.Wait()
		select {
		case <-closed:
			t.Error("Close returns before Accept")
		default:
		}
		close(from.returns)
		<-closed
	})
}

// Close ends the wait of accept for the library, with a connection of the port of RTSP.
func TestCloseWithOneThatWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, ln, from := offered(t)
		client, server := net.Pipe()
		defer closeIt(t, client)
		from <- server
		synctest.Wait()
		if n := s.Connections(); n != 1 {
			t.Fatalf("%d connections wait with their place, want 1", n)
		}
		closed := make(chan struct{})
		go func() {
			closeIt(t, ln)
			close(closed)
		}()
		synctest.Wait()
		select {
		case <-closed:
		default:
			t.Fatal("Close waits for ever for the goroutine of accept, which waits for the library")
		}
		if n := s.Connections(); n != 0 {
			t.Errorf("%d connections once the listener is closed", n)
		}
	})
}

// short is a listener of a process that has too few file descriptors for a while.
type short struct {
	net.Listener
	errors atomic.Int32 // still to come
}

func (l *short) Accept() (net.Conn, error) {
	if l.errors.Add(-1) >= 0 {
		return nil, errTooManyFiles
	}
	return l.Listener.Accept()
}

func TestServerOutlivesAnErrorOfAccept(t *testing.T) {
	t.Parallel()
	with := open
	with.prepare = func(s *stream.Server) {
		s.SetListen(func(network, address string) (net.Listener, error) {
			ln, err := net.Listen(network, address)
			if err != nil {
				return nil, err
			}
			l := &short{Listener: ln}
			l.errors.Store(3)
			return l, nil
		})
	}
	source := newSource(t, builtin(t, "bars"), "")
	s := serve(t, with, source)
	dial(t, s).do(base.StatusOK, base.Describe, s.url(source, sd), nil)
}

// A client may begin a request and stop there. The library sets how long it waits,
// and the end of the server ends the wait.
func TestFirstRequestThatDoesNotEnd(t *testing.T) {
	t.Parallel()
	source := newSource(t, builtin(t, "bars"), "")
	with := open
	with.prepare = func(s *stream.Server) { s.SetIdleTimeout(200 * ms) }
	starts := []string{"", "GE", "GET ", "GET / HTTP/1.1\r\nHost: lab\r\n", strings.TrimSuffix(tunnelPost, "\n")}
	begin := func(s *server) (all []*raw) {
		for _, start := range starts {
			r := dial(t, s)
			send(t, r.Conn, start)
			all = append(all, r)
		}
		return all
	}
	s := serve(t, with, source)
	for _, r := range begin(s) {
		r.closed()
	}
	eventually(t, "every place given back", func() bool { return s.Connections() == 0 && s.Newcomers() == 0 })

	s = serve(t, open, source)
	all := begin(s)
	eventually(t, "every connection counted", func() bool { return s.Newcomers() == len(starts) })
	s.Close()
	for _, r := range all {
		r.closed()
	}
	if n := s.Connections(); n != 0 {
		t.Errorf("%d connections once the server is closed", n)
	}
}

// encoded is how a client writes in a tunnel.
type encoded struct{ io.Writer }

func (e encoded) Write(p []byte) (int, error) {
	_, err := io.WriteString(e.Writer, base64.StdEncoding.EncodeToString(p))
	return len(p), err
}

// openTunnel sends the two requests of a tunnel, and what the client then has to
// say, in pieces. The first of the two connections makes requests in the tunnel.
func openTunnel(t testing.TB, s *server, cut func(string) []string, body string) (get, post *raw) {
	t.Helper()
	return joined(t, s, s, cut(tunnelGet), cut(tunnelPost+body))
}

// joined is openTunnel for two requests in pieces, each sent to a port of its own.
func joined(t testing.TB, toGet, toPost *server, asksGet, asksPost []string) (get, post *raw) {
	t.Helper()
	get, post = dial(t, toGet), dial(t, toPost)
	join(t, get, post, asksGet, asksPost)
	return get, post
}

// join makes a tunnel of two connections.
func join(t testing.TB, get, post *raw, asksGet, asksPost []string) {
	t.Helper()
	send(t, get.Conn, asksGet...)
	in := bufio.NewReader(get.Conn)
	res, err := http.ReadResponse(in, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusOK { // its body is the tunnel, and is not closed
		t.Fatalf("status %d for the GET of a tunnel", res.StatusCode)
	}
	get.conn = conn.NewConn(in, encoded{post.Conn})
	send(t, post.Conn, asksPost...)
}

func whole(text string) []string { return []string{text} }

// ways are those by which a client is connected: to read from, and to write to. One of each
// may be there at once: the tunnels have two names.
var ways = map[string]func(testing.TB, *server) (*raw, io.Writer){
	"TCP":  func(t testing.TB, s *server) (*raw, io.Writer) { r := dial(t, s); return r, r.Conn },
	"HTTP": func(t testing.TB, s *server) (*raw, io.Writer) { return throughHTTP(t, s, "a1") },
	"HTTP by the web": func(t testing.TB, s *server) (*raw, io.Writer) {
		return throughHTTP(t, front(t, s), "b2")
	},
}

func throughHTTP(t testing.TB, s *server, name string) (*raw, io.Writer) {
	t.Helper()
	get, post := joined(t, s, s, whole(called(name, tunnelGet)), whole(called(name, tunnelPost)))
	return get, encoded{post.Conn}
}

// kilobyte is a request of 1 KB for a stream, without a login.
func kilobyte(s *server, source stream.Source, method base.Method) string {
	request := fmt.Sprintf("%s rtsp://%s/%s/%s RTSP/1.0\r\nCSeq: 1\r\nX-Padding: ",
		method, s.host, source.Camera.Name(), sd)
	return request + strings.Repeat("x", 1<<10-len(request)-4) + "\r\n\r\n"
}

// answered sends a request a number of times, each once the last one is answered.
func answered(t testing.TB, r *raw, to io.Writer, request string, times int, status base.StatusCode) {
	t.Helper()
	for n := range times {
		send(t, to, request)
		if res, err := r.conn.ReadResponse(); err != nil || res.StatusCode != status {
			t.Fatalf("after %d requests: %v, %v, want status %d", n, res, err, status)
		}
	}
}

// Who does not log in may send 16 KB, in however many requests.
func TestBoundWithoutLogin(t *testing.T) {
	t.Parallel()
	source := newSource(t, builtin(t, "bars"), "")
	s := serve(t, setting{}, source)
	// Requests of 1 KB. In a tunnel they are of 1368 bytes, and the POST came before.
	const inTunnel = 11
	for way, most := range map[string]int{"TCP": 16, "HTTP": inTunnel, "HTTP by the web": inTunnel} {
		for method, status := range map[base.Method]base.StatusCode{
			base.Options: base.StatusOK, base.Describe: base.StatusUnauthorized,
		} {
			t.Run(string(method)+" by "+way, func(t *testing.T) { // not parallel: tunnels have the same cookie
				r, to := ways[way](t, s)
				request := kilobyte(s, source, method)
				answered(t, r, to, request, most, status)
				send(t, to, request)
				r.closed()
			})
		}
	}
	// What comes along with the head of the POST counts as well.
	for name, port := range map[string]*server{"RTSP": s, "the web": front(t, s)} {
		t.Run("with the POST, by the port of "+name, func(t *testing.T) {
			request := kilobyte(s, source, base.Options)
			r, post := openTunnel(t, port, whole, base64.StdEncoding.EncodeToString([]byte(request)))
			if res, err := r.conn.ReadResponse(); err != nil || res.StatusCode != base.StatusOK {
				t.Fatalf("the first request has the answer %v, %v", res, err)
			}
			answered(t, r, encoded{post.Conn}, request, inTunnel-1, base.StatusOK)
			send(t, encoded{post.Conn}, request)
			r.closed()
		})
	}
}

// A login starts the count again, and does not end the bound.
func TestBoundAfterALogin(t *testing.T) {
	t.Parallel()
	source := newSource(t, builtin(t, "bars"), "")
	s := serve(t, setting{}, source)
	address := s.url(source, sd)
	r := dial(t, s)
	r.authenticate(address, admin.Name, password)
	r.do(base.StatusOK, base.Describe, address, nil)
	request := kilobyte(s, source, base.Options)
	answered(t, r, r.Conn, request, 16, base.StatusOK)
	send(t, r.Conn, request)
	r.closed()
}

// goesOn has a client log in, ask for a stream again and again, then play it and send
// the reports of a long session: those of ffmpeg are 0.5% of what it receives, hundreds
// of KB a minute.
func goesOn(t *testing.T, r *raw, to io.Writer, address string, requests, reports int) {
	t.Helper()
	r.authenticate(address, admin.Name, password)
	for range requests {
		r.do(base.StatusOK, base.Describe, address, nil)
	}
	r.setup(base.StatusOK, address, 0)
	r.do(base.StatusOK, base.Play, address, nil)
	// One more login does not bring the bound back.
	r.do(base.StatusOK, base.Describe, address, nil)
	report := "$\x01\x00\x20\x81\xc9\x00\x07" + strings.Repeat("\x00", 28)
	send(t, to, strings.Repeat(report, reports/len(report)+1))
	r.do(base.StatusOK, base.GetParameter, address, nil)
	r.frame(0)
}

// The bound is for what comes between two requests with a login, and ends with PLAY.
func TestNoBoundForAViewer(t *testing.T) {
	t.Parallel()
	source := newSource(t, builtin(t, "bars"), "")
	s := serve(t, setting{}, source)
	for way, requests := range map[string]int{"TCP": 1000, "HTTP": 100, "HTTP by the web": 100} {
		t.Run(way, func(t *testing.T) {
			t.Parallel()
			r, to := ways[way](t, s)
			goesOn(t, r, to, s.url(source, sd), requests, 1<<20)
		})
	}
}

// onePort is a listener whose clients all come from one port, as two do for a moment
// when a client is back before the end of its last connection has been seen.
type onePort struct{ net.Listener }

type fromOnePort struct {
	net.Conn
	address *net.TCPAddr
}

func (c fromOnePort) RemoteAddr() net.Addr { return c.address }

func (l onePort) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	return fromOnePort{c, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5000}}, err
}

// A login counts for the connection that it came by, and for no other of its address.
func TestClientsFromOnePort(t *testing.T) {
	t.Parallel()
	source := newSource(t, builtin(t, "bars"), "")
	s := serve(t, setting{prepare: func(s *stream.Server) {
		s.SetListen(func(network, address string) (net.Listener, error) {
			ln, err := net.Listen(network, address)
			return onePort{ln}, err
		})
	}}, source)
	var others []*raw
	for range 20 {
		others = append(others, dial(t, s))
	}
	r := dial(t, s)
	eventually(t, "every connection counted", func() bool { return s.Connections() == len(others)+1 })
	for _, other := range others[:10] {
		closeIt(t, other.Conn)
	}
	eventually(t, "half of the others closed", func() bool { return s.Connections() == len(others)/2+1 })
	// Neither a login nor a PLAY of one frees another: what that one sent before counts
	// with what it sends after, and the seventeenth KB closes it.
	other := others[len(others)-1]
	request := kilobyte(s, source, base.Options)
	answered(t, other, other.Conn, request, 16, base.StatusOK)
	goesOn(t, r, r.Conn, s.url(source, sd), 100, 32<<10)
	send(t, other.Conn, request)
	other.closed()
}

func TestTunnelInPieces(t *testing.T) {
	t.Parallel()
	source := newSource(t, builtin(t, "bars"), "")
	s := serve(t, open, source)
	request := func(n int) string {
		return base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "DESCRIBE %s RTSP/1.0\r\nCSeq: %d\r\n\r\n",
			s.url(source, sd), n))
	}
	ports := map[string]*server{"RTSP": s, "the web": front(t, s)}
	for name, cut := range map[string]func(string) []string{
		"one write":    func(text string) []string { return []string{text} },
		"byte by byte": func(text string) []string { return strings.Split(text, "") },
		"the first bytes of the body with the request": func(text string) []string {
			at := min(len(text), len(tunnelPost)+7)
			return []string{text[:at], text[at:]}
		},
	} {
		for of, port := range ports {
			t.Run(name+", by the port of "+of, func(t *testing.T) {
				get, post := openTunnel(t, port, cut, request(1))
				for n := 1; n <= 2; n++ {
					res, err := get.conn.ReadResponse()
					if err != nil {
						t.Fatal(err)
					}
					if got := res.Header["CSeq"]; res.StatusCode != base.StatusOK || len(got) != 1 || got[0] != fmt.Sprint(n) {
						t.Errorf("status %d for request %v, want 200 for %d", res.StatusCode, got, n)
					}
					if n == 1 {
						send(t, post.Conn, cut(request(2))...)
					}
				}
				closeIt(t, get.Conn)
				closeIt(t, post.Conn)
				eventually(t, "the two places given back", func() bool { return s.Connections() == 0 && s.Newcomers() == 0 })
			})
		}
	}
}

// FuzzServer sends anything to a server, from a client who has logged in and plays
// or from one who has not. Another client is then answered. A panic in a goroutine
// of the library ends the process.
func FuzzServer(f *testing.F) {
	source := newSource(f, builtin(f, "bars"), media.PCMU)
	with := setting{prepare: func(s *stream.Server) { s.SetIdleTimeout(time.Second) }}
	s := serve(f, with, source)
	address := s.url(source, sd)

	// In the seeds, for they change with each run.
	const url, session = "rtsp://h/c/p", "SESSION"
	request := func(method, path string, headers ...string) string {
		return method + " " + url + path + " RTSP/1.0\r\nCSeq: 9\r\n" + strings.Join(append(headers, "\r\n"), "\r\n")
	}
	its, tcp := "Session: "+session, "Transport: RTP/AVP/TCP;unicast;interleaved=2-3"
	login := `Authorization: Digest username="admin", realm="ipcam", nonce="n", uri="` + url + `", response="r"`
	for _, seed := range []struct {
		plays bool
		sent  string
	}{
		{false, upgrade + "x"},
		{false, upgrade},
		{false, tunnelGet},
		{false, tunnelPost + "T1BUSU9OUyAqIFJUU1AvMS4wDQpDU2VxOiAxDQoNCg=="},
		{false, request("DESCRIBE", "", login)},
		{false, request("SETUP", "/trackID=0", login, tcp)},
		{false, request("DESCRIBE", "", "Require: www.onvif.org/ver20/backchannel")},
		{false, request("DESCRIBE", "", "Content-Length: 131072") + "x"},
		{false, "OPTIONS * RTSP/1.0\r\nCSeq: 1\r\n\r\n"},
		{false, strings.Repeat("OPTIONS * RTSP/1.0\r\nCSeq: 1\r\n\r\n", 600)},
		{false, "RTSP/1.0 200 OK\r\nCSeq: 1\r\n\r\n"},
		{true, request("DESCRIBE", "")},
		{true, request("SETUP", "/trackID=1", its, tcp)},
		{true, request("PLAY", "", its, "Range: npt=0-")},
		{true, request("PAUSE", "", its)},
		{true, request("ANNOUNCE", "", "Content-Type: application/sdp", "Content-Length: 5") + "v=0\r\n"},
		{true, request("RECORD", "", its)},
		{true, request("GET_PARAMETER", "", its)},
		{true, request("SET_PARAMETER", "", its)},
		{true, request("TEARDOWN", "", its)},
		{true, "$\x01\x00\x08\x81\xc9\x00\x01\x00\x00\x00\x01" + request("OPTIONS", "", its) + "$\x09\x00\x01x"},
	} {
		f.Add(seed.plays, seed.sent)
	}
	f.Fuzz(func(t *testing.T, plays bool, sent string) {
		r := dial(t, s)
		if plays {
			r.authenticate(address, admin.Name, password)
			r.setup(base.StatusOK, address, 0)
			r.do(base.StatusOK, base.Play, address, nil)
			sent = strings.ReplaceAll(sent, session, r.session)
		}
		// The server may close it at any byte, or wait for more.
		if err := r.SetDeadline(time.Now().Add(20 * ms)); err != nil {
			t.Fatal(err)
		}
		_, err := io.WriteString(r, strings.ReplaceAll(sent, url, strings.Replace(address, "admin:"+password+"@", "", 1)))
		if err == nil {
			err = r.Conn.(*net.TCPConn).CloseWrite()
		}
		if err == nil {
			_, err = io.Copy(io.Discard, r)
		}
		if err != nil {
			t.Log(err)
		}
		closeIt(t, r)

		dial(t, s).do(base.StatusUnauthorized, base.Describe, address, nil)
	})
}
