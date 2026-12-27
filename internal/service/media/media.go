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

// Package media is the media service of a camera, as Profile S has it: its profiles, their
// configurations, and the addresses of their streams.
//
// "Media" in the comments is the ONVIF Media Service Specification, v19.12. The names of
// the elements and their order are those of its schemas, media.wsdl and onvif.xsd.
package media

import (
	"context"
	"encoding/xml"
	"errors"
	"maps"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/beevik/etree"
	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/service/device"
	"github.com/ontavu/cams-mock/internal/soap"
)

// configModify is the last subcode of a configuration that cannot be set, Media 5.24.
const configModify = "ter:ConfigModify"

// mediaPath is that of the service, as camera.ServiceURL takes it.
const mediaPath = "media_service"

// Synchronizer is what is asked of the streams: a key frame as soon as may be, and the
// state of the scene again, for those who watch a profile, Media 5.18.1.
type Synchronizer interface {
	Synchronize(camera, profile string)
}

// service answers for one camera.
type service struct {
	cam         *camera.Camera
	streams     Synchronizer
	checkFilter func(camera.FilterSpec) error

	// setting is held by a Set…Configuration from what it reads to what it writes: of two
	// at once, one would undo what the other sets and that it does not name.
	setting sync.Mutex
}

// New is the media service of a camera, whose streams are those of the Synchronizer. The
// check is what tells whether the events of the metadata can have a filter: what is wrong
// with it, for the client to be told. New panics if it is nil, as events.Broker.Push does for
// a nil deliver: it is a mistake of the program, which the first request of a client would
// else meet.
func New(cam *camera.Camera, streams Synchronizer, checkFilter func(camera.FilterSpec) error) soap.Service {
	if checkFilter == nil {
		panic("media: New with a nil checkFilter")
	}
	s := &service{cam: cam, streams: streams, checkFilter: checkFilter}
	all := map[string]soap.Operation{
		"GetServiceCapabilities": operation(soap.PreAuth, s.getServiceCapabilities),

		"GetProfiles":   operation(soap.ReadMedia, s.getProfiles),
		"GetProfile":    operation(soap.ReadMedia, s.getProfile),
		"CreateProfile": operation(soap.Actuate, s.createProfile),
		"DeleteProfile": operation(soap.Actuate, s.deleteProfile),

		"GetStreamUri":            operation(soap.ReadMedia, s.getStreamURI),
		"SetSynchronizationPoint": operation(soap.Actuate, s.setSynchronizationPoint),

		"GetVideoSources": operation(soap.ReadMedia, s.getVideoSources),
		"GetGuaranteedNumberOfVideoEncoderInstances": operation(soap.ReadMedia, s.getGuaranteedNumber),
	}
	maps.Copy(all, s.videoSources().operations())
	maps.Copy(all, s.videoEncoders().operations())
	maps.Copy(all, s.metadata().operations())

	audio := map[string]soap.Operation{"GetAudioSources": operation(soap.ReadMedia, s.getAudioSources)}
	maps.Copy(audio, s.audioSources().operations())
	maps.Copy(audio, s.audioEncoders().operations())
	_, hasAudio := cam.AudioSource()
	for name, o := range audio {
		if !hasAudio {
			o.Handle = audioNotSupported
		}
		all[name] = o
	}
	return soap.Service{Namespace: ns.Media, Operations: all, Paths: []string{camera.ServicePath(mediaPath)}}
}

// operation is one of the table. Its handler is given the element of the operation, and may
// give an error of the camera as it is.
func operation(access soap.Access, handle func(*etree.Element) (any, error)) soap.Operation {
	return soap.Operation{Access: access, Handle: func(_ context.Context, r *soap.Request) (any, error) {
		reply, err := handle(r.Body)
		return reply, fault(err)
	}}
}

// audioNotSupported is the answer of all that is about sound when there is none, Media 5.6
// to 5.8.
func audioNotSupported(context.Context, *soap.Request) (any, error) {
	return nil, &soap.Fault{Receiver: true, Subcodes: []string{"ter:ActionNotSupported", "ter:AudioNotSupported"},
		Reason: "this camera has no sound"}
}

// fault gives an error of the camera the fault that Media 5.24 has for it. What the camera
// refuses for no reason of its own has the subcodes given after ter:InvalidArgVal. Any
// other error goes up as it is.
func fault(err error, badSetting ...string) error {
	switch {
	case errors.Is(err, camera.ErrNoProfile):
		return soap.Invalid("ter:NoProfile", "%v", err)
	case errors.Is(err, camera.ErrNoConfig):
		return soap.Invalid("ter:NoConfig", "%v", err)
	case errors.Is(err, camera.ErrProfileExists):
		return soap.Invalid("ter:ProfileExists", "%v", err)
	case errors.Is(err, camera.ErrFixedProfile):
		return &soap.Fault{Subcodes: []string{"ter:Action", "ter:DeletionOfFixedProfile"}, Reason: err.Error()}
	case errors.Is(err, camera.ErrTooManyProfiles):
		return &soap.Fault{Receiver: true, Subcodes: []string{"ter:Action", "ter:MaxNVTProfiles"}, Reason: err.Error()}
	case errors.Is(err, camera.ErrBadSetting):
		return &soap.Fault{Subcodes: append([]string{"ter:InvalidArgVal"}, badSetting...), Reason: err.Error()}
	}
	return err
}

