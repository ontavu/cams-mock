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

package stream

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/events"
	"github.com/ontavu/cams-mock/internal/media"
	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/scene"
	"github.com/pion/rtp"
)

// aside is how long after a whole second the players of the metadata begin here, for
// them never to look at the very instant that something happens at.
const aside = 50 * ms

// newCamera makes a camera, which is seen by its name and by its metadata alone.
func newCamera(t testing.TB, name string) *camera.Camera {
	t.Helper()
	mode := camera.VideoMode{Codec: camera.H264, Profile: "Main", Width: 640, Height: 360, FPS: 25, GOP: 25}
	cam, err := camera.New(camera.Spec{
		Name: name, Host: "127.0.0.1", UUID: "0f0e0d0c-0b0a-4908-8706-3f12abcdef01", HTTPPort: 8081, RTSPPort: 8554,
		Modes: []camera.VideoMode{mode}, Profiles: []camera.ProfileSpec{{Name: "sd", Mode: mode}, {Name: "hd", Mode: mode}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return cam
}

// lab is a camera, what happens in front of it, and the track that tells it, in a bubble
// of synctest, where the activities of a beat of 1, 2, 5 or 10 seconds start with it. It
// is used from aside on.
type lab struct {
	Source
	*metadata
	out   *recorder
	began time.Time // the start of the bubble
}

func newLab(t *testing.T, name string, activities ...string) *lab {
	t.Helper()
	l := &lab{out: &recorder{}, began: time.Now()}
	l.Camera, l.Policy = newCamera(t, name), NewPolicy(t, activities...)
	l.Events = events.New(l.Camera, l.Policy)
	var running sync.WaitGroup
	running.Go(func() { l.Camera.Run(t.Context()) })
	running.Go(func() { l.Events.Run(t.Context()) })
	t.Cleanup(running.Wait)
	time.Sleep(aside)
	var err error
	if l.metadata, err = newMetadata(l.Source, l.Camera.MetadataConfigs()[0].Token, clock{time.Now()}); err != nil {
		t.Fatal(err)
	}
	return l
}

// set changes the configuration of the metadata.
func (l *lab) set(t testing.TB, change func(*camera.Metadata)) {
	t.Helper()
	config := l.Camera.MetadataConfigs()[0]
	change(&config)
	if err := l.Camera.SetMetadata(config); err != nil {
		t.Fatal(err)
	}
}

// with is a change that sets what is in the documents.
func with(analytics, events bool, filter ...camera.Expression) func(*camera.Metadata) {
	return func(m *camera.Metadata) {
		m.Analytics, m.Events, m.Filter = analytics, events, camera.FilterSpec{}
		for _, e := range filter {
			if e.Dialect == contentDialect {
				m.Filter.Contents = append(m.Filter.Contents, e)
			} else {
				m.Filter.Topics = append(m.Filter.Topics, e)
			}
		}
	}
}

const (
	topicDialect   = "http://docs.oasis-open.org/wsn/t-1/TopicExpression/Concrete"
	contentDialect = "http://www.onvif.org/ver10/tev/messageContentFilter/ItemFilter"
)

func onTopic(path string) camera.Expression {
	return camera.Expression{Dialect: topicDialect, Text: "tns1:" + path, Prefixes: map[string]string{"tns1": ns.Topics}}
}

func onContent(text string) camera.Expression {
	return camera.Expression{Dialect: contentDialect, Text: text, Prefixes: map[string]string{"tt": ns.Schema}}
}

// read is a document, and how it came.
type read struct {
	*Document
	text      string
	packets   int
	timestamp uint32
	ntp, at   time.Time
}

// documents joins the packets of a track of metadata, up to each marker.
func documents(t testing.TB, all []written) []*read {
	t.Helper()
	var docs []*read
	var d *read
	for i, w := range all {
		if d == nil {
			d = &read{timestamp: w.Timestamp, ntp: w.ntp, at: w.at}
			docs = append(docs, d)
		}
		if w.Version != 2 || w.PayloadType != 107 || w.Timestamp != d.timestamp || !w.ntp.Equal(d.ntp) {
			t.Fatalf("packet %d is %v of %v, in a document of timestamp %d and %v", i, w.Header, w.ntp, d.timestamp, d.ntp)
		}
		if n := len(w.Payload); n > 1450 || n < 1450 && !w.Marker {
			t.Fatalf("packet %d has %d bytes, marker: %v", i, n, w.Marker)
		}
		d.text += string(w.Payload)
		d.packets++
		if !w.Marker {
			continue
		}
		d.Document = ReadDocument(t, d.text)
		d = nil
	}
	if d != nil {
		t.Fatalf("a document without an end: %s", d.text)
	}
	return docs
}

// play has a player write the track, with others before it if any, until the end of the
// test.
func (l *lab) play(t testing.TB, before ...*track) *player {
	t.Helper()
	p := startPlayer(nil, l.clock, l.out, append(asked(before), l.metadata), &tally{}, func(err error) {
		t.Errorf("the player failed: %v", err)
	})
	t.Cleanup(p.stop)
	return p
}

// told gives the documents written since the last call, one at least.
func (l *lab) told(t testing.TB) []*read {
	t.Helper()
	synctest.Wait()
	all := slices.DeleteFunc(l.out.take(), func(w written) bool { return w.media != l.describe() })
	checkNumbers(t, all)
	docs := documents(t, all)
	if len(docs) == 0 {
		t.Fatal("no document")
	}
	return docs
}

// since is a time as the bubble counts it, without the aside of the players.
func (l *lab) since(at time.Time) time.Duration { return at.Sub(l.began) - aside }

// pace writes when each document came, and how many objects it has, or "-" for no frame.
func (l *lab) pace(docs []*read) string {
	var words []string
	for _, d := range docs {
		n := "-"
		if len(d.Frames) > 0 {
			n = strconv.Itoa(len(d.Frames[0].Objects))
		}
		words = append(words, fmt.Sprintf("%v:%s", l.since(d.at), n))
	}
	return strings.Join(words, " ")
}

// events writes each event on a line: when its document came, when it is of, the end of its
// topic, its operation, its data.
func (l *lab) events(docs []*read) []string {
	var lines []string
	for _, d := range docs {
		for _, e := range d.Events {
			m := e.Message.Message
			words := []string{l.since(d.at).String(), m.Time.Sub(l.began).String(), e.Topic[strings.LastIndex(e.Topic, "/")+1:]}
			if m.Operation != "" {
				words = append(words, m.Operation)
			}
			for _, i := range m.Data {
				words = append(words, i.Name+"="+i.Value)
			}
			lines = append(lines, strings.Join(words, " "))
		}
	}
	return lines
}

func wantLines(t testing.TB, what string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s:\n\t%s\nwant:\n\t%s", what, strings.Join(got, "\n\t"), strings.Join(want, "\n\t"))
	}
}

// ids gives the identifiers of the activities under way at a time, by their kind.
func (l *lab) ids(at time.Duration) map[scene.Kind]string {
	all := map[scene.Kind]string{}
	for _, a := range l.Policy.Active(l.Camera.Name(), l.began.Add(at)) {
		all[a.Kind] = strconv.FormatUint(uint64(a.ID), 10)
	}
	return all
}

// A document to the byte, twice over: another camera, at another time of its own, with
// other activities and other events.
func TestDocument(t *testing.T) {
	root := func(inside ...string) string {
		var b strings.Builder
		b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n<tt:MetadataStream")
		for _, a := range ns.Declarations() {
			fmt.Fprintf(&b, " %s=%q", a.Name.Local, a.Value)
		}
		return b.String() + ">" + strings.Join(inside, "") + "</tt:MetadataStream>"
	}
	frame := func(at string, objects ...string) string {
		return `<tt:VideoAnalytics><tt:Frame UtcTime="` + at + `">` + strings.Join(objects, "") + `</tt:Frame></tt:VideoAnalytics>`
	}
	object := func(id string, left, top, right, bottom, x, y string, candidate, class string) string {
		return `<tt:Object ObjectId="` + id + `"><tt:Appearance><tt:Shape>` +
			`<tt:BoundingBox left="` + left + `" top="` + top + `" right="` + right + `" bottom="` + bottom + `"></tt:BoundingBox>` +
			`<tt:CenterOfGravity x="` + x + `" y="` + y + `"></tt:CenterOfGravity></tt:Shape>` +
			`<tt:Class><tt:ClassCandidate><tt:Type>` + candidate + `</tt:Type><tt:Likelihood>1</tt:Likelihood></tt:ClassCandidate>` +
			`<tt:Type Likelihood="1">` + class + `</tt:Type></tt:Class></tt:Appearance></tt:Object>`
	}
	event := func(topic, attributes, source, data string) string {
		return `<wsnt:NotificationMessage><wsnt:Topic Dialect="` + topicDialect + `">` + topic + `</wsnt:Topic>` +
			`<wsnt:Message><tt:Message ` + attributes + `><tt:Source>` + source + `</tt:Source><tt:Data>` + data +
			`</tt:Data></tt:Message></wsnt:Message></wsnt:NotificationMessage>`
	}
	simple := func(name, value string) string {
		return `<tt:SimpleItem Name="` + name + `" Value="` + value + `"></tt:SimpleItem>`
	}
	line := simple("VideoSourceConfigurationToken", "video-source") + simple("VideoAnalyticsConfigurationToken", "") + simple("Rule", "line")

	synctest.Test(t, func(t *testing.T) {
		l := newLab(t, "one", "vehicle 4s 10s", "motion 1s 10s")
		l.set(t, with(true, true))
		id := l.ids(aside)[scene.Vehicle]
		l.play(t)
		time.Sleep(9 * time.Second)
		all := map[time.Duration]string{}
		for _, d := range l.told(t) {
			all[l.since(d.at)] = d.text
		}
		for at, want := range map[time.Duration]string{
			0: root(frame("2000-01-01T00:00:00.050Z", object(id, "-0.98", "-0.2", "-0.58", "-0.5", "-0.78", "-0.35", "Vehical", "Vehicle")),
				"<tt:Event>", event("tns1:VideoSource/MotionAlarm", `UtcTime="2000-01-01T00:00:00.050Z" PropertyOperation="Initialized"`,
					simple("Source", "video"), simple("State", "true")), "</tt:Event>"),
			time.Second: root(frame("2000-01-01T00:00:01.050Z", object(id, "-0.58", "-0.2", "-0.18", "-0.5", "-0.38", "-0.35", "Vehical", "Vehicle"))),
			2 * time.Second: root(frame("2000-01-01T00:00:02.050Z", object(id, "-0.18", "-0.2", "0.22", "-0.5", "0.02", "-0.35", "Vehical", "Vehicle")),
				"<tt:Event>", event("tns1:RuleEngine/LineDetector/Crossed", `UtcTime="2000-01-01T00:00:02.000Z"`,
					line, simple("ObjectId", id)), "</tt:Event>"),
			5 * time.Second: root(frame("2000-01-01T00:00:05.050Z")),
		} {
			if all[at] != want {
				t.Errorf("after %v, the document is\n%s\nwant\n%s", at, all[at], want)
			}
		}
	})

	synctest.Test(t, func(t *testing.T) {
		l := newLab(t, "two", "person 2s 10s", "digital-input 1s 10s", "animal 5s 10s")
		l.set(t, with(true, true))
		if err := l.Camera.SetClock(time.Date(2031, 5, 6, 7, 8, 9, 250e6, time.UTC), camera.Clock{Zone: "CET-1"}); err != nil {
			t.Fatal(err)
		}
		person, animal := l.ids(aside)[scene.Person], l.ids(aside)[scene.Animal]
		l.play(t)
		take := func(after time.Duration, want string) {
			t.Helper()
			time.Sleep(after)
			docs := l.told(t)
			if last := docs[len(docs)-1]; last.text != want {
				t.Errorf("the document of %v is\n%s\nwant\n%s", l.since(last.at), last.text, want)
			}
		}
		take(0, root(frame("2031-05-06T07:08:09.250Z",
			object(person, "-0.953", "0", "-0.833", "-0.5", "-0.893", "-0.25", "Human", "Human"),
			object(animal, "-0.982", "-0.35", "-0.782", "-0.5", "-0.882", "-0.425", "Animal", "Animal")),
			"<tt:Event>", event("tns1:VideoSource/MotionAlarm", `UtcTime="2031-05-06T07:08:09.250Z" PropertyOperation="Initialized"`,
				simple("Source", "video"), simple("State", "true")),
			event("tns1:Device/Trigger/DigitalInput", `UtcTime="2031-05-06T07:08:09.250Z" PropertyOperation="Initialized"`,
				simple("InputToken", "input"), simple("LogicalState", "true")), "</tt:Event>"))
		take(600*ms, root(frame("2031-05-06T07:08:09.850Z",
			object(person, "-0.389", "0", "-0.269", "-0.5", "-0.329", "-0.25", "Human", "Human"),
			object(animal, "-0.766", "-0.35", "-0.566", "-0.5", "-0.666", "-0.425", "Animal", "Animal"))))
		l.set(t, with(false, true)) // no frame, and events
		take(400*ms, root("<tt:Event>", event("tns1:Device/Trigger/DigitalInput", `UtcTime="2031-05-06T07:08:10.200Z" PropertyOperation="Changed"`,
			simple("InputToken", "input"), simple("LogicalState", "false")),
			event("tns1:RuleEngine/LineDetector/Crossed", `UtcTime="2031-05-06T07:08:10.200Z"`,
				line, simple("ObjectId", person)), "</tt:Event>"))
		l.set(t, with(false, false)) // nothing
		take(time.Second, root())
	})
}

// What is given back to a client is what was there, whatever its characters.
func TestDocumentEscapes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLab(t, "escapes")
		for _, value := range []string{`<a href="&amp;">`, "]]> 'é'"} {
			e := &events.Event{Topic: "tns1:" + value, At: time.Now(), Operation: "Changed",
				Source: []events.Item{{Name: "n", Value: "v"}}, Data: []events.Item{{Name: value, Value: value + "."}}}
			packets, err := l.pack(document{Event: &eventStream{[]any{events.Message(e)}}}, 0)
			if err != nil {
				t.Fatal(err)
			}
			var all []written
			for _, p := range packets {
				all = append(all, written{Packet: p})
			}
			docs := documents(t, all)
			if len(docs) != 1 || len(docs[0].Events) != 1 {
				t.Fatalf("%d documents, want one with one event", len(docs))
			}
			got := docs[0].Events[0]
			if m := got.Message.Message; got.Topic != "tns1:"+value || !slices.Equal(m.Data, []Item{{value, value + "."}}) {
				t.Errorf("%q is read as %+v", value, got)
			}
		}
	})
}

