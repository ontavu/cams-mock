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
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/beevik/etree"
	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/cams-mock/internal/events"
	"github.com/ontavu/cams-mock/internal/service/device"
	"github.com/ontavu/cams-mock/internal/service/event"
	"github.com/ontavu/cams-mock/internal/service/servicetest"
	"github.com/ontavu/cams-mock/internal/soap"
)

// subscribeTo is a Subscribe for the consumer at an address.
func subscribeTo(address string) string {
	return "<wsnt:Subscribe><wsnt:ConsumerReference><wsa:Address>" + address + "</wsa:Address></wsnt:ConsumerReference></wsnt:Subscribe>"
}

// notification is a request that a consumer has received.
type notification struct {
	method, url, contentType string
	raw                      []byte
}

// consumer is what notifications are sent to. It keeps them all, and answers 204, or as it
// is told.
type consumer struct {
	t      testing.TB
	answer http.HandlerFunc

	mu  sync.Mutex
	all []notification
}

func (c *consumer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		c.t.Errorf("a notification is cut: %v", err)
	}
	keep(c.t, raw)
	c.mu.Lock()
	c.all = append(c.all, notification{r.Method, "http://" + r.Host + r.URL.String(), r.Header.Get("Content-Type"), raw})
	c.mu.Unlock()
	if c.answer == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	c.answer(w, r)
}

// received is what has come since the last time, once all that is going on waits.
func (c *consumer) received() []notification {
	synctest.Wait()
	c.mu.Lock()
	defer c.mu.Unlock()
	all := c.all
	c.all = nil
	return all
}

