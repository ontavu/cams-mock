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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/events"
	"github.com/ontavu/cams-mock/internal/scene"
	"github.com/ontavu/cams-mock/internal/uuid"
)

// start is when every bubble of synctest begins. The policy steady has an activity
// at each multiple of ten seconds since 1970, hence one at start.
var start = time.Date(2000, time.January, 1, 0, 0, 0, 0, time.UTC)

const cameraName = "lab-1"

func newCamera(t testing.TB, name string) *camera.Camera {
	t.Helper()
	cam, err := camera.New(camera.Spec{
		Name: name, Host: "192.0.2.7", UUID: uuid.UUID("0f0e0d0c-0b0a-4908-8706-3f12abcdef01"),
		HTTPPort: 8081, RTSPPort: 8554,
		Modes: []camera.VideoMode{{Codec: camera.H264, Profile: "Main", Width: 640, Height: 360, FPS: 25, GOP: 25}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return cam
}

func builtin(t testing.TB, name string) *scene.Policy {
	t.Helper()
	p, ok := scene.Builtin(name, nil)
	if !ok {
		t.Fatalf("no policy %s", name)
	}
	return p
}

// policy makes one of activities that go by a beat, each written "kind lasts every".
func policy(t testing.TB, activities ...string) *scene.Policy {
	t.Helper()
	var all []string
	for _, a := range activities {
		words := strings.Fields(a)
		all = append(all, fmt.Sprintf(`{"kind":%q,"lasts":%q,"when":[{"every":%q}]}`, words[0], words[1], words[2]))
	}
	p, err := scene.Parse("test", json.RawMessage(`{"activities":[`+strings.Join(all, ",")+`]}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// serve makes a camera and its broker, and runs both until the end of the test.
func serve(t *testing.T, p *scene.Policy) (*camera.Camera, *events.Broker) {
	t.Helper()
	cam := newCamera(t, cameraName)
	b := events.New(cam, p)
	var running sync.WaitGroup
	running.Go(func() { cam.Run(t.Context()) })
	running.Go(func() { b.Run(t.Context()) })
	t.Cleanup(running.Wait)
	return cam, b
}

func pullPoint(t testing.TB, b *events.Broker, f *events.Filter) *events.Subscription {
	t.Helper()
	s, err := b.PullPoint(f, events.MaxLife)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// drain takes all that waits.
func drain(t testing.TB, s *events.Subscription) []*events.Event {
	t.Helper()
	synctest.Wait()
	all, err := s.Pull(context.Background(), 0, events.MaxQueued)
	if err != nil {
		t.Fatal(err)
	}
	return all
}

// deliverNothing is a consumer of Push that is glad of all.
func deliverNothing(context.Context, []*events.Event) error { return nil }

// sleepUntil sleeps until that long after start.
func sleepUntil(since time.Duration) { time.Sleep(time.Until(start.Add(since))) }

// show writes an event on a line: when, the end of its topic, its operation, its data.
func show(e *events.Event) string {
	words := []string{e.At.Sub(start).String(), e.Topic[strings.LastIndex(e.Topic, "/")+1:]}
	if e.Operation != "" {
		words = append(words, e.Operation)
	}
	for _, item := range e.Data {
		words = append(words, item.Name+"="+item.Value)
	}
	return strings.Join(words, " ")
}

func want(t testing.TB, got []*events.Event, lines ...string) {
	t.Helper()
	var shown []string
	for _, e := range got {
		shown = append(shown, show(e))
	}
	if !slices.Equal(shown, lines) {
		t.Errorf("events:\n\t%s\nwant:\n\t%s", strings.Join(shown, "\n\t"), strings.Join(lines, "\n\t"))
	}
}

// crossed is the line of a crossing, of the activity that the policy has then.
func crossed(t testing.TB, p *scene.Policy, since time.Duration) string {
	t.Helper()
	for _, a := range p.Active(cameraName, start.Add(since)) {
		if a.Crossing().Equal(start.Add(since)) {
			return fmt.Sprintf("%v Crossed ObjectId=%d", since, a.ID)
		}
	}
	t.Fatalf("nothing crosses at %v", since)
	return ""
}

func TestBroker_Topics(t *testing.T) {
	token := func(name string) events.ItemType { return events.ItemType{Name: name, Type: "tt:ReferenceToken"} }
	alarm := events.Topic{Path: "tns1:VideoSource/MotionAlarm", Property: true,
		Source: []events.ItemType{token("Source")}, Data: []events.ItemType{{Name: "State", Type: "xs:boolean"}}}
	line := events.Topic{Path: "tns1:RuleEngine/LineDetector/Crossed",
		Source: []events.ItemType{token("VideoSourceConfigurationToken"), token("VideoAnalyticsConfigurationToken"),
			{Name: "Rule", Type: "xs:string"}},
		Data: []events.ItemType{{Name: "ObjectId", Type: "xs:integer"}}}
	input := events.Topic{Path: "tns1:Device/Trigger/DigitalInput", Property: true,
		Source: []events.ItemType{token("InputToken")}, Data: []events.ItemType{{Name: "LogicalState", Type: "xs:boolean"}}}

	for _, tc := range []struct {
		name   string
		policy *scene.Policy
		want   []events.Topic
	}{
		{"nothing", builtin(t, "quiet"), []events.Topic{alarm}},
		{"what does not cross", policy(t, "animal 1s 10s", "motion 1s 10s"), []events.Topic{alarm}},
		{"vehicles", builtin(t, "steady"), []events.Topic{alarm, line}},
		{"persons", policy(t, "person 1s 10s"), []events.Topic{alarm, line}},
		{"a bell", policy(t, "digital-input 1s 10s"), []events.Topic{alarm, input}},
		{"a bell and vehicles", policy(t, "digital-input 1s 10s", "vehicle 1s 10s"), []events.Topic{alarm, line, input}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := events.New(newCamera(t, cameraName), tc.policy)
			got := b.Topics()
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Errorf("got  %v\nwant %v", got, tc.want)
			}
			// They are the caller's own.
			got[0].Path, got[0].Source[0].Name = "", ""
			if again := b.Topics(); fmt.Sprint(again) != fmt.Sprint(tc.want) {
				t.Errorf("after a write, %v", again)
			}
		})
	}
}

// Every event has the items that its topic announces, with the tokens of the camera.
func TestBroker_Items(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := policy(t, "vehicle 1s 10s", "digital-input 2s 10s")
		cam, b := serve(t, p)
		s := pullPoint(t, b, nil)
		time.Sleep(9 * time.Second)
		source, _ := cam.VideoSource()
		wanted := map[string][]events.Item{
			"tns1:VideoSource/MotionAlarm": {{Name: "Source", Value: source}},
			"tns1:RuleEngine/LineDetector/Crossed": {
				{Name: "VideoSourceConfigurationToken", Value: cam.Profiles()[0].VideoSource},
				{Name: "VideoAnalyticsConfigurationToken", Value: ""}, {Name: "Rule", Value: "line"}},
			"tns1:Device/Trigger/DigitalInput": {{Name: "InputToken", Value: "input"}},
		}
		names := func(items []events.Item) (all []string) {
			for _, i := range items {
				all = append(all, i.Name)
			}
			return all
		}
		seen := map[string]bool{}
		for _, e := range drain(t, s) {
			seen[e.Topic] = true
			if !slices.Equal(e.Source, wanted[e.Topic]) {
				t.Errorf("%s: source %v, want %v", e.Topic, e.Source, wanted[e.Topic])
			}
			i := slices.IndexFunc(b.Topics(), func(topic events.Topic) bool { return topic.Path == e.Topic })
			if i < 0 {
				t.Fatalf("%s is not among the topics", e.Topic)
			}
			topic := b.Topics()[i]
			var source, data []string
			for _, item := range topic.Source {
				source = append(source, item.Name)
			}
			for _, item := range topic.Data {
				data = append(data, item.Name)
			}
			if !slices.Equal(names(e.Source), source) || !slices.Equal(names(e.Data), data) {
				t.Errorf("%s: items %v and %v, announced %v and %v", e.Topic, e.Source, e.Data, topic.Source, topic.Data)
			}
			if topic.Property != (e.Operation != "") {
				t.Errorf("%s: operation %q, a property: %v", e.Topic, e.Operation, topic.Property)
			}
		}
		if len(seen) != len(wanted) {
			t.Errorf("events of %v alone", seen)
		}
	})
}

func TestBroker_Steady(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := builtin(t, "steady")
		_, b := serve(t, p)
		during := pullPoint(t, b, nil)
		sleepUntil(5 * time.Second)
		between := pullPoint(t, b, nil)
		sleepUntil(23 * time.Second)
		tail := []string{
			"10s MotionAlarm Changed State=true", crossed(t, p, 12*time.Second), "14s MotionAlarm Changed State=false",
			"20s MotionAlarm Changed State=true", crossed(t, p, 22*time.Second),
		}
		want(t, drain(t, during), append([]string{"0s MotionAlarm Initialized State=true",
			crossed(t, p, 2*time.Second), "4s MotionAlarm Changed State=false"}, tail...)...)
		want(t, drain(t, between), append([]string{"5s MotionAlarm Initialized State=false"}, tail...)...)
	})
}

// The alarm goes on with the first of the activities that overlap, and off with the
// last. Those that follow one another without a gap are as one.
func TestBroker_Overlap(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy *scene.Policy
		until  time.Duration
		want   []string // after 9 seconds
	}{
		{"one within the other", policy(t, "motion 4s 20s", "animal 8s 20s"), 39 * time.Second,
			[]string{"20s MotionAlarm Changed State=true", "28s MotionAlarm Changed State=false"}},
		// Motion from 40s to 1m10s and from 1m20s to 1m50s, the animal from 1m to 1m20s.
		{"one after the other", policy(t, "motion 30s 40s", "animal 20s 1m"), 119 * time.Second,
			[]string{"30s MotionAlarm Changed State=false", "40s MotionAlarm Changed State=true",
				"1m50s MotionAlarm Changed State=false"}},
		{"without a gap", policy(t, "motion 10s 10s"), 39 * time.Second, nil},
		{"a gap of a millisecond", policy(t, "motion 9.999s 10s"), 15 * time.Second,
			[]string{"9.999s MotionAlarm Changed State=false", "10s MotionAlarm Changed State=true"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				_, b := serve(t, tc.policy)
				sleepUntil(9 * time.Second)
				s := pullPoint(t, b, nil)
				drain(t, s)
				sleepUntil(tc.until)
				want(t, drain(t, s), tc.want...)
			})
		})
	}
}

func TestBroker_DigitalInput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, b := serve(t, policy(t, "digital-input 1s 10s"))
		sleepUntil(5 * time.Second)
		s := pullPoint(t, b, nil)
		sleepUntil(15 * time.Second)
		want(t, drain(t, s),
			"5s MotionAlarm Initialized State=false", "5s DigitalInput Initialized LogicalState=false",
			"10s DigitalInput Changed LogicalState=true", "11s DigitalInput Changed LogicalState=false")
	})
}

// What changes at an instant comes before what crosses then, and two may cross at once.
func TestBroker_OneInstant(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := policy(t, "vehicle 4s 1m", "person 4s 1m", "animal 4s 1m", "digital-input 2s 1m")
		_, b := serve(t, p)
		sleepUntil(59 * time.Second)
		s := pullPoint(t, b, nil)
		drain(t, s)
		sleepUntil(65 * time.Second)
		both := p.Active(cameraName, start.Add(61*time.Second))
		want(t, drain(t, s),
			"1m0s MotionAlarm Changed State=true", "1m0s DigitalInput Changed LogicalState=true",
			"1m2s DigitalInput Changed LogicalState=false",
			fmt.Sprintf("1m2s Crossed ObjectId=%d", both[0].ID), fmt.Sprintf("1m2s Crossed ObjectId=%d", both[1].ID),
			"1m4s MotionAlarm Changed State=false")
	})
}

// A subscription is right before Run has made its first step, and what follows has no gap.
func TestBroker_BeforeRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := builtin(t, "steady")
		b := events.New(newCamera(t, cameraName), p) // the alarm is on
		s := pullPoint(t, b, nil)
		want(t, drain(t, s), "0s MotionAlarm Initialized State=true")
		sleepUntil(4 * time.Second)
		b.Step(time.Now())
		want(t, drain(t, s), crossed(t, p, 2*time.Second), "4s MotionAlarm Changed State=false")
	})
}

func TestBroker_Filter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := builtin(t, "steady")
		_, b := serve(t, p)
		lines := pullPoint(t, b, parseFilter(t, topicFilter(concreteSet, "tns1:RuleEngine//."), b.Topics()))
		off := pullPoint(t, b, parseFilter(t, contentFilter(`boolean(//tt:SimpleItem[@Name="State" and @Value="false"])`), b.Topics()))
		sleepUntil(15 * time.Second)
		lines.Synchronize()
		off.Synchronize()
		want(t, drain(t, lines), crossed(t, p, 2*time.Second), crossed(t, p, 12*time.Second))
		want(t, drain(t, off), "4s MotionAlarm Changed State=false", "14s MotionAlarm Changed State=false",
			"15s MotionAlarm Initialized State=false")
	})
}

// An event has the time of the camera's clock, which a client sets. What happens, and
// how long a subscription lives, go by the host's.
func TestBroker_SetClock(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  time.Time
	}{
		{"a year back", start.AddDate(-1, 0, 0)},
		{"a year ahead", start.AddDate(1, 0, 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := builtin(t, "steady")
				cam, b := serve(t, p)
				s, err := b.PullPoint(nil, 30*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				sleepUntil(5 * time.Second)
				drain(t, s)
				if err := cam.SetClock(tc.set, camera.Clock{Zone: "EST5EDT,M3.2.0,M11.1.0", DaylightSavings: true}); err != nil {
					t.Fatal(err)
				}
				shift := tc.set.Sub(start.Add(5 * time.Second))
				sleepUntil(15 * time.Second)
				s.Synchronize()
				var got []*events.Event
				for _, e := range drain(t, s) {
					if e.At.Location() != time.UTC {
						t.Errorf("%v is not in UTC", e.At)
					}
					byHost := *e
					byHost.At = e.At.Add(-shift)
					got = append(got, &byHost)
				}
				want(t, got, "10s MotionAlarm Changed State=true", crossed(t, p, 12*time.Second),
					"14s MotionAlarm Changed State=false", "15s MotionAlarm Initialized State=false")
				if got := s.Expires(); !got.Equal(start.Add(30 * time.Second)) {
					t.Errorf("it expires at %v, want 30s after the start by the host's clock", got)
				}
				sleepUntil(30*time.Second - 1)
				if _, ok := b.Find(s.ID()); !ok {
					t.Error("it is gone before its time")
				}
				time.Sleep(1)
				if _, ok := b.Find(s.ID()); ok {
					t.Error("it is still there after its time")
				}
			})
		})
	}
}

// The loop wakes up late, by a little or by hours: the host slept, or the container was
// paused. What is recent is told, instant by instant. Of the rest, only the state is.
func TestBroker_LateStep(t *testing.T) {
	const pause = 3 * time.Hour // a beat of all the policies here
	steady, brief := builtin(t, "steady"), policy(t, "vehicle 1s 10s")
	seconds := func(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }
	for _, tc := range []struct {
		name       string
		policy     *scene.Policy
		made, step time.Duration
		want       []string
	}{
		{"a short alarm, missed as a whole", brief, seconds(9), seconds(11.5),
			[]string{"10s MotionAlarm Changed State=true", crossed(t, brief, seconds(10.5)), "11s MotionAlarm Changed State=false"}},
		{"on since", steady, seconds(5), pause + seconds(1), []string{"3h0m0s MotionAlarm Changed State=true"}},
		{"on since, for over two seconds", steady, seconds(5), pause + seconds(3.5),
			[]string{"3h0m1.5s MotionAlarm Changed State=true", crossed(t, steady, pause+seconds(2))}},
		{"off again since", steady, seconds(5), pause + seconds(4.5),
			[]string{"3h0m2.5s MotionAlarm Changed State=true", "3h0m4s MotionAlarm Changed State=false"}},
		{"a crossing of two seconds ago", steady, 0, pause + seconds(4),
			[]string{crossed(t, steady, pause+seconds(2)), "3h0m4s MotionAlarm Changed State=false"}},
		{"a crossing of over two seconds ago", steady, 0, pause + seconds(4) + 1,
			[]string{"3h0m4s MotionAlarm Changed State=false"}},
		{"off as before", steady, seconds(5), pause + seconds(7), nil},
		{"off, and it was on", steady, 0, pause + seconds(7), []string{"3h0m5s MotionAlarm Changed State=false"}},
		{"on as before", steady, 0, pause + seconds(3.5), []string{crossed(t, steady, pause+seconds(2))}},
		{"on as before, and off between", steady, 0, pause + seconds(1),
			[]string{"2h59m59s MotionAlarm Changed State=false", "3h0m0s MotionAlarm Changed State=true"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sleepUntil(tc.made)
				b := events.New(newCamera(t, cameraName), tc.policy)
				s := b.Watch(nil)
				drain(t, s)
				b.Step(start.Add(tc.step))
				want(t, drain(t, s), tc.want...)
				// And nothing of it comes again.
				b.Step(start.Add(tc.step))
				want(t, drain(t, s))
				// A new subscription is right at once.
				on := len(tc.policy.Active(cameraName, start.Add(tc.step))) > 0
				if got := drain(t, b.Watch(nil)); len(got) != 1 || got[0].Data[0].Value != strconv.FormatBool(on) {
					t.Errorf("the state is %v, want %v", got, on)
				}
			})
		})
	}
}