func TestMetadataPace(t *testing.T) {
	for _, test := range []struct {
		name       string
		analytics  bool
		activities []string
		lasts      time.Duration
		want       string
	}{
		{"nothing", true, nil, 3 * time.Second, "0s:0 1s:0 2s:0 3s:0"},
		{"nothing that has an object", true, []string{"motion 1s 2s", "digital-input 1s 3s"}, 3 * time.Second, "0s:0 1s:0 2s:0 3s:0"},
		{"no analytics", false, []string{"vehicle 1s 2s"}, 3 * time.Second, "0s:- 1s:- 2s:- 3s:-"},
		{"an object that leaves and one that comes", true, []string{"vehicle 1s 5s"}, 5400 * ms,
			"0s:1 200ms:1 400ms:1 600ms:1 800ms:1 1s:0 2s:0 3s:0 4s:0 5s:1 5.2s:1 5.4s:1"},
		// From 2.5 to 3.5 s: it comes between two documents, and leaves as much between two.
		{"at another moment", true, []string{"person 1s 2500ms"}, 4 * time.Second,
			"0s:1 200ms:1 400ms:1 600ms:1 800ms:1 1s:0 2s:0 2.6s:1 2.8s:1 3s:1 3.2s:1 3.4s:1 3.6s:0"},
		{"two, then one", true, []string{"vehicle 400ms 10s", "animal 1s 10s"}, 2 * time.Second,
			"0s:2 200ms:2 400ms:1 600ms:1 800ms:1 1s:0 2s:0"},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := newLab(t, "pace", test.activities...)
				l.set(t, with(test.analytics, false))
				l.play(t)
				time.Sleep(test.lasts)
				if got := l.pace(l.told(t)); got != test.want {
					t.Errorf("documents, and their objects, at\n%s\nwant\n%s", got, test.want)
				}
			})
		})
	}
}

