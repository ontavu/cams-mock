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

package camera

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"
)

// Codec is how pictures or sound are encoded, in the words of media.Codec.
type Codec string

// The codecs: the first three of pictures, the others of sound.
const (
	H264 Codec = "H264"
	H265 Codec = "H265"
	JPEG Codec = "JPEG"
	PCMU Codec = "PCMU" // G.711 mu-law
	PCMA Codec = "PCMA" // G.711 A-law
	AAC  Codec = "AAC"
)

// What a video encoder can be set to, for a client to be told. The clips are
// encoded beforehand: these change what the camera says, and not the pictures.
const (
	MinBitrate, MaxBitrate = 64, 8192 // kbit/s
	MinQuality, MaxQuality = 1, 5
)

const (
	initialBitrate = 2048
	initialQuality = 3
	initialTimeout = time.Minute

	// onlyInterval is the encoding interval: every picture is sent.
	onlyInterval = 1
)

// The bounds of a metadata filter, which is kept as the client gave it.
const (
	maxExpressions   = 16
	maxExpressionLen = 4096 // bytes of a text, or of a dialect
	maxPrefixes      = 32   // of one expression
	maxNamespaceLen  = 1024 // bytes of a prefix, or of a namespace
)

// VideoMode is one way the pictures of the clip are encoded.
type VideoMode struct {
	Codec         Codec
	Profile       string // of H.264: Baseline, Main, Extended or High, the words of ONVIF; "" for another codec
	Width, Height int
	FPS           float64
	GOP           int // pictures from one key frame to the next
}

func (m VideoMode) String() string { return fmt.Sprintf("%s %dx%d", m.Codec, m.Width, m.Height) }

// MaxFrameRate is the rate of m as a client is told it, in whole pictures a
// second. It is never zero, though a clip may have a picture an hour.
func (m VideoMode) MaxFrameRate() int { return max(1, int(math.Round(m.FPS))) }

func (m VideoMode) check() error {
	switch {
	case m.Codec != H264 && m.Codec != H265 && m.Codec != JPEG:
		return fmt.Errorf("%w: video codec %s: want H264, H265 or JPEG", ErrBadSetting, quote(string(m.Codec)))
	case m.Codec == H264 && !slices.Contains([]string{"Baseline", "Main", "Extended", "High"}, m.Profile):
		return fmt.Errorf("%w: mode %v: profile %s: want Baseline, Main, Extended or High", ErrBadSetting, m, quote(m.Profile))
	case m.Codec != H264 && m.Profile != "":
		return fmt.Errorf("%w: mode %v: profile %s: only H264 has one", ErrBadSetting, m, quote(m.Profile))
	case m.Width < 1 || m.Height < 1:
		return fmt.Errorf("%w: mode %v: want a size over 0", ErrBadSetting, m)
	case !(m.FPS > 0) || math.IsInf(m.FPS, 1): // NaN compares with nothing
		return fmt.Errorf("%w: mode %v: frame rate %v: want more than 0", ErrBadSetting, m, m.FPS)
	case m.GOP < 1:
		return fmt.Errorf("%w: mode %v: GOP %d: want at least 1", ErrBadSetting, m, m.GOP)
	}
	return nil
}

func noMode(m VideoMode) error {
	return fmt.Errorf("%w: the clip has no %s at %v pictures a second with a key frame every %d",
		ErrBadSetting, quote(strings.TrimSpace(m.String()+" "+m.Profile)), m.FPS, m.GOP)
}

// AudioMode is how the sound is encoded. Without a Codec there is no sound, and
// the rest means nothing.
type AudioMode struct {
	Codec      Codec
	SampleRate int // Hz
	Channels   int
	Bitrate    int // kbit/s
}