// The host's clock is set back: the loop goes on from the present, whose state alone is
// told.
func TestBroker_ClockSetBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sleepUntil(time.Hour + 5*time.Second)
		p := builtin(t, "steady")
		b := events.New(newCamera(t, cameraName), p)
		s := b.Watch(nil)
		drain(t, s)
		const back = 30 * time.Minute
		b.Step(start.Add(back + 2*time.Second)) // the very instant of a crossing
		want(t, drain(t, s), "30m2s MotionAlarm Changed State=true")
		b.Step(start.Add(back + 4*time.Second)) // and from there on, all of it
		want(t, drain(t, s), "30m4s MotionAlarm Changed State=false")
		b.Step(start.Add(back + 10*time.Second))
		b.Step(start.Add(back + 12*time.Second))
		want(t, drain(t, s), "30m10s MotionAlarm Changed State=true", crossed(t, p, back+12*time.Second))
	})
}

// The policy goes by the date. A monotonic reading would be compared in its place, and
// stands still while the host sleeps: what it missed would then be told all at once.
func TestBroker_GoesByTheDate(t *testing.T) {
	monotonic := func(t time.Time) bool { return strings.Contains(t.String(), " m=") }
	now := time.Now()
	if !monotonic(now) {
		t.Fatalf("%v has no monotonic reading", now)
	}
	if got := events.HostDate(now); monotonic(got) || !got.Equal(now) {
		t.Errorf("HostDate(%v) = %v, want the same date without its monotonic reading", now, got)
	}
	b := events.New(newCamera(t, cameraName), builtin(t, "quiet"))
	if got := b.LastStep(); monotonic(got) {
		t.Errorf("a new broker starts from %v, with a monotonic reading", got)
	}
	b.Step(now)
	if got := b.LastStep(); monotonic(got) || !got.Equal(now) {
		t.Errorf("a step at %v goes up to %v, want the same date without its monotonic reading", now, got)
	}
}