// ONVIF Streaming section 5.1.2.1.1: the timestamps go by the clock of the server, at 90000
// a second. The times inside are those of the camera, at the same instant.
func TestMetadataTimes(t *testing.T) {
	for name, ahead := range map[string]time.Duration{"on time": 0, "ahead": 26*time.Hour + 123*ms, "behind": -90*time.Minute - 7*ms} {
		synctest.Test(t, func(t *testing.T) {
			l := newLab(t, "times", "vehicle 1s 5s")
			if err := l.Camera.SetClock(time.Now().Add(ahead), camera.Clock{}); err != nil {
				t.Fatal(err)
			}
			l.play(t)
			time.Sleep(3 * time.Second)
			docs := l.told(t)
			for i, d := range docs {
				server := time.Duration(d.at.UnixNano())
				if want := uint32(int64(server/ms) * 90); d.timestamp != want {
					t.Errorf("%s: the timestamp of the document of %v is %d, want %d", name, l.since(d.at), d.timestamp, want)
				}
				if !d.ntp.Equal(d.at) {
					t.Errorf("%s: a document of %v written at %v", name, d.ntp, d.at)
				}
				if got, want := d.Frames[0].Time, d.at.Add(ahead).UTC().Format("2006-01-02T15:04:05.000Z"); got != want {
					t.Errorf("%s: the frame of %v has the time %s, want %s", name, d.at, got, want)
				}
				if i > 0 && d.timestamp == docs[i-1].timestamp {
					t.Errorf("%s: two documents have the timestamp %d", name, d.timestamp)
				}
			}
			if len(docs) != 8 {
				t.Errorf("%s: %d documents in 3 seconds, want 8", name, len(docs))
			}
		})
	}
}

