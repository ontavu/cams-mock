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
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/ontavu/cams-mock/internal/scene"
)

// NewPolicy makes one of activities that go by a beat, each written "kind lasts every".
func NewPolicy(t testing.TB, activities ...string) *scene.Policy {
	t.Helper()
	all := []string{}
	for _, a := range activities {
		words := strings.Fields(a)
		all = append(all, fmt.Sprintf(`{"kind":%q,"lasts":%q,"when":[{"every":%q}]}`, words[0], words[1], words[2]))
	}
	p, err := scene.Parse("lab", json.RawMessage(`{"activities":[`+strings.Join(all, ",")+`]}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// Document is a tt:MetadataStream as a client reads it, which goes by the namespaces and
// not by their prefixes.
type Document struct {
	XMLName xml.Name `xml:"http://www.onvif.org/ver10/schema MetadataStream"`
	Frames  []Frame  `xml:"http://www.onvif.org/ver10/schema VideoAnalytics>Frame"`
	Event   struct {
		Messages []Event `xml:"http://docs.oasis-open.org/wsn/b-2 NotificationMessage"`
	} `xml:"http://www.onvif.org/ver10/schema Event"`

	Events []Event `xml:"-"` // those of Event
}

// Frame is a tt:Frame.
type Frame struct {
	Time    string `xml:"UtcTime,attr"`
	Objects []struct {
		ID    string `xml:"ObjectId,attr"`
		Shape struct {
			Box struct {
				Left   float64 `xml:"left,attr"`
				Top    float64 `xml:"top,attr"`
				Right  float64 `xml:"right,attr"`
				Bottom float64 `xml:"bottom,attr"`
			} `xml:"http://www.onvif.org/ver10/schema BoundingBox"`
		} `xml:"http://www.onvif.org/ver10/schema Appearance>Shape"`
		Class string `xml:"http://www.onvif.org/ver10/schema Appearance>Class>Type"`
	} `xml:"http://www.onvif.org/ver10/schema Object"`
}

// Event is a wsnt:NotificationMessage.
type Event struct {
	Topic   string `xml:"http://docs.oasis-open.org/wsn/b-2 Topic"`
	Message struct {
		Message struct {
			Time      time.Time `xml:"UtcTime,attr"`
			Operation string    `xml:"PropertyOperation,attr"`
			Data      []Item    `xml:"http://www.onvif.org/ver10/schema Data>SimpleItem"`
		} `xml:"http://www.onvif.org/ver10/schema Message"`
	} `xml:"http://docs.oasis-open.org/wsn/b-2 Message"`
}

// Item is a tt:SimpleItem.
type Item struct {
	Name  string `xml:"Name,attr"`
	Value string `xml:"Value,attr"`
}

// ReadDocument reads a whole document.
func ReadDocument(t testing.TB, text string) *Document {
	t.Helper()
	d := &Document{}
	if err := xml.Unmarshal([]byte(text), d); err != nil {
		t.Fatalf("%v, in %s", err, text)
	}
	d.Events = d.Event.Messages
	return d
}

// Log is what utils.Logger writes, since TestMain.
var Log Lines

// Lines are the lines of a log.
type Lines struct {
	mu   sync.Mutex
	text bytes.Buffer
	by   map[string][]Line // those in JSON, by camera
}

// Line is a line of the log.
type Line struct {
	Level, Camera, Profile, Address, User, Message string
	Status                                         base.StatusCode
	Count                                          uint64
}

// Write takes one line, as the loggers write them.
func (l *Lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var line Line
	if err := json.Unmarshal(p, &line); err == nil {
		if l.by == nil {
			l.by = map[string][]Line{}
		}
		l.by[line.Camera] = append(l.by[line.Camera], line)
	}
	return l.text.Write(p)
}

func (l *Lines) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

// Of gives the lines on a camera, or those on none.
func (l *Lines) Of(camera string) []Line {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.by[camera])
}

// SetIdleTimeout is for a viewer by UDP who disappears, before Start.
func (s *Server) SetIdleTimeout(d time.Duration) { s.rtsp.IdleTimeout = d }

// SetWriteBuffer is for a viewer who stops reading, before Start.
func (s *Server) SetWriteBuffer(size int) { s.writeBuffer = size }

// SetListen gives the function that listens for connections, before Start.
func (s *Server) SetListen(f func(network, address string) (net.Listener, error)) { s.listenTCP = f }

// Listener is what the library accepts from, over a listener of a test, as if the server
// were started.
func (s *Server) Listener(ln net.Listener) net.Listener {
	s.listener = newListener(s, ln)
	s.started.Store(true)
	return s.listener
}

const MaxHanded = maxHanded

// Hand gives the server a connection as the web does, of which nothing has been read.
func (s *Server) Hand(c net.Conn) { s.listener.hand(c, nil) }

// OpensTunnel tells whether a request is for the server.
func OpensTunnel(r *http.Request) bool { return opensTunnel(r) }

// Head is what is put back of a request.
func Head(r *http.Request) []byte { return head(r) }

// Locked calls f while nobody else can take the lock of the server.
func (s *Server) Locked(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

// Forget leaves a stream out of the table, as a change does before it closes it.
func (s *Server) Forget(camera, profile string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.cameras[camera].streams, profile)
}

// Open tells what a request finds that has been let in.
func (s *Server) Open(camera, profile string) base.StatusCode {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, status := s.open(s.cameras[camera], profile)
	return status
}

// Sessions is the number of the sessions that hold a place, of a camera and of all.
func (s *Server) Sessions(camera string) (its, all int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cameras[camera].sessions, s.sessions
}

// Connections is the number of the connections that hold a place.
func (s *Server) Connections() int {
	s.listener.mu.Lock()
	defer s.listener.mu.Unlock()
	return len(s.listener.given)
}

// Newcomers is the number of the connections that have not logged in.
func (s *Server) Newcomers() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.newcomers)
}

// NextLine has the connections refused told again, as when logPeriod has passed.
func (s *Server) NextLine() { s.refused.next.Store(0) }

// Refused is how many connections were refused since the last line of the log on them, which
// the first of all gives.
func (s *Server) Refused() uint64 { return s.refused.lost.Load() }

// Playing tells whether a stream has a player.
func (s *Server) Playing(camera, profile string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.cameras[camera].streams[profile]
	return st != nil && st.player != nil
}

// Loses tells whether a viewer of a camera has lost packets, told in the log or not.
func (s *Server) Loses(camera string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, st := range s.cameras[camera].streams {
		for v := range st.viewers {
			if v.loses.Load() {
				return true
			}
		}
	}
	return false
}

// Losses is the number of the packets lost by the viewers of a camera since the
// last line of the log.
func (s *Server) Losses(camera string) uint64 { return s.cameras[camera].losses.lost.Load() }