// The policy has nothing after the last instant there is: the step has to return.
func TestBroker_EndOfTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := events.New(newCamera(t, cameraName), builtin(t, "steady"))
		const fromYearOne = 62135596800 // seconds until 1970
		b.Step(time.Unix(math.MaxInt64-fromYearOne, 999_999_999))
	})
}

// A reboot closes every subscription, one that waits too, and takes none until it is over.
func TestBroker_Reboot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cam, b := serve(t, builtin(t, "quiet"))
		waiting, idle, stream := pullPoint(t, b, nil), pullPoint(t, b, nil), b.Watch(nil)
		drain(t, waiting)
		drain(t, stream)
		pushed, err := b.Push(nil, events.MaxLife, deliverNothing)
		if err != nil {
			t.Fatal(err)
		}
		var pulls sync.WaitGroup
		for _, s := range []*events.Subscription{waiting, stream} {
			pulls.Go(func() {
				if got, err := s.Pull(t.Context(), time.Minute, 1); !errors.Is(err, events.ErrClosed) || got != nil {
					t.Errorf("the pull that waits gives %v, %v, want %v", got, err, events.ErrClosed)
				}
				if since := time.Since(start); since != 3*time.Second {
					t.Errorf("the pull that waits returns after %v, want the 3s of the reboot", since)
				}
			})
		}
		sleepUntil(3 * time.Second)
		cam.Reboot()
		pulls.Wait()
		for _, s := range []*events.Subscription{waiting, idle, stream, pushed} {
			if _, ok := b.Find(s.ID()); ok {
				t.Error("a subscription is found after the reboot")
			}
			if _, err := s.Pull(t.Context(), 0, 1); !errors.Is(err, events.ErrClosed) {
				t.Errorf("Pull() after the reboot: %v, want %v", err, events.ErrClosed)
			}
			if _, err := s.Renew(time.Minute); !errors.Is(err, events.ErrClosed) {
				t.Errorf("Renew() after the reboot: %v, want %v", err, events.ErrClosed)
			}
		}
		time.Sleep(camera.RebootTime - 1)
		if _, err := b.PullPoint(nil, time.Minute); !errors.Is(err, events.ErrClosed) {
			t.Errorf("PullPoint() while down: %v, want %v", err, events.ErrClosed)
		}
		if _, err := b.Push(nil, time.Minute, deliverNothing); !errors.Is(err, events.ErrClosed) {
			t.Errorf("Push() while down: %v, want %v", err, events.ErrClosed)
		}
		if _, err := b.Watch(nil).Pull(t.Context(), time.Minute, 1); !errors.Is(err, events.ErrClosed) {
			t.Errorf("Pull() on a Watch() while down: %v, want %v", err, events.ErrClosed)
		}
		time.Sleep(1)
		synctest.Wait()
		want(t, drain(t, pullPoint(t, b, nil)), "8s MotionAlarm Initialized State=false")
	})
}