// Each object is where its activity has it, and those that started last are there when they
// are too many.
func TestMostObjects(t *testing.T) {
	var activities []string
	for i := range 20 {
		kind := []string{"vehicle", "person", "animal"}[i%3]
		activities = append(activities, fmt.Sprintf("%s %ds %[2]ds", kind, 40+i)) // one is under way at any time
	}
	for range 2 { // none of these takes the place of an object
		activities = append(activities, "motion 5s 5s")
	}
	synctest.Test(t, func(t *testing.T) {
		l := newLab(t, "most", activities...)
		l.play(t)
		time.Sleep(45 * time.Second)
		seen, spans := map[string]bool{}, false
		for _, d := range l.told(t) {
			at := d.at
			var active []scene.Activity
			for _, a := range l.Policy.Active("most", at) {
				if a.Kind != scene.Motion {
					active = append(active, a)
				}
			}
			if len(active) != 20 {
				t.Fatalf("%d objects at %v, want 20", len(active), at)
			}
			objects := d.Frames[0].Objects
			if len(objects) != 16 {
				t.Fatalf("%d objects in the document of %v, want 16", len(objects), at)
			}
			for i, o := range objects {
				a := active[4+i] // which start in their order
				left, top, right, bottom := a.Box(at)
				box := o.Shape.Box
				near := func(a, b float64) bool { return a-b < 1e-6 && b-a < 1e-6 }
				if o.ID != strconv.FormatUint(uint64(a.ID), 10) || !near(box.Left, left) || !near(box.Top, top) ||
					!near(box.Right, right) || !near(box.Bottom, bottom) {
					t.Fatalf("object %d at %v is %+v, want %v at %v %v %v %v", i, at, o, a, left, top, right, bottom)
				}
				seen[o.ID] = true
			}
			spans = spans || d.packets > 1
		}
		if len(seen) < 25 || !spans {
			t.Errorf("%d objects in 45 seconds, want 25 at least; a document of several packets: %v", len(seen), spans)
		}
	})
}

func TestMetadataEvents(t *testing.T) {
	alarms := onTopic("VideoSource/MotionAlarm")
	line := onTopic("RuleEngine/LineDetector/Crossed")
	crossing := func(l *lab, came, of string, at time.Duration) string {
		return came + " " + of + " Crossed ObjectId=" + l.ids(at)[scene.Vehicle]
	}
	for _, test := range []struct {
		name string
		set  func(*camera.Metadata)
		want func(*lab) []string
	}{
		{"none by default", func(*camera.Metadata) {}, func(*lab) []string { return nil }},
		{"none, with a filter", func(m *camera.Metadata) { with(true, false, alarms)(m) }, func(*lab) []string { return nil }},
		{"all", with(true, true), func(l *lab) []string {
			return []string{
				"0s 50ms MotionAlarm Initialized State=true",
				crossing(l, "600ms", "500ms", 0),
				"1s 1s MotionAlarm Changed State=false",
				"5s 5s MotionAlarm Changed State=true",
				crossing(l, "5.6s", "5.5s", 5*time.Second),
			}
		}},
		{"the alarms alone", with(true, true, alarms), func(*lab) []string {
			return []string{
				"0s 50ms MotionAlarm Initialized State=true",
				"1s 1s MotionAlarm Changed State=false",
				"5s 5s MotionAlarm Changed State=true",
			}
		}},
		{"the crossings alone, and no frame", with(false, true, line), func(l *lab) []string {
			return []string{crossing(l, "600ms", "500ms", 0), crossing(l, "5.6s", "5.5s", 5*time.Second)}
		}},
		{"by what they hold", with(true, true,
			onContent(`boolean(//tt:SimpleItem[@Name="State" and @Value="<&>"]) or boolean(//tt:SimpleItem[@Name="State" and @Value="false"])`)),
			func(*lab) []string { return []string{"1s 1s MotionAlarm Changed State=false"} }},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := newLab(t, "events", "vehicle 1s 5s")
				l.set(t, test.set)
				l.play(t)
				time.Sleep(5700 * ms)
				wantLines(t, "events", l.events(l.told(t)), test.want(l)...)
			})
		})
	}
}

// The configuration is read for each document: what is set acts on a stream that plays. A
// subscription is left closed by whoever has no use for it any more.
func TestMetadataConfigurationWhilePlaying(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLab(t, "while-playing", "vehicle 5s 5s", "digital-input 1s 10s")
		l.play(t)
		step := func(what string, change func(*camera.Metadata), want ...string) {
			t.Helper()
			before := l.watch
			l.set(t, change)
			time.Sleep(time.Second)
			wantLines(t, what, l.events(l.told(t)), want...)
			if before == nil || before == l.watch {
				return
			}
			if _, err := before.Pull(context.Background(), 0, 1); !errors.Is(err, events.ErrClosed) {
				t.Errorf("%s: the subscription before gives %v, want that it is closed", what, err)
			}
		}
		time.Sleep(100 * ms)
		l.told(t)
		step("nothing", with(true, false))
		step("all", with(true, true), "1.2s 1.25s MotionAlarm Initialized State=true",
			"1.2s 1.25s DigitalInput Initialized LogicalState=false")
		watch := l.watch
		step("the same", with(true, true), "2.6s 2.5s Crossed ObjectId="+l.ids(aside)[scene.Vehicle])
		if l.watch != watch {
			t.Error("a configuration that is the same makes another subscription")
		}
		step("a filter", with(true, true, onTopic("Device/Trigger/DigitalInput")), "3.2s 3.25s DigitalInput Initialized LogicalState=false")
		step("another", with(true, true, onTopic("VideoSource/MotionAlarm")), "4.2s 4.25s MotionAlarm Initialized State=true")
		step("no more", with(true, false))
		step("again", with(true, true, onTopic("VideoSource/MotionAlarm")), "6.2s 6.25s MotionAlarm Initialized State=true")

		l.set(t, with(false, false))
		time.Sleep(time.Second)
		if docs := l.told(t); len(docs[len(docs)-1].Frames) != 0 {
			t.Error("a frame without the analytics")
		}
	})
}

