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

package servicetest_test

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/service/servicetest"
	"github.com/ontavu/cams-mock/internal/soap"
	"github.com/ontavu/onvif/v2/event"
)

// bothWays runs a test in a bubble of testing/synctest, then out of one.
func bothWays(t *testing.T, test func(*testing.T)) {
	t.Run("in a bubble", func(t *testing.T) { synctest.Test(t, test) })
	t.Run("out of one", test)
}

type pulled struct {
	XMLName     xml.Name  `xml:"tev:PullMessagesResponse"`
	Current     time.Time `xml:"tev:CurrentTime"`
	Termination time.Time `xml:"tev:TerminationTime"`
}

// pulling is an event service whose PullMessages has nothing to give before wait returns,
// be it with an error.
func pulling(wait func(context.Context) error) soap.Service {
	return soap.Service{Namespace: ns.Event, Operations: map[string]soap.Operation{
		"PullMessages": {Access: soap.ReadMedia, Handle: func(ctx context.Context, _ *soap.Request) (any, error) {
			err := wait(ctx)
			return pulled{Current: time.Now().UTC(), Termination: time.Now().UTC()}, err
		}},
	}}
}

// waitFor is how an operation waits: until then, or until its client leaves.
func waitFor(d time.Duration) func(context.Context) error {
	return func(ctx context.Context) error {
		select {
		case <-time.After(d):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// echo is a device service whose GetHostname gives back the text of the request.
func echo() soap.Service {
	return soap.Service{Namespace: ns.Device, Operations: map[string]soap.Operation{
		"GetHostname": {Access: soap.ReadSystem, Handle: func(_ context.Context, r *soap.Request) (any, error) {
			var reply hostname
			reply.Information.Name = r.Body.Text()
			return reply, nil
		}},
	}}
}

// hostnameIn is the name in a reply of echo, and "" without one.
func hostnameIn(reply *servicetest.Reply) string {
	if reply.Body == nil {
		return ""
	}
	if name := reply.Body.FindElement("HostnameInformation/Name"); name != nil {
		return name.Text()
	}
	return ""
}

// In a bubble, what waits takes the time of its clock, to the nanosecond, and none of the
// wall's.
func TestTimeOfABubble(t *testing.T) {
	began := time.Now()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		at := func(what string, want time.Duration) {
			t.Helper()
			if got := time.Since(start); got != want {
				t.Errorf("%s: it is %v, want %v", what, got, want)
			}
		}
		server := servicetest.Serve(t, servicetest.Camera(t), pulling(waitFor(30*time.Second)), echo())
		pull := func() {
			t.Helper()
			if reply := server.Post(t, "viewer", "/onvif/event_service", "<tev:PullMessages/>"); reply.Status != http.StatusOK {
				t.Errorf("status %d: %s", reply.Status, reply.Raw)
			}
		}
		pull()
		at("after Post", 30*time.Second)
		if _, err := event.Call_PullMessages(t.Context(), server.Client(t, "viewer"), event.PullMessages{}); err != nil {
			t.Error(err)
		}
		at("after a call of Client", time.Minute)
		// While a connection is kept for the next request.
		time.Sleep(time.Hour)
		at("after Sleep", time.Hour+time.Minute)
		pull()
		at("after another Post", time.Hour+90*time.Second)
		if reply := server.Post(t, "viewer", "/", "<tds:GetHostname>a</tds:GetHostname>"); hostnameIn(reply) != "a" {
			t.Errorf("the reply is %s", reply.Raw)
		}
		at("after what does not wait", time.Hour+90*time.Second)
	})
	if took := time.Since(began); took > 20*time.Second {
		t.Errorf("it took %v", took)
	}
}

// A client that leaves is seen by the operation that it waits for.
func TestClientLeaves(t *testing.T) {
	bothWays(t, func(t *testing.T) {
		ctx, leave := context.WithCancel(t.Context())
		defer leave()
		seen := make(chan error, 1)
		server := servicetest.Serve(t, servicetest.Camera(t), pulling(func(ctx context.Context) error {
			leave()
			err := waitFor(20 * time.Second)(ctx)
			seen <- err
			return err
		}))
		if _, err := event.Call_PullMessages(ctx, server.Client(t, "viewer"), event.PullMessages{}); !errors.Is(err, context.Canceled) {
			t.Errorf("the call gives %v", err)
		}
		if err := <-seen; !errors.Is(err, context.Canceled) {
			t.Errorf("the operation ended with %v", err)
		}
	})
}

// A request that still waits when the test ends does not hold it, whatever its context.
func TestEndWhileARequestWaits(t *testing.T) {
	bothWays(t, func(t *testing.T) {
		start := time.Now()
		over := make(chan error, 1)
		t.Cleanup(func() { // after that of Serve
			if err := <-over; err == nil {
				t.Error("the call has a reply")
			}
			if took := time.Since(start); took > 5*time.Second {
				t.Errorf("it took %v", took)
			}
		})
		waiting := make(chan struct{})
		server := servicetest.Serve(t, servicetest.Camera(t), pulling(func(ctx context.Context) error {
			close(waiting)
			return waitFor(20 * time.Second)(ctx)
		}))
		client := server.Client(t, "viewer")
		go func() {
			_, err := event.Call_PullMessages(context.Background(), client, event.PullMessages{})
			over <- err
		}()
		<-waiting
	})
}

// A client that asks again and again, as a real one does, does not hold the end of a test
// either. The order in which Listen ends things is for one end in some thousands, of which
// this is but one: a call would come in after the others were cut, and be waited for.
func TestEndWhileAClientGoesOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var ended time.Time
		t.Cleanup(func() { // after that of Listen
			if took := time.Since(ended); took > time.Second {
				t.Errorf("the end of the test took %v", took)
			}
		})
		client := servicetest.Listen(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			t.Logf("the handler ends with %v", waitFor(3*time.Second)(r.Context()))
		}))
		go func() {
			for {
				response, err := client.Get("http://a.invalid")
				if err == nil {
					err = response.Body.Close()
				}
				if errors.Is(err, net.ErrClosed) {
					return
				}
			}
		}()
		synctest.Wait()
		ended = time.Now()
	})
}