// Of all that a camera tells, only that it goes down closes the subscriptions.
func TestBroker_OtherChangesCloseNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cam := newCamera(t, cameraName)
		told := map[camera.ChangeKind]int{}
		var b *events.Broker
		var made []*events.Subscription
		// It is told before the broker is, and subscribes as soon as the camera is up.
		cam.OnChange(func(change camera.Change) {
			told[change.Kind]++
			if change.Kind == camera.CameUp {
				made = []*events.Subscription{b.Watch(nil)}
			}
		})
		b = events.New(cam, builtin(t, "quiet"))
		var running sync.WaitGroup
		running.Go(func() { cam.Run(t.Context()) })
		running.Go(func() { b.Run(t.Context()) })
		t.Cleanup(running.Wait)
		open := func(after string) {
			t.Helper()
			for i, s := range made {
				if _, ok := b.Find(s.ID()); !ok {
					t.Errorf("%s closed subscription %d", after, i+1)
				}
			}
		}

		pushed, err := b.Push(nil, events.MaxLife, deliverNothing)
		if err != nil {
			t.Fatal(err)
		}
		made = []*events.Subscription{pushed, pullPoint(t, b, nil), b.Watch(nil)}
		if err := cam.AddScopes([]string{"onvif://www.onvif.org/location/hall"}); err != nil {
			t.Fatal(err)
		}
		open("a change of the scopes")
		if err := cam.Detach(cam.Profiles()[0].Token, camera.SlotMetadata); err != nil {
			t.Fatal(err)
		}
		open("a change of a profile")
		cam.SetDiscoverable(false)
		open("a change of the discovery mode")
		cam.Reboot()
		time.Sleep(camera.RebootTime)
		synctest.Wait()
		open("the camera that came up")
		for _, kind := range []camera.ChangeKind{camera.ScopesChanged, camera.ProfileChanged, camera.DiscoveryChanged,
			camera.WentDown, camera.CameUp} {
			if told[kind] != 1 {
				t.Errorf("change %d was told %d times, want once", kind, told[kind])
			}
		}
	})
}