// The camera takes any filter that is not too large, and the media service refuses one that
// cannot be read. Here it is there all the same.
func TestMetadataFilterRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLab(t, "refused", "vehicle 1s 2s")
		before := len(Log.Of("refused")) // of another run of this test
		lines := func() []Line { return Log.Of("refused")[before:] }
		unread := onTopic("VideoSource/Nothing")
		l.set(t, with(true, true, unread))
		p := l.play(t)
		time.Sleep(3 * time.Second)
		p.synchronize()
		time.Sleep(3 * time.Second)
		docs := l.told(t)
		wantLines(t, "events", l.events(docs))
		if len(docs) < 15 {
			t.Errorf("%d documents in 6 seconds: want those of three objects", len(docs))
		}
		if all := lines(); len(all) != 1 || all[0].Level != "warn" || !strings.Contains(all[0].Message, "filter") {
			t.Errorf("the log has %+v, want one line on the filter", all)
		}
		// The next player of the stream does not tell it again.
		p.stop()
		l.play(t)
		time.Sleep(time.Second)
		if all := lines(); len(all) != 1 {
			t.Errorf("the log has %+v, want one line on the filter", all)
		}
		l.told(t)
		l.set(t, with(true, true, onTopic("VideoSource/MotionAlarm")))
		time.Sleep(500 * ms)
		wantLines(t, "events of a filter that can be read", l.events(l.told(t)), "7.2s 7.25s MotionAlarm Initialized State=false")
		watch := l.watch
		l.set(t, with(true, true, onTopic("Device/Trigger/DigitalInput"))) // which this policy never has
		time.Sleep(time.Second)
		wantLines(t, "events of another that is refused", l.events(l.told(t)))
		// The subscription of the filter before is of no use any more.
		if _, err := watch.Pull(context.Background(), 0, 1); !errors.Is(err, events.ErrClosed) || l.watch != nil {
			t.Errorf("the subscription before gives %v, the track has %v: want it closed, and none", err, l.watch)
		}
		if all := lines(); len(all) != 2 {
			t.Errorf("the log has %+v, want a line more", all)
		}
	})
}

// ONVIF Media section 5.18.1: a synchronization point is for all the streams of a profile.
func TestMetadataSynchronize(t *testing.T) {
	for _, test := range []struct {
		codec media.Codec
		comes string // with the next picture
	}{{media.H264, "1.23s 1.28s "}, {media.JPEG, "1.29s 1.34s "}} { // every picture of the second is a key frame
		codec, picture := test.codec, builtin(t, "test", test.codec)
		synctest.Test(t, func(t *testing.T) {
			l := newLab(t, "synchronize", "motion 3s 10s", "digital-input 7s 10s")
			l.set(t, with(true, true))
			track := tracksAt(t, 210*ms, picture)[0]
			p := l.play(t, whole(track))
			time.Sleep(1210 * ms)
			l.out.take()
			for range 5 { // a burst makes one
				p.synchronize()
			}
			time.Sleep(200 * ms)
			all := l.out.take()
			docs := documents(t, of(all, l.describe()))
			wantLines(t, string(codec), l.events(docs), test.comes+"MotionAlarm Initialized State=true",
				test.comes+"DigitalInput Initialized LogicalState=true")
			if len(docs) != 1 {
				t.Errorf("%s: %d documents, want one", codec, len(docs))
			}
			if first := frames(t, all, track)[0]; !track.frames[first].Key {
				t.Errorf("%s: the next picture is frame %d, want a key frame", codec, first)
			}
			// The state is that of the moment.
			time.Sleep(3 * time.Second)
			l.out.take()
			p.synchronize()
			time.Sleep(200 * ms)
			docs = documents(t, of(l.out.take(), l.describe()))
			if got := l.events(docs); len(got) != 2 || !strings.HasSuffix(got[0], "MotionAlarm Initialized State=false") {
				t.Errorf("%s: events %v, want the state of the motion, false, and of the input", codec, got)
			}
			// Then one a second again.
			time.Sleep(2 * time.Second)
			if n := len(documents(t, of(l.out.take(), l.describe()))); n != 2 {
				t.Errorf("%s: %d documents in 2 seconds, want 2", codec, n)
			}
		})
	}
}

// However many synchronization points are asked for, the documents come no faster than those
// of an object, and no event is lost to the state that is told again.
func TestManySynchronizationPoints(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLab(t, "flood", "vehicle 1s 2s", "digital-input 1s 2s")
		l.set(t, with(true, true))
		p := l.play(t, whole(tracksAt(t, 0, builtin(t, "test", media.H264))[0]))
		for range 4000 {
			p.synchronize()
			time.Sleep(ms)
		}
		docs := documents(t, of(l.out.take(), l.describe()))
		if n := len(docs); n < 19 || n > 21 {
			t.Errorf("%d documents in 4 seconds, want 20", n)
		}
		crossed, states := 0, 0
		for _, line := range l.events(docs) {
			if strings.Contains(line, "Crossed") {
				crossed++
			}
			if strings.Contains(line, "Initialized") {
				states++
			}
		}
		if crossed != 2 || states != 2*len(docs) {
			t.Errorf("%d crossings, and %d properties in %d documents: want 2, and the two in each", crossed, states, len(docs))
		}
	})
}