// A handler that has not read its request is not told that the connection is closed, but
// that the test is over; and one that reads a request without end sees it cut.
func TestEndWhileABodyIsLeft(t *testing.T) {
	for name, wait := range map[string]func(*http.Request) error{
		"not read": func(r *http.Request) error {
			<-r.Context().Done()
			return r.Context().Err()
		},
		"without end": func(r *http.Request) error {
			_, err := io.Copy(io.Discard, r.Body)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			bothWays(t, func(t *testing.T) {
				over := make(chan struct{})
				body, end := io.Pipe()
				t.Cleanup(func() { // after that of Listen
					if err := end.Close(); err != nil {
						t.Error(err)
					}
					<-over
				})
				waiting := make(chan struct{})
				client := servicetest.Listen(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
					close(waiting)
					if err := wait(r); err == nil {
						t.Error("the request came to its end")
					}
				}))
				go func() {
					defer close(over)
					// It has an answer or an error, by what comes first.
					response, err := client.Post("http://a.invalid", "text/plain", body)
					if err == nil {
						err = response.Body.Close()
					}
					t.Logf("the call ends with %v", err)
				}()
				<-waiting
			})
		})
	}
}

// What calls the camera's clients back is served as a camera is, by the clock of a bubble,
// and each client reaches its own server, whatever the address.
func TestListen(t *testing.T) {
	bothWays(t, func(t *testing.T) {
		answering := func(name string) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("%s reads the request: %v", name, err)
				}
				time.Sleep(20 * time.Millisecond)
				if _, err := fmt.Fprintf(w, "%s: %s http://%s%s %s", name, r.Method, r.Host, r.URL, body); err != nil {
					t.Errorf("%s answers: %v", name, err)
				}
			})
		}
		one, other := servicetest.Listen(t, answering("one")), servicetest.Listen(t, answering("other"))
		start := time.Now()
		for _, tc := range []struct {
			client       *http.Client
			address, say string
		}{
			{one, "http://127.0.0.1:1/a?b=c", "one: POST http://127.0.0.1:1/a?b=c hello"},
			{other, "http://127.0.0.1:1/a?b=c", "other: POST http://127.0.0.1:1/a?b=c hello"},
			{one, "http://consumer.invalid/", "one: POST http://consumer.invalid/ hello"},
		} {
			response, err := tc.client.Post(tc.address, "text/plain", strings.NewReader("hello"))
			if err != nil {
				t.Fatal(err)
			}
			said, err := io.ReadAll(response.Body)
			if err := errors.Join(err, response.Body.Close()); err != nil {
				t.Fatal(err)
			}
			if string(said) != tc.say {
				t.Errorf("%s says %q, want %q", tc.address, said, tc.say)
			}
		}
		if took := time.Since(start); took < 60*time.Millisecond || took > 5*time.Second {
			t.Errorf("three answers of 20 ms took %v", took)
		}
	})
}