// The loop closes what has expired, though no client calls and nothing happens: else a
// push would keep its goroutine, and a pull point its queue.
func TestBroker_StepClosesTheExpired(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := events.New(newCamera(t, cameraName), builtin(t, "quiet"))
		b.Watch(nil)
		pushed, err := b.Push(nil, 10*time.Second, deliverNothing)
		if err != nil {
			t.Fatal(err)
		}
		defer pushed.Close()
		if _, err := b.PullPoint(nil, 10*time.Second); err != nil {
			t.Fatal(err)
		}
		ended := make(chan struct{})
		go func() {
			b.WaitPushes()
			close(ended)
		}()
		has := func(when string, held int, over bool) {
			t.Helper()
			synctest.Wait()
			if got := b.Held(); got != held {
				t.Errorf("%s: the broker holds %d subscriptions, want %d", when, got, held)
			}
			select {
			case <-ended:
				if !over {
					t.Errorf("%s: the goroutine of the push has ended", when)
				}
			default:
				if over {
					t.Errorf("%s: the goroutine of the push is still there", when)
				}
			}
		}
		time.Sleep(10*time.Second - 1)
		b.Step(time.Now())
		has("just before their end", 3, false)
		time.Sleep(1)
		b.Step(time.Now())
		has("at their end", 1, true)
	})
}