// Who comes to watch a profile has its metadata tell the state of the properties again, and
// changes nothing else: no packet of the picture or of the sound, and nothing of another
// profile; nor any document when the events are off. A synchronization point, ONVIF Media
// section 5.18.1, is whole all the same.
func TestMetadataForWhoComes(t *testing.T) {
	pictures, tone := builtin(t, "test", media.H264), builtin(t, "", media.PCMU)
	synctest.Test(t, func(t *testing.T) {
		l := newLab(t, "who-comes", "motion 1h 1h")
		l.set(t, with(true, true))
		src := &source{Source: l.Source, streams: map[string]*stream{}}
		src.Clip = &media.Clip{Video: []*media.Track{pictures}}
		s := &Server{clock: l.clock, cameras: map[string]*source{l.Camera.Name(): src}}

		// Two profiles alike, each with its player: who comes, comes to sd, and hd shows what
		// the player of sd would have written without them.
		out := map[string]*recorder{"sd": {}, "hd": {}}
		for profile, written := range out {
			position := at(210*ms, time.Duration(time.Now().UnixNano()))
			picture, err := newTrack(pictures, nil, position)
			if err != nil {
				t.Fatal(err)
			}
			sound, err := newTrack(tone, picture, position) // as if it came with the clip
			if err != nil {
				t.Fatal(err)
			}
			told, err := newMetadata(l.Source, l.Camera.MetadataConfigs()[0].Token, l.clock)
			if err != nil {
				t.Fatal(err)
			}
			st := &stream{tracks: []played{whole(picture), whole(sound), told}, viewers: map[*viewer]bool{{}: true}}
			st.player = startPlayer(nil, l.clock, written, st.tracks, &src.losses, func(err error) { t.Error(err) })
			t.Cleanup(st.player.stop)
			src.streams[profile] = st
		}
		// comes is what the library does when somebody has begun to watch a profile.
		comes := func(profile string) {
			conn := &gortsplib.ServerConn{}
			conn.SetUserData(&viewer{source: src, stream: src.streams[profile], profile: profile})
			handler{s}.OnResponse(conn, nil)
		}

		began := time.Now()
		// take gives what each player wrote since the last call: the packets of the picture and
		// of the sound, and the events with when their document came.
		take := func() (clips, told map[string][]string) {
			t.Helper()
			synctest.Wait()
			clips, told = map[string][]string{}, map[string][]string{}
			for profile, written := range out {
				tracks := src.streams[profile].tracks
				all := written.take()
				for i, track := range tracks[:2] {
					for _, w := range of(all, track.describe()) {
						clips[profile] = append(clips[profile], fmt.Sprintf("%v %d: %d %d %p %v",
							w.at.Sub(began), i, w.SequenceNumber, w.Timestamp, &w.Payload[0], w.ntp.Sub(began)))
					}
				}
				for _, d := range documents(t, of(all, tracks[2].describe())) {
					for _, e := range d.Events {
						m := e.Message.Message
						told[profile] = append(told[profile], fmt.Sprintf("%v %s %s %s", d.at.Sub(began),
							e.Topic[strings.LastIndex(e.Topic, "/")+1:], m.Operation, m.Data[0].Value))
					}
				}
				slices.Sort(clips[profile]) // two tracks may be due at once
			}
			return clips, told
		}
		unchanged := func(what string, clips map[string][]string) {
			t.Helper()
			if len(clips["sd"]) == 0 || !slices.Equal(clips["sd"], clips["hd"]) {
				t.Errorf("%s: the picture and the sound of who is watched are\n\t%s\nwant\n\t%s", what,
					strings.Join(clips["sd"], "\n\t"), strings.Join(clips["hd"], "\n\t"))
			}
		}
		step := func(what string, lasts time.Duration, want ...string) {
			t.Helper()
			time.Sleep(lasts)
			clips, told := take()
			unchanged(what, clips)
			wantLines(t, what+": sd", told["sd"], want...)
		}

		time.Sleep(1500 * ms)
		take()
		// Half a second after the last document: the state is told with the next picture.
		comes("sd")
		step("somebody comes", 200*ms, "1.51s MotionAlarm Initialized true")
		// Just after a document: at the end of lookPeriod from it.
		comes("sd")
		step("somebody just after", 200*ms, "1.71s MotionAlarm Initialized true")
		for range 100 { // and however many come
			comes("sd")
			time.Sleep(10 * ms)
		}
		synctest.Wait()
		clips, told := take()
		unchanged("a hundred come", clips)
		if n := len(told["sd"]); n != 5 {
			t.Errorf("a hundred come in a second: the state %d times, want 5: %v", n, told["sd"])
		}
		if len(told["hd"]) != 0 {
			t.Errorf("who comes to sd has hd tell %v", told["hd"])
		}

		// A synchronization point is whole, whether somebody comes at the same moment or not,
		// and whichever is first.
		point := func(profile string) { s.Synchronize(l.Camera.Name(), profile) }
		picture := src.streams["sd"].tracks[0].(*track)
		for _, test := range []struct {
			what string
			ask  []func(profile string)
		}{
			{"a synchronization point", []func(string){point}},
			{"a synchronization point, then somebody", []func(string){point, comes}},
			{"somebody, then a synchronization point", []func(string){comes, point}},
		} {
			// Far from a key frame, one every 25, for it to be a jump that brings the next one.
			for time.Sleep(2500 * ms); ; time.Sleep(40 * ms) {
				synctest.Wait()
				if picture.next%25 > 1 {
					break
				}
			}
			out["sd"].take()
			out["hd"].take()
			for _, ask := range test.ask {
				ask("sd")
			}
			time.Sleep(200 * ms)
			synctest.Wait()
			all := out["sd"].take()
			if got := frames(t, all, picture); len(got) == 0 || got[0]%25 != 0 {
				t.Errorf("%s: the next pictures are %v, want a key frame first", test.what, got)
			}
			docs := documents(t, of(all, src.streams["sd"].tracks[2].describe()))
			if len(docs) != 1 || len(docs[0].Events) != 1 || docs[0].Events[0].Message.Message.Operation != "Initialized" {
				t.Errorf("%s: %d documents, want one with the state", test.what, len(docs))
			}
		}

		// Both at one moment have the state told once, not only when a picture is due too, which
		// goes first and lets the second one be seen in time. The metadata of hd are alone to be
		// due every 200 ms from the start: it is asked 5 ms before.
		for _, asked := range [][]func(string){{point, comes}, {comes, point}} {
			time.Sleep(395*ms - time.Since(began)%(200*ms))
			out["hd"].take()
			for _, ask := range asked {
				ask("hd")
			}
			time.Sleep(450 * ms)
			synctest.Wait()
			states := 0
			for _, d := range documents(t, of(out["hd"].take(), src.streams["hd"].tracks[2].describe())) {
				states += len(d.Events)
			}
			if states != 1 {
				t.Errorf("a synchronization point and somebody at once: the state %d times, want once", states)
			}
		}

		// With the events off there is no state to tell, and the documents go on, one a second.
		l.set(t, with(true, false))
		time.Sleep(1500 * ms)
		out["sd"].take()
		for range 20 {
			comes("sd")
			time.Sleep(100 * ms)
		}
		synctest.Wait()
		docs := documents(t, of(out["sd"].take(), src.streams["sd"].tracks[2].describe()))
		if len(docs) != 2 || docs[1].at.Sub(docs[0].at) != time.Second {
			t.Errorf("somebody comes without the events: %d documents in two seconds, want one a second", len(docs))
		}
	})
}