// keep writes a notification where servicetest writes the replies, for the tool that knows
// the schemas.
func keep(t testing.TB, raw []byte) {
	directory := os.Getenv("SERVICETEST_DIR")
	for i := 1; directory != ""; i++ {
		name := fmt.Sprintf("%s-notify-%d.xml", strings.ReplaceAll(t.Name(), "/", "_"), i)
		file, err := os.OpenFile(filepath.Join(directory, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err == nil {
			_, err = file.Write(raw)
			err = errors.Join(err, file.Close())
		}
		if err != nil {
			t.Errorf("keep a notification: %v", err)
		}
		return
	}
}

// envelope reads a notification as servicetest does a reply.
func (n notification) envelope(t testing.TB) *servicetest.Reply {
	t.Helper()
	doc := etree.NewDocument()
	doc.ReadSettings.ValidateInput = true
	if err := doc.ReadFromBytes(n.raw); err != nil {
		t.Fatalf("%v: %s", err, n.raw)
	}
	body := doc.FindElement("Envelope/Body")
	if body == nil || len(body.ChildElements()) != 1 {
		t.Fatalf("want an envelope with one element in its Body: %s", n.raw)
	}
	return &servicetest.Reply{Raw: n.raw, Body: body.ChildElements()[0]}
}

// tree is that of the whole envelope, without the declarations of its prefixes.
func (n notification) tree(t testing.TB) string {
	t.Helper()
	return stripped(treeOf(&servicetest.Reply{Body: n.envelope(t).Body.Parent().Parent()}))
}

func messageID(envelope *servicetest.Reply) string {
	return soap.Text(envelope.Body, "../../Header/MessageID")
}

// notifyTree is that of a Notify for the consumer at an address.
func notifyTree(to string, messages ...string) string {
	return nest("s:Envelope", nest("s:Header",
		"wsa:Action \""+notifyAction+"\"\nwsa:MessageID \"urn:uuid:ID\"\nwsa:To \""+to+"\"\n"),
		nest("s:Body", nest("wsnt:Notify", messages...)))
}

// notifies fails the test unless the consumer has received one notification since the last
// time, with these messages.
func (l *lab) notifies(t testing.TB, want ...string) {
	t.Helper()
	var got []string
	all := l.consumer.received()
	for _, n := range all {
		got = append(got, messagesOf(n.envelope(t))...)
	}
	if len(all) != 1 || !slices.Equal(got, want) {
		t.Errorf("%d notifications have\n\t%s\nwant\n\t%s", len(all), strings.Join(got, "\n\t"), strings.Join(want, "\n\t"))
	}
}

// log keeps the lines of the log, for a test to look at those of its bubble.
type log struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (l *log) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

var logged log

func TestMain(m *testing.M) {
	utils.Logger = utils.Logger.Output(&logged)
	os.Exit(m.Run())
}

// lines are those of the log that have a text in them, since the last time; the log is
// then empty.
func (l *log) lines(t testing.TB, having string) []map[string]any {
	t.Helper()
	synctest.Wait()
	l.mu.Lock()
	defer l.mu.Unlock()
	var all []map[string]any
	for text := range strings.Lines(l.text.String()) {
		if strings.Contains(text, having) {
			var line map[string]any
			if err := json.Unmarshal([]byte(text), &line); err != nil {
				t.Fatalf("the log has %q: %v", text, err)
			}
			all = append(all, line)
		}
	}
	l.text.Reset()
	return all
}

// A consumer is sent the state of the alarm, then what happens, each in a Notify of SOAP
// 1.2, whole.
func TestNotify(t *testing.T) {
	inABubble(t, func(t *testing.T, l *lab) {
		l.subscriptionPath(t, subscribeTo(consumerURL))
		all := l.consumer.received()
		if len(all) != 1 {
			t.Fatalf("%d notifications come at once, want the state of the alarm", len(all))
		}
		first := all[0]
		if want := `application/soap+xml; charset=utf-8; action="` + notifyAction + `"`; first.method != http.MethodPost ||
			first.url != consumerURL || first.contentType != want {
			t.Errorf("it is a %s to %s of %s, want %s", first.method, first.url, first.contentType, want)
		}
		envelope := first.envelope(t)
		if got, want := first.tree(t), notifyTree(consumerURL, alarm(began, "Initialized", "true")); got != want {
			t.Errorf("the notification is\n%swant\n%s", got, want)
		}
		time.Sleep(3 * time.Second)
		second := l.consumer.received()
		if len(second) != 1 {
			t.Fatalf("%d notifications come for a crossing", len(second))
		}
		crossing := second[0].envelope(t)
		if got, want := messagesOf(crossing), "2010-06-01T12:00:02.000Z Crossed ObjectId="+l.object(t, 2*time.Second); !slices.Equal(got, []string{want}) {
			t.Errorf("the second has %q, want %q", got, want)
		}
		if messageID(envelope) == messageID(crossing) {
			t.Errorf("both have the identifier %s", messageID(crossing))
		}
		time.Sleep(time.Second)
		l.notifies(t, "2010-06-01T12:00:04.000Z MotionAlarm Changed State=false")
	})
}

// stripped is a tree without the declarations of the prefixes of the envelope.
func stripped(tree string) string {
	first, rest, _ := strings.Cut(tree, "\n")
	name, _, _ := strings.Cut(first, " xmlns:")
	return name + "\n" + rest
}

// A reply and a Notify that have several messages say each with its own items: here those
// of the alarm, and of a crossing, which has others.
func TestSeveralMessages(t *testing.T) {
	inABubble(t, func(t *testing.T, l *lab) {
		l.consumer.answer = func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(4500 * time.Millisecond)
			w.WriteHeader(http.StatusNoContent)
		}
		manager := l.subscriptionPath(t, createPullPoint)
		l.subscriptionPath(t, subscribeTo(consumerURL))
		time.Sleep(5 * time.Second)
		crossing := crossed("2010-06-01T12:00:02.000Z", l.object(t, 2*time.Second))
		over := alarm("2010-06-01T12:00:04.000Z", "Changed", "false")
		l.answers(t, manager, pull("PT1M", 9), "http://www.onvif.org/ver10/events/wsdl/PullPointSubscription/PullMessagesResponse",
			nest("tev:PullMessagesResponse", "tev:CurrentTime \"2010-06-01T12:00:05.000Z\"\ntev:TerminationTime \"2010-06-01T12:01:05.000Z\"\n",
				alarm(began, "Initialized", "true"), crossing, over))

		// The consumer had the state at once, and the rest when it was done with that.
		all := l.consumer.received()
		if len(all) != 2 {
			t.Fatalf("%d notifications have come, want 2", len(all))
		}
		if got, want := all[1].tree(t), notifyTree(consumerURL, crossing, over); got != want {
			t.Errorf("the second notification is\n%swant\n%s", got, want)
		}
	})
}

// Each consumer of a camera is sent its events at its own address, which the wsa:To of
// each Notify has, by a message of its own.
func TestTwoConsumers(t *testing.T) {
	inABubble(t, func(t *testing.T, l *lab) {
		const other = "http://other.invalid/events"
		l.subscriptionPath(t, subscribeTo(consumerURL))
		l.subscriptionPath(t, subscribeTo(other))
		notified := func(message string) {
			t.Helper()
			got := map[string]string{} // by where it was sent, in no order
			ids := map[string]bool{}
			all := l.consumer.received()
			for _, n := range all {
				got[n.url] = n.tree(t)
				ids[messageID(n.envelope(t))] = true
			}
			if len(ids) != len(all) {
				t.Errorf("%d notifications have the identifiers %v", len(all), ids)
			}
			want := map[string]string{consumerURL: notifyTree(consumerURL, message), other: notifyTree(other, message)}
			if len(all) != len(want) || !maps.Equal(got, want) {
				t.Errorf("%d notifications are\n%v\nwant\n%v", len(all), got, want)
			}
		}
		notified(alarm(began, "Initialized", "true"))
		time.Sleep(3 * time.Second)
		notified(crossed("2010-06-01T12:00:02.000Z", l.object(t, 2*time.Second)))
	})
}

// What has come while a consumer was slow goes in one Notify, and SetSynchronizationPoint
// and Unsubscribe are for a consumer too. Its events are not to be pulled.
func TestSlowConsumer(t *testing.T) {
	inABubble(t, func(t *testing.T, l *lab) {
		l.consumer.answer = func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(4500 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
		}
		manager := l.subscriptionPath(t, subscribeTo(consumerURL))
		l.notifies(t, began+" MotionAlarm Initialized State=true")
		l.refuses(t, manager, pull("PT0S", 1), "wsnt:UnableToGetMessagesFault", "taken already")
		time.Sleep(5 * time.Second)
		l.notifies(t, "2010-06-01T12:00:02.000Z Crossed ObjectId="+l.object(t, 2*time.Second),
			"2010-06-01T12:00:04.000Z MotionAlarm Changed State=false")
		l.answers(t, manager, "<tev:SetSynchronizationPoint/>",
			"http://www.onvif.org/ver10/events/wsdl/PullPointSubscription/SetSynchronizationPointResponse", "tev:SetSynchronizationPointResponse\n")
		time.Sleep(4 * time.Second)
		l.notifies(t, "2010-06-01T12:00:05.000Z MotionAlarm Initialized State=false")
		if reply := l.server.Post(t, "viewer", manager, "<wsnt:Unsubscribe/>"); reply.Status != http.StatusOK {
			t.Errorf("Unsubscribe is answered %s", reply.Raw)
		}
		time.Sleep(20 * time.Second)
		if all := l.consumer.received(); len(all) > 0 {
			t.Errorf("%d notifications come after the end", len(all))
		}
	})
}

// The address of a consumer is that of a server of HTTP, and holds no login. The fault does
// not say it again.
func TestConsumerAddress(t *testing.T) {
	longest := "http://a.invalid/" + strings.Repeat("a", 1024-len("http://a.invalid/"))
	for address, good := range map[string]bool{
		consumerURL:                       true,
		"https://a.invalid":               true,
		"HTTP://192.0.2.1:80/a?b=c":       true,
		"http://[2001:db8::1]/a":          true,
		" \n http://a.invalid/ \t":        true,
		longest:                           true,
		longest + "a":                     false,
		"":                                false,
		"a.invalid":                       false,
		"/notify":                         false,
		"//a.invalid/notify":              false,
		"http:":                           false,
		"http:a.invalid":                  false,
		"http:///notify":                  false,
		"http://:80/notify":               false,
		"http://a.invalid:port/":          false,
		"file:///etc/passwd":              false,
		"file://a.invalid/etc/passwd":     false,
		"ftp://a.invalid/":                false,
		"unix://a.invalid/":               false,
		"http://viewer@a.invalid/":        false,
		"http://viewer:5ecret@a.invalid/": false,
		"http://@a.invalid/":              false,
		"http://viewer:5ecret@%zz/":       false,

		// WS-Addressing keeps these two for itself, and them alone.
		"http://www.w3.org/2005/08/addressing/anonymous":  false,
		" http://www.w3.org/2005/08/addressing/none\n":    false,
		"http://www.w3.org/2005/08/addressing/anonymous/": true,
		"http://www.w3.org/2005/08/addressing/none?a":     true,
		"https://www.w3.org/2005/08/addressing/anonymous": true,
		"http://www.w3.org/2005/08/addressing/nonesuch":   true,
	} {
		t.Run(address[max(0, len(address)-40):], func(t *testing.T) {
			inABubble(t, func(t *testing.T, l *lab) {
				if good {
					l.subscriptionPath(t, subscribeTo(address))
					return
				}
				l.refuses(t, path, subscribeTo(address), createFailed, "want a whole URL of http or https")
				if reply := l.server.Post(t, "viewer", path, subscribeTo(address)); bytes.Contains(reply.Raw, []byte("5ecret")) {
					t.Errorf("the reply is %s", reply.Raw)
				}
				if n := l.room(t); n != events.MaxSubscriptions {
					t.Errorf("there is room for %d subscriptions", n)
				}
			})
		})
	}
}

// endless is what a consumer answers without end: the end is there for a test that fails.
type endless struct{ read int }

func (e *endless) Read(p []byte) (int, error) {
	if e.read > 16<<20 {
		return 0, io.EOF
	}
	e.read += len(p)
	return copy(p, bytes.Repeat([]byte("a"), len(p))), nil
}

func (e *endless) Close() error { return nil }

// transport is an http.RoundTripper made of a function.
type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A consumer that fails five times in a row loses its subscription: one that answers with an
// error, sends elsewhere, or takes over five seconds. One that is slow or endless in what it
// says after a good status has the notification all the same.
func TestFailingConsumer(t *testing.T) {
	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
	}
	for name, tc := range map[string]struct {
		answer http.HandlerFunc
		fails  string // what the log has, or "" for one that does not fail
	}{
		"200": {status(http.StatusOK), ""},
		"202": {status(http.StatusAccepted), ""},
		"299": {status(299), ""},
		"304": {status(http.StatusNotModified), "status 304"},
		"404": {status(http.StatusNotFound), "status 404"},
		"500": {status(http.StatusInternalServerError), "status 500"},
		"a redirect": {func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
		}, "status 307"},
		// The error of net/http quotes where it was sent to.
		"a redirect to nothing that can be read": {func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", r.URL.Path+"/%zz")
			w.WriteHeader(http.StatusFound)
		}, "the consumer does not answer"},
		"another host": {func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://b.invalid/", http.StatusFound)
		}, "status 302"},
		"never": {func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
			"the consumer does not answer"},
		"cut": {func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, "the consumer does not answer"},
		"without end": {func(w http.ResponseWriter, _ *http.Request) {
			if _, err := io.Copy(w, &endless{}); err == nil {
				t.Error("an answer is read to its end")
			}
		}, ""},
		"slow in what it says": {func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			if err := http.NewResponseController(w).Flush(); err != nil {
				panic(err)
			}
			<-r.Context().Done()
		}, ""},
		// The connection is no more of HTTP, and nothing would end the wait for what it says.
		"another protocol": {hijack(t, func(w io.Writer) error {
			_, err := io.WriteString(w, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: none\r\n\r\n")
			return err
		}), "status 101"},
	} {
		t.Run(name, func(t *testing.T) {
			inABubble(t, func(t *testing.T, l *lab) {
				l.consumer.answer = tc.answer
				logged.lines(t, "")
				manager := l.subscriptionPath(t, subscribeTo(consumerURL))
				_, id, _ := strings.Cut(manager, "/onvif/subscription/")
				time.Sleep(55 * time.Second) // which has six notifications at least
				_, there := l.broker.Find(id)
				if there != (tc.fails == "") {
					t.Errorf("the subscription is there: %t", there)
				}
				all := l.consumer.received()
				if tc.fails != "" && len(all) != 5 || len(all) < 5 {
					t.Errorf("%d notifications have come", len(all))
				}
				for _, n := range all {
					if n.url != consumerURL {
						t.Errorf("a notification goes to %s", n.url)
					}
				}
				warned := 0
				for _, line := range logged.lines(t, "") {
					if text := fmt.Sprint(line); strings.Contains(text, "/notify") || strings.Contains(text, "5ecret") {
						t.Errorf("the log has %q", text)
					}
					if line["level"] == "debug" {
						if line["consumer"] != nil && line["consumer"] != "http://consumer.invalid:8080" {
							t.Errorf("the log has the consumer %q", line["consumer"])
						}
						continue
					}
					warned++
					if text := fmt.Sprint(line); !strings.Contains(text, tc.fails) || strings.Contains(text, "consumer.invalid") {
						t.Errorf("the log has %q", text)
					}
				}
				if want := map[bool]int{true: 0, false: 1}[tc.fails == ""]; warned != want {
					t.Errorf("the log has %d lines over debug, want %d", warned, want)
				}
			})
		})
	}
}