func (m AudioMode) check() error {
	switch m.Codec {
	case "":
		return nil
	case PCMU, PCMA, AAC:
	default:
		return fmt.Errorf("%w: audio codec %s: want PCMU, PCMA or AAC", ErrBadSetting, quote(string(m.Codec)))
	}
	if m.SampleRate < 1 || m.Channels < 1 || m.Bitrate < 1 {
		return fmt.Errorf("%w: audio of sample rate %d, %d channels and bitrate %d: want more than 0 of each",
			ErrBadSetting, m.SampleRate, m.Channels, m.Bitrate)
	}
	return nil
}

// VideoEncoder is a configuration of a video encoder.
type VideoEncoder struct {
	Token, Name    string
	Mode           VideoMode
	Quality        float64 // MinQuality to MaxQuality
	FrameRate      int     // pictures a second, up to Mode.MaxFrameRate
	Interval       int     // 1: every picture is sent
	Bitrate        int     // kbit/s, MinBitrate to MaxBitrate
	SessionTimeout time.Duration
}

func newVideoEncoder(token string, mode VideoMode) VideoEncoder {
	return VideoEncoder{
		Token:          token,
		Name:           token,
		Mode:           mode,
		Quality:        initialQuality,
		FrameRate:      mode.MaxFrameRate(),
		Interval:       onlyInterval,
		Bitrate:        initialBitrate,
		SessionTimeout: initialTimeout,
	}
}

func (v VideoEncoder) check() error {
	// Written so that NaN, which compares with nothing, is refused.
	if !(v.Quality >= MinQuality && v.Quality <= MaxQuality) {
		return fmt.Errorf("%w: quality %v: want %d to %d", ErrBadSetting, v.Quality, MinQuality, MaxQuality)
	}
	if err := checkRange("frame rate", v.FrameRate, 1, v.Mode.MaxFrameRate()); err != nil {
		return err
	}
	if err := checkRange("encoding interval", v.Interval, onlyInterval, onlyInterval); err != nil {
		return err
	}
	if err := checkRange("bitrate", v.Bitrate, MinBitrate, MaxBitrate); err != nil {
		return err
	}
	return checkNamed(v.Name, v.SessionTimeout)
}

// checkNamed checks what every encoder and metadata configuration has.
func checkNamed(name string, timeout time.Duration) error {
	if timeout < 0 {
		return fmt.Errorf("%w: session timeout %v: want 0 or more", ErrBadSetting, timeout)
	}
	return checkLabel(name)
}

// VideoModes are the modes of the clip, the only ones an encoder can be set to.
func (c *Camera) VideoModes() []VideoMode { return slices.Clone(c.spec.Modes) }

// VideoEncoders are the configurations of the video encoders, one for each
// profile of the start.
func (c *Camera) VideoEncoders() []VideoEncoder {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.state.videoEncoders)
}

// SetVideoEncoder changes the configuration of v's token. The profiles that use
// it have changed when the mode has, and only then: the limits do not touch what
// is streamed, so nobody's viewer is to be cut for them.
func (c *Camera) SetVideoEncoder(v VideoEncoder) error {
	return c.update(func(s *state) ([]Change, error) {
		have, err := find(s.videoEncoders, v.Token)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(c.spec.Modes, v.Mode) {
			return nil, noMode(v.Mode)
		}
		if err := v.check(); err != nil {
			return nil, err
		}
		var changes []Change
		if v.Mode != have.Mode {
			for _, profile := range s.usedBy(SlotVideoEncoder, v.Token) {
				changes = append(changes, Change{ProfileChanged, profile})
			}
		}
		*have = v
		return changes, nil
	})
}

// AudioEncoder is a configuration of an audio encoder.
type AudioEncoder struct {
	Token, Name    string
	Mode           AudioMode
	SessionTimeout time.Duration
}

// AudioEncoders are the configurations of the audio encoder: one, or none for a
// camera without sound.
func (c *Camera) AudioEncoders() []AudioEncoder {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.state.audioEncoders)
}