// Requests are served at once, and not one after the other: each waits for all.
func TestSeveralAtOnce(t *testing.T) {
	const requests = 8
	bothWays(t, func(t *testing.T) {
		var all sync.WaitGroup
		all.Add(requests)
		server := servicetest.Serve(t, servicetest.Camera(t), pulling(func(context.Context) error {
			all.Done()
			all.Wait()
			return nil
		}))
		client, results := server.Client(t, "viewer"), make(chan error, requests)
		for range requests {
			go func() {
				_, err := event.Call_PullMessages(t.Context(), client, event.PullMessages{})
				results <- err
			}()
		}
		for range requests {
			if err := <-results; err != nil {
				t.Error(err)
			}
		}
	})
}

func TestParallelSubtests(t *testing.T) {
	server := servicetest.Serve(t, servicetest.Camera(t), echo())
	for _, name := range []string{"a", "b", "c", "d"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for range 20 {
				if reply := server.Post(t, "viewer", "/", "<tds:GetHostname>"+name+"</tds:GetHostname>"); hostnameIn(reply) != name {
					t.Fatalf("the reply to %s is %s", name, reply.Raw)
				}
			}
		})
	}
}

// A body is of any length. One that is refused before its end closes the connection, and
// the next request has another.
func TestLongBodies(t *testing.T) {
	bothWays(t, func(t *testing.T) {
		server := servicetest.Serve(t, servicetest.Camera(t), echo())
		for _, size := range []int{200 << 10, 300 << 10, 1} {
			text := strings.Repeat("a", size)
			reply := server.Post(t, "viewer", "/", "<tds:GetHostname>"+text+"</tds:GetHostname>")
			if size > 256<<10 {
				if reply.Status != http.StatusRequestEntityTooLarge {
					t.Errorf("%d bytes: status %d", size, reply.Status)
				}
			} else if hostnameIn(reply) != text {
				t.Errorf("%d bytes: status %d, with %d bytes", size, reply.Status, len(reply.Raw))
			}
		}
	})
}

// A Cleanup may still ask, as to set back what a test has changed.
func TestPostInACleanup(t *testing.T) {
	bothWays(t, func(t *testing.T) {
		server := servicetest.Serve(t, servicetest.Camera(t), echo())
		t.Cleanup(func() {
			if reply := server.Post(t, "viewer", "/", "<tds:GetHostname>a</tds:GetHostname>"); hostnameIn(reply) != "a" {
				t.Errorf("the reply is %s", reply.Raw)
			}
		})
	})
}

// Once its test is over, a server is gone, and says so.
func TestServerStopsWithItsTest(t *testing.T) {
	var server *servicetest.Server
	t.Run("one", func(t *testing.T) {
		server = servicetest.Serve(t, servicetest.Camera(t), echo())
		server.Post(t, "viewer", "/", "<tds:GetHostname/>")
	})
	if server.URL != "http://camera.invalid" {
		t.Errorf("the server is at %s", server.URL)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for range 20 { // none is left to wait for a server that is no more
		if _, err := event.Call_PullMessages(ctx, server.Client(t, "viewer"), event.PullMessages{}); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("the call gives %v", err)
		}
	}
}