// A synchronization point that is asked for long after the last document gives one of that
// moment, and not of when the next one could have followed the last.
func TestMetadataLongAfterTheLast(t *testing.T) {
	picture := builtin(t, "test", media.H264)
	synctest.Test(t, func(t *testing.T) {
		l := newLab(t, "long-after")
		p := l.play(t, whole(tracksAt(t, 0, picture)[0])) // a picture each 40 ms
		time.Sleep(1710 * ms)
		l.told(t) // those of 0 and of 1 s
		p.synchronize()
		time.Sleep(100 * ms)
		docs := l.told(t)
		if len(docs) != 1 {
			t.Fatalf("%d documents, want one", len(docs))
		}
		d := docs[0]
		if at := l.since(d.at); at != 1720*ms {
			t.Errorf("the document came at %v, want 1.72s, with the next picture", at)
		}
		if got, want := d.Frames[0].Time, "2000-01-01T00:00:01.770Z"; got != want {
			t.Errorf("its frame has the time %s, want %s", got, want)
		}
		// 90000 a second, of the time since 1970 and modulo 2^32.
		if want := uint32(2365908548); d.timestamp != want {
			t.Errorf("its timestamp is %d, want %d", d.timestamp, want)
		}
		if want := time.Date(2000, 1, 1, 0, 0, 1, 770e6, time.UTC); !d.ntp.Equal(want) {
			t.Errorf("it is of %v for the host, want %v", d.ntp.UTC(), want)
		}
	})
}

// A document that is written late tells where the objects were when it was due, which is
// the time that it has.
func TestMetadataWrittenLate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLab(t, "late", "vehicle 4s 10s") // from left -1, 0.4 further each second
		l.out.slow = func(n int) error {
			if n == 2 { // that of 200 ms
				time.Sleep(830 * ms)
			}
			return nil
		}
		l.play(t)
		time.Sleep(1100 * ms)
		var got []string
		for _, d := range l.told(t) {
			got = append(got, fmt.Sprintf("%v %s %v", l.since(d.at), d.Frames[0].Time[len("2000-01-01T00:00:"):],
				float32(d.Frames[0].Objects[0].Shape.Box.Left)))
		}
		wantLines(t, "when each came, its time, and the left of the box", got,
			"0s 00.050Z -0.98",
			"200ms 00.250Z -0.9",
			"1.03s 00.450Z -0.82",
			"1.03s 00.650Z -0.74",
			"1.03s 00.850Z -0.66",
			"1.03s 01.050Z -0.58")
	})
}

// After a document that is written late, the next ones are due a second after it was, not
// after it was written.
func TestMetadataCadenceAfterLate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLab(t, "cadence")
		l.out.slow = func(n int) error {
			if n == 1 { // that of 1 s is due while this one is written
				time.Sleep(1100 * ms)
			}
			return nil
		}
		l.play(t)
		time.Sleep(3500 * ms)
		if got, want := l.pace(l.told(t)), "0s:0 1.1s:0 2s:0 3s:0"; got != want {
			t.Errorf("documents at %s, want %s", got, want)
		}
	})
}

// The analytics are turned off while an object is there: no document tells of that, and the
// next one is that of each second.
func TestMetadataAnalyticsTurnedOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLab(t, "analytics-off", "vehicle 10s 10s")
		l.play(t)
		time.Sleep(500 * ms)
		l.set(t, with(false, false))
		time.Sleep(2 * time.Second)
		if got, want := l.pace(l.told(t)), "0s:1 200ms:1 400ms:1 1.4s:- 2.4s:-"; got != want {
			t.Errorf("documents at %s, want %s", got, want)
		}
	})
}

// watched keeps every subscription that the metadata have had after a look.
type watched struct {
	*metadata
	watches map[*events.Subscription]bool
}

func (w *watched) take() ([]*rtp.Packet, error) {
	defer func() { w.watches[w.watch] = true }()
	return w.metadata.take()
}

// A reboot closes every subscription, and so does the end of the broker. The track then
// has no event, and asks for another subscription once for each document.
func TestMetadataWhileTheCameraReboots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLab(t, "reboot", "motion 1s 60s")
		l.set(t, with(true, true))
		seen := &watched{l.metadata, map[*events.Subscription]bool{}}
		p := startPlayer(nil, l.clock, l.out, []played{seen}, &tally{}, func(err error) { t.Error(err) })
		defer p.stop()
		time.Sleep(3100 * ms)
		l.Camera.Reboot() // until 8.1 s
		time.Sleep(8 * time.Second)
		docs := l.told(t)
		if got, want := l.pace(docs), "0s:0 1s:0 2s:0 3s:0 4s:0 5s:0 6s:0 7s:0 8s:0 9s:0 10s:0 11s:0"; got != want {
			t.Errorf("documents at %s, want %s", got, want)
		}
		wantLines(t, "events", l.events(docs), "0s 50ms MotionAlarm Initialized State=true",
			"1s 1s MotionAlarm Changed State=false", "9s 9.05s MotionAlarm Initialized State=false")
		p.stop()
		delete(seen.watches, nil)
		if n := len(seen.watches); n != 7 { // the first, and those of the documents of 4 to 9 s
			t.Errorf("%d subscriptions, want 7", n)
		}
	})
}

// Asleep for hours, then awake: one document, of now. Late by less than a second, all of
// them, each of its own time, as the frames of a clip.
func TestMetadataAfterPause(t *testing.T) {
	for _, test := range []struct {
		pause time.Duration
		late  int // documents that are late once it wakes up
	}{{3*time.Hour + 5*time.Second + 30*ms, 0}, {830 * ms, 4}} {
		synctest.Test(t, func(t *testing.T) {
			l := newLab(t, "pause", "vehicle 10s 10s")
			l.set(t, with(true, true))
			var woke time.Time
			l.out.slow = func(n int) error {
				if n == 6 {
					time.Sleep(test.pause)
					woke = time.Now()
				}
				return nil
			}
			l.play(t)
			time.Sleep(test.pause + 3*time.Second)
			synctest.Wait()
			all := l.out.take()
			checkBursts(t, all)
			checkNumbers(t, all)
			var late, first int
			docs := documents(t, all)
			for i, d := range docs {
				if want := d.ntp.UTC().Format("2006-01-02T15:04:05.000Z"); d.Frames[0].Time != want {
					t.Errorf("%v: a document of %s is due at %s", test.pause, d.Frames[0].Time, want)
				}
				if d.at.Before(woke) {
					continue
				}
				if first == 0 {
					first = i
				}
				if d.ntp.Before(woke) {
					late++
				} else if i > first && d.at.Sub(docs[i-1].ntp) != lookPeriod {
					t.Errorf("%v: a document comes %v after the one before", test.pause, d.at.Sub(docs[i-1].ntp))
				}
			}
			if !docs[first].at.Equal(woke) || late != test.late {
				t.Errorf("%v: the first document comes %v after the pause, and %d are late, want %d",
					test.pause, docs[first].at.Sub(woke), late, test.late)
			}
		})
	}
}

