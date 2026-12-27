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

package event_test

import (
	"compress/gzip"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ontavu/cams-mock/internal/service/event"
	"github.com/ontavu/cams-mock/internal/service/servicetest"
)

// network is where the client of the program connects to in a test, in place of the real one.
type network struct {
	client *http.Client
	open   atomic.Int64 // the connections that the client has not closed
	read   atomic.Int64 // how much it has read of them all
}

// connect gives the client of the program, whose connections are those of dial, or lead to
// the handler when it is nil.
func connect(t testing.TB, dial func(ctx context.Context, network, address string) (net.Conn, error), handler http.Handler) *network {
	t.Helper()
	if dial == nil {
		dial = servicetest.Listen(t, handler).Transport.(*http.Transport).DialContext
	}
	n := &network{}
	n.client = event.NewClientBy(func(ctx context.Context, network, address string) (net.Conn, error) {
		c, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		n.open.Add(1)
		return &conn{Conn: c, of: n}, nil
	})
	t.Cleanup(n.client.CloseIdleConnections)
	return n
}

type conn struct {
	net.Conn
	of     *network
	closed atomic.Bool
}

func (c *conn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.of.read.Add(int64(n))
	return n, err
}

func (c *conn) Close() error {
	if !c.closed.Swap(true) {
		c.of.open.Add(-1)
	}
	return c.Conn.Close()
}

// hijack is a consumer that writes what it likes in place of an answer, and then says
// nothing until the client leaves.
func hijack(t testing.TB, write func(io.Writer) error) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		c, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("take the connection: %v", err)
			return
		}
		defer c.Close()
		if err = write(c); err == nil {
			_, err = io.Copy(io.Discard, c)
		}
		if err != nil && !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("the connection of a consumer: %v", err)
		}
	}
}

// repeat writes a text again and again: the end is there for a test that fails.
func repeat(text string) func(io.Writer) error {
	return func(w io.Writer) error {
		for sent := 0; sent < 16<<20; sent += len(text) {
			if _, err := io.WriteString(w, text); err != nil {
				return err
			}
		}
		return nil
	}
}

// Whatever a consumer answers, no more of it is read than a bound: 16 KB before its body,
// whose call fails when there is more, and 64 KB of the body, for which net/http may read
// 256 KB more, to keep the connection.
func TestLongAnswers(t *testing.T) {
	const header, body = 16 << 10, (64 + 256 + 16) << 10
	long := func(size int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Long", strings.Repeat("a", size))
			w.WriteHeader(http.StatusNoContent)
		}
	}
	var empty strings.Builder // a file of gzip with nothing in it, that others may follow
	if err := gzip.NewWriter(&empty).Close(); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		answer http.HandlerFunc
		most   int64
		fails  bool
	}{
		"15 KB of headers": {long(15 << 10), header, false},
		"1 MB of headers":  {long(1 << 20), header, true},
		"headers without end": {hijack(t, func(w io.Writer) error {
			if _, err := io.WriteString(w, "HTTP/1.1 200 OK\r\n"); err != nil {
				return err
			}
			return repeat("X-Long: a\r\n")(w)
		}), header, true},
		"hints without end": {hijack(t, repeat("HTTP/1.1 103 Early Hints\r\nLink: </a>\r\n\r\n")), header, true},
		"a body without end": {func(w http.ResponseWriter, _ *http.Request) {
			if repeat(strings.Repeat("a", 1<<10))(w) == nil {
				t.Error("an answer is read to its end")
			}
		}, body, false},
		// What is read is counted once it is decompressed: here, nothing.
		"a body without end that says nothing": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Encoding", "gzip")
			if repeat(empty.String())(w) == nil {
				t.Error("an answer is read to its end")
			}
		}, body, false},
	} {
		t.Run(name, func(t *testing.T) {
			inABubble(t, func(t *testing.T, l *lab) {
				n := connect(t, nil, tc.answer)
				l.server = servicetest.Serve(t, l.cam, event.New(l.cam, l.broker, n.client)...)
				logged.lines(t, "")
				l.subscriptionPath(t, subscribeTo(consumerURL))
				time.Sleep(time.Second) // which has one notification
				if read := n.read.Load(); read == 0 || read > tc.most {
					t.Errorf("%d bytes are read, want %d at most", read, tc.most)
				}
				if failed := len(logged.lines(t, "events not delivered")); failed != map[bool]int{true: 1, false: 0}[tc.fails] {
					t.Errorf("%d calls have failed, want one: %t", failed, tc.fails)
				}
			})
		})
	}
}

// ask sends a request to an address, and gives what goes wrong.
func (n *network) ask(ctx context.Context, address string) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, address, nil)
	if err != nil {
		return err
	}
	response, err := n.client.Do(request)
	if err != nil {
		return err
	}
	return response.Body.Close()
}