// Five seconds are for one call: with a second less, the consumer has its notification.
func TestTimeOfACall(t *testing.T) {
	for wait, fails := range map[time.Duration]bool{4999 * time.Millisecond: false, 5001 * time.Millisecond: true} {
		t.Run(wait.String(), func(t *testing.T) {
			inABubble(t, func(t *testing.T, l *lab) {
				l.consumer.answer = func(w http.ResponseWriter, r *http.Request) {
					select {
					case <-time.After(wait):
						w.WriteHeader(http.StatusNoContent)
					case <-r.Context().Done():
					}
				}
				logged.lines(t, "")
				l.subscriptionPath(t, subscribeTo(consumerURL))
				time.Sleep(5500 * time.Millisecond)
				if n := len(logged.lines(t, "events not delivered")); n != map[bool]int{true: 1, false: 0}[fails] {
					t.Errorf("%d calls have failed", n)
				}
			})
		})
	}
}

// The errors of the network name the address that they are about. The log has where it
// leads, at debug alone, and nothing else of it: the path of a webhook is its secret.
func TestLogOfAConsumer(t *testing.T) {
	for address, tc := range map[string]struct{ consumer, host string }{
		"http://hub.invalid:8123/api/webhook/5ecret?key=5ecret": {"http://hub.invalid:8123", "hub.invalid:8123"},
		"https://[2001:db8::1]/api/webhook/5ecret#5ecret":       {"https://[2001:db8::1]", "[2001:db8::1]"},
	} {
		t.Run(tc.host, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := start(t, "steady")
				refused := transport(func(r *http.Request) (*http.Response, error) {
					return nil, fmt.Errorf("dial tcp %s: connection refused", r.URL.Host)
				})
				l.server = servicetest.Serve(t, l.cam, event.New(l.cam, l.broker, &http.Client{Transport: refused})...)
				logged.lines(t, "")
				l.subscriptionPath(t, subscribeTo(address))
				time.Sleep(time.Minute)
				levels := map[any]int{}
				for _, line := range logged.lines(t, "") {
					text := fmt.Sprint(line)
					if strings.Contains(text, "5ecret") || strings.Contains(text, "webhook") {
						t.Errorf("the log has %s", text)
					}
					if strings.Contains(text, tc.host) {
						levels[line["level"]]++
						if want := "dial tcp " + tc.host + ": connection refused"; line["error"] != want || line["camera"] != "lab-1" ||
							line["consumer"] != tc.consumer || line["lost"] != 1.0 {
							t.Errorf("the log has %s", text)
						}
					}
				}
				if levels["debug"] != 5 || len(levels) != 1 {
					t.Errorf("the consumer is in the log at the levels %v, want five at debug", levels)
				}
			})
		})
	}
}