// Subscriptions that are made while the camera goes down are refused, or closed with the
// others: none is left from before.
func TestBroker_NoneSlipsThroughAReboot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cam, b := serve(t, builtin(t, "quiet"))
		for range 50 {
			var made [8][200]*events.Subscription
			var clients sync.WaitGroup
			for i := range made {
				clients.Go(func() {
					for j := range made[i] {
						if i == 0 && j == 100 {
							cam.Reboot()
						}
						made[i][j] = b.Watch(nil)
					}
				})
			}
			clients.Wait()
			synctest.Wait() // it is down, and has told so
			for i := range made {
				for _, s := range made[i] {
					if _, err := s.Pull(t.Context(), 0, 1); !errors.Is(err, events.ErrClosed) {
						t.Fatalf("a subscription is open while the camera is down: %v", err)
					}
				}
			}
			time.Sleep(camera.RebootTime)
			synctest.Wait()
		}
	})
}

// Run ends once every subscription is closed and every call to a consumer is over.
func TestBroker_RunEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := events.New(newCamera(t, cameraName), builtin(t, "quiet"))
		pulled, stream := pullPoint(t, b, nil), b.Watch(nil)
		drain(t, pulled)
		var delivered time.Time
		_, err := b.Push(nil, events.MaxLife, func(ctx context.Context, _ []*events.Event) error {
			<-ctx.Done()
			time.Sleep(time.Second) // what it takes to let go
			delivered = time.Now()
			return ctx.Err()
		})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		var clients sync.WaitGroup
		clients.Go(func() {
			if _, err := pulled.Pull(t.Context(), time.Minute, 1); !errors.Is(err, events.ErrClosed) {
				t.Errorf("the pull that waits: %v, want %v", err, events.ErrClosed)
			}
		})
		clients.Go(func() {
			sleepUntil(2 * time.Second)
			cancel()
		})
		b.Run(ctx)
		if now := time.Now(); !now.Equal(start.Add(3*time.Second)) || !now.Equal(delivered) {
			t.Errorf("Run() returned at %v, and the consumer at %v", now, delivered)
		}
		clients.Wait()
		if _, err := stream.Pull(t.Context(), 0, 1); !errors.Is(err, events.ErrClosed) {
			t.Errorf("a Watch() after Run(): %v, want %v", err, events.ErrClosed)
		}
		if _, err := b.PullPoint(nil, time.Minute); !errors.Is(err, events.ErrClosed) {
			t.Errorf("PullPoint() after Run(): %v, want %v", err, events.ErrClosed)
		}
		if _, err := b.Push(nil, time.Minute, deliverNothing); !errors.Is(err, events.ErrClosed) {
			t.Errorf("Push() after Run(): %v, want %v", err, events.ErrClosed)
		}
		if _, err := b.Watch(nil).Pull(t.Context(), 0, 1); !errors.Is(err, events.ErrClosed) {
			t.Errorf("Watch() after Run(): %v, want %v", err, events.ErrClosed)
		}
	})
}