// SetAudioEncoder changes the configuration of a's token, but for its mode: the
// clip has one.
func (c *Camera) SetAudioEncoder(a AudioEncoder) error {
	return c.update(func(s *state) ([]Change, error) {
		have, err := find(s.audioEncoders, a.Token)
		if err != nil {
			return nil, err
		}
		if a.Mode != have.Mode {
			return nil, fmt.Errorf("%w: audio %s: the only mode is %s at %d Hz and %d kbit/s, in %d channels",
				ErrBadSetting, quote(string(a.Mode.Codec)),
				have.Mode.Codec, have.Mode.SampleRate, have.Mode.Bitrate, have.Mode.Channels)
		}
		if err := checkNamed(a.Name, a.SessionTimeout); err != nil {
			return nil, err
		}
		*have = a
		return nil, nil
	})
}

// Metadata is a configuration of the metadata stream.
type Metadata struct {
	Token, Name    string
	Analytics      bool // the objects of the scene are in the stream
	Events         bool // the events are, those that Filter lets through
	Filter         FilterSpec
	SessionTimeout time.Duration
}

// FilterSpec is a filter of events as a client wrote it: an event has to pass every
// one of the expressions. Whether they can be read is not known here.
type FilterSpec struct{ Topics, Contents []Expression }

// Expression is a text in a language, with the namespaces its prefixes stood
// for where it was written.
type Expression struct {
	Dialect, Text string
	Prefixes      map[string]string
}

// Check refuses a filter that is too large to be kept, or read. SetMetadata calls it,
// and so does whoever takes a filter from a client by another way.
func (f FilterSpec) Check() error {
	all := slices.Concat(f.Topics, f.Contents)
	if len(all) > maxExpressions {
		return fmt.Errorf("%w: a filter of %d expressions: want at most %d", ErrBadSetting, len(all), maxExpressions)
	}
	for _, e := range all {
		if len(e.Text) > maxExpressionLen || len(e.Dialect) > maxExpressionLen {
			return fmt.Errorf("%w: a filter with an expression or a dialect of over %d bytes",
				ErrBadSetting, maxExpressionLen)
		}
		if len(e.Prefixes) > maxPrefixes {
			return fmt.Errorf("%w: a filter with %d prefixes: want at most %d", ErrBadSetting, len(e.Prefixes), maxPrefixes)
		}
		for prefix, namespace := range e.Prefixes {
			if len(prefix) > maxNamespaceLen || len(namespace) > maxNamespaceLen {
				return fmt.Errorf("%w: a filter with a prefix or a namespace of over %d bytes",
					ErrBadSetting, maxNamespaceLen)
			}
		}
	}
	return nil
}

func (m Metadata) clone() Metadata {
	m.Filter = FilterSpec{Topics: cloneExpressions(m.Filter.Topics), Contents: cloneExpressions(m.Filter.Contents)}
	return m
}

func cloneExpressions(all []Expression) []Expression {
	all = slices.Clone(all)
	for i := range all {
		all[i].Prefixes = maps.Clone(all[i].Prefixes)
	}
	return all
}

// MetadataConfigs are the configurations of the metadata stream: one.
func (c *Camera) MetadataConfigs() []Metadata {
	c.mu.Lock()
	defer c.mu.Unlock()
	all := slices.Clone(c.state.metadata)
	for i := range all {
		all[i] = all[i].clone()
	}
	return all
}

// SetMetadata changes the configuration of m's token. Nobody is told: the stream
// reads it again as it goes.
func (c *Camera) SetMetadata(m Metadata) error {
	return c.update(func(s *state) ([]Change, error) {
		have, err := find(s.metadata, m.Token)
		if err != nil {
			return nil, err
		}
		if err := checkNamed(m.Name, m.SessionTimeout); err != nil {
			return nil, err
		}
		if err := m.Filter.Check(); err != nil {
			return nil, err
		}
		*have = m.clone()
		return nil, nil
	})
}