// A connection is not there after five seconds: the call fails. One that a call has left is
// not waited for any more: a client that subscribes and unsubscribes without end leaves none
// behind.
func TestConsumerThatIsNotThere(t *testing.T) {
	for left, want := range map[time.Duration]time.Duration{time.Second: time.Second, time.Minute: 5 * time.Second} {
		for _, address := range []string{"http://consumer.invalid/", "https://consumer.invalid/"} {
			t.Run(fmt.Sprintf("%s for %v", address, left), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					began := time.Now()
					var gaveUp time.Duration
					n := connect(t, func(ctx context.Context, _, _ string) (net.Conn, error) {
						<-ctx.Done()
						gaveUp = time.Since(began)
						return nil, ctx.Err()
					}, nil)
					ctx, cancel := context.WithTimeout(t.Context(), left)
					defer cancel()
					if err := n.ask(ctx, address); !errors.Is(err, context.DeadlineExceeded) {
						t.Errorf("the call gives %v", err)
					}
					took := time.Since(began)
					synctest.Wait()
					if took != want || gaveUp != want {
						t.Errorf("the call is over after %v, and what opens its connection after %v: want %v", took, gaveUp, want)
					}
				})
			})
		}
	}
}

// So it is with the handshake of TLS, which offers no HTTP/2. The connection is a real one,
// for the client to open it as it does in the program.
func TestHandshakeWithoutEnd(t *testing.T) {
	consumer, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer consumer.Close()
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	var offered []string
	ended := make(chan error, 1)
	go func() {
		c, err := consumer.Accept()
		if err != nil {
			ended <- err
			return
		}
		defer c.Close()
		if err := c.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
			t.Error(err)
		}
		ended <- tls.Server(c, &tls.Config{GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			offered = hello.SupportedProtos
			leave()
			_, err := io.Copy(io.Discard, c) // until the client has closed it
			return nil, errors.Join(err, io.EOF)
		}}).Handshake()
	}()
	n := &network{client: event.NewClient()}
	began := time.Now()
	if err := n.ask(ctx, "https://"+consumer.Addr().String()); !errors.Is(err, context.Canceled) {
		t.Errorf("the call gives %v", err)
	}
	if err := <-ended; !errors.Is(err, io.EOF) {
		t.Errorf("the consumer has %v", err)
	}
	if took := time.Since(began); took > 4*time.Second {
		t.Errorf("the handshake goes on for %v, once the call is over", took)
	}
	if slices.Contains(offered, "h2") {
		t.Errorf("the client offers %q", offered)
	}
}

// A consumer is called straight, whatever proxy the environment has. net/http reads that once
// for the process, so a test that sets one would only hold when it comes first.
func TestNoProxy(t *testing.T) {
	if event.HasProxy(event.NewClient()) {
		t.Error("the client looks for a proxy")
	}
}

// The connections that wait for a next call are 32 for a consumer and 320 in all, and are
// closed after 30 seconds. All the subscriptions of 32 cameras may call at once: each call
// has its answer, though net/http closes a connection over that number, be it one whose
// answer is about to be given.
func TestIdleConnections(t *testing.T) {
	one := func(int) string { return "consumer.invalid" }
	each := func(i int) string { return strconv.Itoa(i) + ".consumer.invalid" }
	for name, tc := range map[string]struct {
		calls int
		host  func(i int) string
		lasts time.Duration // of a call; they all begin at once, unless it is 0
		kept  int64
	}{
		"one consumer":         {100, one, time.Second, 32},
		"as many as the calls": {320, each, time.Second, 320},
		"one after the other":  {400, each, 0, 320},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := connect(t, nil, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					time.Sleep(tc.lasts)
					w.WriteHeader(http.StatusNoContent)
				}))
				var all sync.WaitGroup
				for i := range tc.calls {
					all.Go(func() {
						if err := n.ask(t.Context(), "http://"+tc.host(i)+"/"); err != nil {
							t.Error(err)
						}
					})
					if tc.lasts == 0 {
						all.Wait()
					}
				}
				all.Wait()
				synctest.Wait()
				if open := n.open.Load(); open != tc.kept {
					t.Errorf("%d connections are kept, want %d", open, tc.kept)
				}
				time.Sleep(29 * time.Second)
				if open := n.open.Load(); open != tc.kept {
					t.Errorf("%d connections are kept for 29 seconds, want %d", open, tc.kept)
				}
				time.Sleep(time.Second)
				synctest.Wait()
				if open := n.open.Load(); open != 0 {
					t.Errorf("%d connections are open after 30 seconds", open)
				}
			})
		})
	}
}