// A consumer that does not let go when it is told to delays neither the reboot nor what
// others are told of it.
func TestBroker_RebootDoesNotWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cam, b := serve(t, builtin(t, "quiet"))
		told := make(chan string, 2)
		cam.OnChange(func(change camera.Change) { told <- fmt.Sprint(change.Kind == camera.CameUp, " ", time.Since(start)) })
		if _, err := b.Push(nil, events.MaxLife, func(context.Context, []*events.Event) error {
			time.Sleep(time.Minute)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		sleepUntil(time.Second)
		cam.Reboot()
		if down, up := <-told, <-told; down != "false 1s" || up != "true 6s" {
			t.Errorf("the camera went down and up: %s, %s", down, up)
		}
	})
}

// Whatever the loop is doing when a subscription is made, it gets the state, then each
// change after it, once. Many are made at the very instants of the changes.
func TestBroker_NothingMissedNorTwice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const half = 500 * time.Millisecond
		_, b := serve(t, policy(t, "motion 500ms 1s")) // on at each second, off at each half
		var clients sync.WaitGroup
		for range 16 {
			clients.Go(func() {
				for range 60 {
					time.Sleep(time.Until(time.Now().Truncate(half).Add(half)))
					made := time.Since(start)
					s := b.Watch(nil)
					time.Sleep(2*half + half/2)
					got, err := s.Pull(t.Context(), 0, events.MaxQueued)
					if err != nil || len(got) == 0 {
						t.Errorf("Pull() = %v, %v", got, err)
						return
					}
					on := got[0].Data[0].Value == "true"
					lines := []string{fmt.Sprintf("%v MotionAlarm Initialized State=%v", made, on)}
					at := made
					if on == (made%time.Second == 0) { // it was made after the change of that instant
						at += half
					}
					for ; at < made+3*half; at += half {
						lines = append(lines, fmt.Sprintf("%v MotionAlarm Changed State=%v", at, at%time.Second == 0))
					}
					want(t, got, lines...)
					s.Close()
				}
			})
		}
		clients.Wait()
	})
}