// Offered is what the device service tells of this one.
func Offered() device.Offered {
	return device.Offered{
		Namespace:    ns.Media,
		Path:         mediaPath,
		Category:     "Media",
		Capabilities: offered(),
		Legacy: func(address string) any {
			m := legacyCapabilities{Address: address, MaxProfiles: camera.MaxProfiles}
			m.Streaming.OverRTSP = true
			return m
		},
	}
}

// capabilities are those of Media 5.21 that tell a client something: its schema has them all
// optional, and what is left out is not offered. RTP_TCP is the mode of RFC 4571, which ONVIF
// Streaming section 5.1.1.2 deprecates and which is not offered; that of RTSP, interleaved,
// is RTP_RTSP_TCP, section 5.1.1.3.
type capabilities struct {
	XMLName     xml.Name `xml:"trt:Capabilities"`
	SnapshotURI bool     `xml:"SnapshotUri,attr"`
	Profile     struct {
		Max int `xml:"MaximumNumberOfProfiles,attr"`
	} `xml:"trt:ProfileCapabilities"`
	Streaming struct {
		Multicast           bool `xml:"RTPMulticast,attr"`
		OverTCP             bool `xml:"RTP_TCP,attr"`
		OverRTSP            bool `xml:"RTP_RTSP_TCP,attr"`
		NonAggregateControl bool `xml:"NonAggregateControl,attr"`
	} `xml:"trt:StreamingCapabilities"`
}

func offered() capabilities {
	var c capabilities
	c.Profile.Max = camera.MaxProfiles
	c.Streaming.OverRTSP = true
	return c
}

// legacyCapabilities is the tt:MediaCapabilities of GetCapabilities, ONVIF Core Annex A.
type legacyCapabilities struct {
	XMLName   xml.Name `xml:"tt:Media"`
	Address   string   `xml:"tt:XAddr"`
	Streaming struct {
		Multicast bool `xml:"tt:RTPMulticast"`
		OverTCP   bool `xml:"tt:RTP_TCP"`
		OverRTSP  bool `xml:"tt:RTP_RTSP_TCP"`
	} `xml:"tt:StreamingCapabilities"`
	MaxProfiles int `xml:"tt:Extension>tt:ProfileCapabilities>tt:MaximumNumberOfProfiles"`
}

func (s *service) getServiceCapabilities(*etree.Element) (any, error) {
	return struct {
		XMLName      xml.Name `xml:"trt:GetServiceCapabilitiesResponse"`
		Capabilities capabilities
	}{Capabilities: offered()}, nil
}

// mandatory is the text of an element that has to be there, at a path below e as that of
// soap.Text.
func mandatory(e *etree.Element, path string) (string, error) {
	if e.FindElement(path) == nil {
		return "", soap.InvalidArgs("there is no %s", path)
	}
	return soap.Text(e, path), nil
}

// attributeOf is an attribute of e, which is nil when there is no such element. One that has
// a prefix is another.
func attributeOf(e *etree.Element, name string) (value string, present bool) {
	if e != nil {
		for _, a := range e.Attr {
			if a.Space == "" && a.Key == name {
				return strings.TrimSpace(a.Value), true
			}
		}
	}
	return "", false
}

// sent is a configuration that a client sends. It is read whole, and err is the first thing
// that is wrong in it: missing, not of its type, or refused. What is read means nothing
// when there is one.
type sent struct {
	*etree.Element
	err error
}

func (s *sent) fail(err error) {
	if s.err == nil {
		s.err = err
	}
}

// refuse is for a value that is read, and that the camera cannot have.
func (s *sent) refuse(format string, args ...any) {
	s.fail(soap.Invalid(configModify, format, args...))
}

func (s *sent) has(path string) bool { return s.FindElement(path) != nil }

// text is what has to be there, at a path as "Resolution/Width".
func (s *sent) text(path string) string {
	text, err := mandatory(s.Element, path)
	if err != nil {
		s.fail(err)
	}
	return text
}

// attribute is one that has to be there, of e as attributeOf has it.
func (s *sent) attribute(e *etree.Element, name string) string {
	value, present := attributeOf(e, name)
	if !present {
		s.fail(soap.InvalidArgs("there is no attribute %s", name))
	}
	return value
}

func (s *sent) integer(path string) int { return s.parseInteger(path, s.text(path)) }

// parseInteger reads an xs:int, which has 32 bits.
func (s *sent) parseInteger(what, text string) int {
	n, err := strconv.ParseInt(text, 10, 32)
	if err != nil {
		s.fail(soap.InvalidArgs("%s is %.64q, want a whole number of 32 bits", what, text))
	}
	return int(n)
}

func (s *sent) number(path string) float64 {
	text := s.text(path)
	x, err := strconv.ParseFloat(text, 64)
	// It reads the literals of Go too, as 0x1p1 and 1_0: XML Schema part 2 section 3.2.4 has
	// none of these.
	if err != nil || strings.ContainsAny(text, "xXpP_") {
		s.fail(soap.InvalidArgs("%s is %.64q, want a number", path, text))
	}
	return x
}

func (s *sent) duration(path string) time.Duration {
	d, err := soap.Duration(s.text(path))
	if err != nil {
		s.fail(err)
	}
	return d
}