// A hundred events make a document of over 40 packets. With a large picture at the same
// instant, a viewer has no room for them all: they wait for it, and all come.
func TestLargestDocument(t *testing.T) {
	large := largeFrame(t)
	synctest.Test(t, func(t *testing.T) {
		// The player is held for longer than it takes for 25 crossings at a time to fill its
		// subscription, and for others to be dropped.
		l := newLab(t, "largest", slices.Repeat([]string{"vehicle 1s 25s"}, 25)...)
		l.set(t, with(true, true))
		const held = 110*time.Second + 500*ms
		picture := tracksAt(t, 1500*ms, large)[0] // of 2 s: its large frame is when the player goes on

		// A viewer who keeps up takes all that is in its queue every millisecond. Whoever writes
		// to it never waits, and drops what is over the queue.
		queue := make(chan struct{}, QueueSize)
		var got, lost atomic.Int64
		var viewer sync.WaitGroup
		viewer.Go(func() {
			for t.Context().Err() == nil {
				time.Sleep(ms)
				for range len(queue) {
					<-queue
					got.Add(1)
				}
			}
		})
		t.Cleanup(viewer.Wait)
		l.out.slow = func(n int) error {
			select {
			case queue <- struct{}{}:
			default:
				lost.Add(1)
			}
			if n == 1 {
				time.Sleep(held)
			}
			return nil
		}
		l.play(t, picture)
		time.Sleep(held + 100*ms)
		synctest.Wait()
		all := l.out.take()
		checkBursts(t, all)
		told := of(all, l.describe())
		checkNumbers(t, told)
		docs := documents(t, told)
		if n := docs[1].packets; len(docs[1].Events) != events.MaxQueued || n <= 40 {
			t.Errorf("the largest document has %d events in %d packets, want %d in over 40", len(docs[1].Events), n, events.MaxQueued)
		}
		if n := len(of(all, picture.media)); n < 400 {
			t.Errorf("a picture of %d packets, want a large one", n)
		}
		if lost.Load() != 0 || int(got.Load()) != len(all) {
			t.Errorf("a viewer who keeps up loses %d packets, and gets %d of %d", lost.Load(), got.Load(), len(all))
		}
	})
}

// The packets and the timestamps go on from one player to the next, and between them there
// is no subscription, whatever has ended the player.
func TestMetadataOfTheNextPlayer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLab(t, "next-player", "motion 1s 10s")
		l.set(t, with(true, true))
		var all []written
		closed := func(what string, watch *events.Subscription) {
			t.Helper()
			if _, err := watch.Pull(context.Background(), 0, 1); !errors.Is(err, events.ErrClosed) {
				t.Errorf("%s: the subscription gives %v, want that it is closed", what, err)
			}
			if l.watch != nil {
				t.Errorf("%s: the track has a subscription still", what)
			}
		}
		for range 3 {
			p := l.play(t)
			time.Sleep(300 * ms)
			synctest.Wait()
			watch := l.watch
			p.stop()
			closed("stopped", watch)
			all = append(all, l.out.take()...)
			time.Sleep(10 * time.Second)
			if n := len(l.out.take()); n != 0 {
				t.Errorf("%d packets without a player", n)
			}
		}
		checkNumbers(t, all)
		docs := documents(t, all)
		if got := l.events(docs); len(docs) != 3 || len(got) != 3 {
			t.Errorf("%d documents of three players, with the events %v: want the state in each", len(docs), got)
		}

		broken := errors.New("broken")
		var watch *events.Subscription
		l.out.slow = func(int) error { watch = l.watch; return broken }
		failed := make(chan error, 1)
		p := startPlayer(nil, l.clock, l.out, []played{l.metadata}, &tally{}, func(err error) { failed <- err })
		if err := <-failed; !errors.Is(err, broken) || !strings.Contains(err.Error(), "metadata") {
			t.Errorf("error %v, want that of the metadata", err)
		}
		p.stop()
		closed("failed", watch)
	})
}

// BenchmarkDocument is what a player does five times a second. Without an object, four of
// them give no document.
func BenchmarkDocument(b *testing.B) {
	for _, bench := range []struct {
		name       string
		after      time.Duration // the last document
		activities []string
	}{
		{"none", lookPeriod, nil},
		{"no object", idlePeriod, nil},
		{"an object", lookPeriod, []string{"vehicle 10s 10s"}},
		{"16 objects", lookPeriod, slices.Repeat([]string{"vehicle 1m 1m"}, 16)},
	} {
		b.Run(bench.name, func(b *testing.B) {
			src := Source{Camera: newCamera(b, "bench"), Policy: NewPolicy(b, bench.activities...)}
			src.Events = events.New(src.Camera, src.Policy)
			config := src.Camera.MetadataConfigs()[0]
			with(true, true)(&config)
			if err := src.Camera.SetMetadata(config); err != nil {
				b.Fatal(err)
			}
			m, err := newMetadata(src, config.Token, clock{time.Now()})
			if err != nil {
				b.Fatal(err)
			}
			defer m.close()
			m.begin(m.clock.at(time.Now()))
			packets, err := m.take()
			if err != nil || len(packets) == 0 {
				b.Fatalf("%d packets, %v", len(packets), err)
			}
			b.ReportAllocs()
			for b.Loop() {
				m.show(m.sent + bench.after)
				if packets, err = m.take(); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(len(packets)), "packets/op")
		})
	}
}