// Every method is called from several goroutines, for the race detector.
func TestBroker_Concurrent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cam, b := serve(t, policy(t, "vehicle 500ms 2s", "digital-input 200ms 2s"))
		var clients sync.WaitGroup
		for i := range 2 * events.MaxSubscriptions {
			clients.Go(func() {
				for j := range 50 {
					var s *events.Subscription
					var err error
					if i%2 == 0 {
						s, err = b.PullPoint(nil, 3*time.Second)
					} else {
						s, err = b.Push(nil, 3*time.Second, func(_ context.Context, all []*events.Event) error {
							return []error{nil, errors.New("refused")}[len(all)%2]
						})
					}
					if err != nil {
						if !errors.Is(err, events.ErrTooManySubscriptions) && !errors.Is(err, events.ErrClosed) {
							t.Error(err)
						}
						time.Sleep(100 * time.Millisecond)
						continue
					}
					s.Synchronize()
					_, renewErr := s.Renew(2 * time.Second)
					_, pullErr := s.Pull(t.Context(), time.Second, 5)
					for _, err := range []error{renewErr, pullErr} {
						if err != nil && !errors.Is(err, events.ErrBusy) && !errors.Is(err, events.ErrClosed) {
							t.Error(err)
						}
					}
					b.Find(s.ID())
					if s.Expires().IsZero() {
						t.Error("no end")
					}
					if j%3 == 0 {
						s.Close()
					}
					if i == 0 && j%20 == 19 {
						cam.Reboot()
					}
				}
			})
		}
		clients.Wait()
	})
}

// The memory of 32 cameras, each with ten subscriptions that nobody pulls: an event is
// kept once for all the subscriptions of its camera.
func TestBroker_Memory(t *testing.T) {
	const cameras, most = 32, 4 << 20
	synctest.Test(t, func(t *testing.T) {
		p := builtin(t, "steady")
		cams := make([]*camera.Camera, cameras)
		for i := range cams {
			cams[i] = newCamera(t, fmt.Sprint("lab-", i+1))
		}
		before := heap()
		brokers, all := make([]*events.Broker, cameras), make([][]*events.Subscription, cameras)
		for i, cam := range cams {
			brokers[i] = events.New(cam, p)
			for range events.MaxSubscriptions {
				all[i] = append(all[i], pullPoint(t, brokers[i], nil))
			}
			// Three events every ten seconds.
			for since := time.Duration(0); since < 400*time.Second; since += time.Second {
				brokers[i].Step(start.Add(since))
			}
		}
		used := heap() - before
		t.Logf("%d cameras with %d full subscriptions each: %d bytes, %d for a camera",
			cameras, events.MaxSubscriptions, used, used/cameras)
		if used > most {
			t.Errorf("%d bytes, want at most %d", used, most)
		}
		for i := range all {
			first := drain(t, all[i][0])
			if len(first) != events.MaxQueued {
				t.Fatalf("%d events wait, want %d", len(first), events.MaxQueued)
			}
			for _, s := range all[i][1:] {
				if got := drain(t, s); !slices.Equal(got, first) { // the same pointers
					t.Fatal("two subscriptions do not share their events")
				}
			}
		}
		runtime.KeepAlive(brokers)
	})
}

// costliest is the filter that holds the most memory, of some eleven thousand shapes that
// were tried. It is at both limits: 4 * (29 + 1 + 2) operands, most of them nots, which
// cost more than the others, around strings that make up a text of 4096 bytes.
func costliest() camera.FilterSpec {
	name := `@Name="` + strings.Repeat("x", 419) + `"`
	text := strings.Repeat("not(", 29) + "boolean(//SimpleItem[" + name + "or" + name + "])" + strings.Repeat(")", 29)
	return contentFilter(slices.Repeat([]string{text}, 4)...)
}

// The memory of the filters of as many subscriptions, each with the costliest. Its texts
// are pieces of whole requests, which nothing may keep.
func TestBroker_MemoryOfFilters(t *testing.T) {
	const cameras, most, request = 32, 16 << 20, 256 << 10
	p := builtin(t, "steady")
	before := heap()
	var all []*events.Subscription
	for i := range cameras {
		b := events.New(newCamera(t, fmt.Sprint("lab-", i+1)), p)
		for range events.MaxSubscriptions {
			spec := costliest()
			for j, e := range spec.Contents {
				body := e.Text + strings.Repeat(" ", request)
				spec.Contents[j].Text = body[:len(e.Text)]
			}
			all = append(all, pullPoint(t, b, parseFilter(t, spec, b.Topics())))
		}
	}
	used := heap() - before
	t.Logf("%d subscriptions with the costliest filter: %d bytes, %d for each", len(all), used, used/int64(len(all)))
	if used > most {
		t.Errorf("%d bytes, want at most %d", used, most)
	}
	runtime.KeepAlive(all)
}

// heap is what is in use of it.
func heap() int64 {
	runtime.GC()
	runtime.GC() // what the first one left to a finalizer or a pool
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}