// What a consumer answers is read up to 64 KB, and closed.
func TestAnswerWithoutEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l, body := start(t, "steady"), &endless{}
		answering := transport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
		})
		l.server = servicetest.Serve(t, l.cam, event.New(l.cam, l.broker, &http.Client{Transport: answering})...)
		l.subscriptionPath(t, subscribeTo(consumerURL))
		synctest.Wait()
		if body.read < 64<<10 || body.read > 96<<10 {
			t.Errorf("%d bytes are read, want 64 KB", body.read)
		}
	})
}

// A client may subscribe the camera itself, or another: it has no Notify, and says so. It is
// let go as any other that fails.
func TestCameraAsAConsumer(t *testing.T) {
	inABubble(t, func(t *testing.T, l *lab) {
		itself := servicetest.Listen(t, soap.NewHandler(device.Guard(l.cam), false, l.services...))
		l.server = servicetest.Serve(t, l.cam, event.New(l.cam, l.broker, itself)...)
		manager := l.subscriptionPath(t, subscribeTo(l.cam.ServiceURL("event_service")))
		time.Sleep(55 * time.Second)
		l.refuses(t, manager, "<wsnt:Unsubscribe/>", unknown, "closed")
	})
}

// The client that New is given stays as it is, and its own time for a call is not that of a
// notification.
func TestClientIsLeftAsItIs(t *testing.T) {
	inABubble(t, func(t *testing.T, l *lab) {
		l.consumer.answer = func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(3 * time.Second)
			w.WriteHeader(http.StatusOK)
		}
		c := servicetest.Listen(t, l.consumer)
		c.Timeout = time.Second
		l.server = servicetest.Serve(t, l.cam, event.New(l.cam, l.broker, c)...)
		logged.lines(t, "")
		l.subscriptionPath(t, subscribeTo(consumerURL))
		time.Sleep(3500 * time.Millisecond)
		if lines := logged.lines(t, "events not delivered"); len(lines) > 0 {
			t.Errorf("a call has failed: %v", lines)
		}
		if c.CheckRedirect != nil || c.Timeout != time.Second {
			t.Errorf("the client is now %+v", c)
		}
	})
}

// The end of a camera's subscriptions cuts the calls that are being made.
func TestEndWhileAConsumerIsCalled(t *testing.T) {
	inABubble(t, func(t *testing.T, l *lab) {
		cut := make(chan struct{})
		l.consumer.answer = func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
			close(cut)
		}
		manager := l.subscriptionPath(t, subscribeTo(consumerURL))
		time.Sleep(time.Second)
		before := time.Now()
		if reply := l.server.Post(t, "viewer", manager, "<wsnt:Unsubscribe/>"); reply.Status != http.StatusOK {
			t.Errorf("Unsubscribe is answered %s", reply.Raw)
		}
		<-cut
		if took := time.Since(before); took != 0 {
			t.Errorf("the call went on for %v", took)
		}
	})
}
