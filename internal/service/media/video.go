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

package media

import (
	"encoding/xml"
	"slices"

	"github.com/beevik/etree"
	"github.com/ontavu/cams-mock/internal/camera"
)

// everyPicture is the only encoding interval: the clips are sent as they are.
const everyPicture = 1

type resolution struct {
	Width  int `xml:"tt:Width"`
	Height int `xml:"tt:Height"`
}

// intRange is a tt:IntRange, both ends included.
type intRange struct {
	Min int `xml:"tt:Min"`
	Max int `xml:"tt:Max"`
}

func (r intRange) holds(n int) bool { return r.Min <= n && n <= r.Max }

// adapt gives what is the nearest to n in the range.
func (r intRange) adapt(n int) int { return min(max(n, r.Min), r.Max) }

func frameRates(m camera.VideoMode) intRange { return intRange{1, m.MaxFrameRate()} }

func bitrates() intRange { return intRange{camera.MinBitrate, camera.MaxBitrate} }

func (s *service) getVideoSources(*etree.Element) (any, error) {
	type source struct {
		Token      string     `xml:"token,attr"`
		Framerate  float64    `xml:"tt:Framerate"`
		Resolution resolution `xml:"tt:Resolution"`
	}
	token, largest := s.cam.VideoSource()
	return struct {
		XMLName xml.Name `xml:"trt:GetVideoSourcesResponse"`
		Source  source   `xml:"trt:VideoSources"`
	}{Source: source{token, largest.FPS, resolution{largest.Width, largest.Height}}}, nil
}

type videoSource struct {
	entity
	SourceToken string `xml:"tt:SourceToken"`
	Bounds      struct {
		X      int `xml:"x,attr"`
		Y      int `xml:"y,attr"`
		Width  int `xml:"width,attr"`
		Height int `xml:"height,attr"`
	} `xml:"tt:Bounds"`
}

type videoSourceOptions struct {
	Bounds struct {
		X      intRange `xml:"tt:XRange"`
		Y      intRange `xml:"tt:YRange"`
		Width  intRange `xml:"tt:WidthRange"`
		Height intRange `xml:"tt:HeightRange"`
	} `xml:"tt:BoundsRange"`
	Tokens string `xml:"tt:VideoSourceTokensAvailable"`
}

// videoSources are the configurations of the one source of pictures, Media 5.4. The
// pictures of a clip are taken whole: only the name of one can change.
func (s *service) videoSources() kind[camera.SourceConfig] {
	const slot = camera.SlotVideoSource
	return kind[camera.SourceConfig]{
		service: s, name: "VideoSource", slot: slot,
		all:   func() []camera.SourceConfig { return s.cam.SourceConfigs(slot) },
		token: func(c camera.SourceConfig) string { return c.Token },
		element: func(c camera.SourceConfig) any {
			v := videoSource{entity: s.entity(slot, c.Token, c.Name), SourceToken: c.Source}
			v.Bounds.Width, v.Bounds.Height = c.Width, c.Height
			return v
		},
		options: func() any {
			var o videoSourceOptions
			token, largest := s.cam.VideoSource()
			o.Bounds.Width = intRange{largest.Width, largest.Width}
			o.Bounds.Height = intRange{largest.Height, largest.Height}
			o.Tokens = token
			return o
		},
		change: func(c *camera.SourceConfig, in *sent) {
			c.Name, c.Source = in.text("Name"), in.text("SourceToken")
			bound := func(name string) int {
				return in.parseInteger("the bound "+name, in.attribute(in.FindElement("Bounds"), name))
			}
			if x, y := bound("x"), bound("y"); x != 0 || y != 0 {
				in.refuse("the bounds start at %d, %d: want the whole picture, from 0, 0", x, y)
			}
			c.Width, c.Height = bound("width"), bound("height")
		},
		save: func(c camera.SourceConfig) error { return s.cam.SetSourceConfig(slot, c) },
	}
}

// getGuaranteedNumber has no count by codec: any of the encoders can be set to any mode,
// and they are all played at once, Media 5.5.6.
func (s *service) getGuaranteedNumber(e *etree.Element) (any, error) {
	token, err := mandatory(e, "ConfigurationToken")
	if err != nil {
		return nil, err
	}
	if _, err := s.videoSources().find(token); err != nil {
		return nil, err
	}
	return struct {
		XMLName xml.Name `xml:"trt:GetGuaranteedNumberOfVideoEncoderInstancesResponse"`
		Total   int      `xml:"trt:TotalNumber"`
	}{Total: len(s.cam.VideoEncoders())}, nil
}

type videoEncoder struct {
	entity
	Encoding    camera.Codec `xml:"tt:Encoding"` // H265 too, which the schema has not
	Resolution  resolution   `xml:"tt:Resolution"`
	Quality     float64      `xml:"tt:Quality"`
	RateControl struct {
		FrameRate int `xml:"tt:FrameRateLimit"`
		Interval  int `xml:"tt:EncodingInterval"`
		Bitrate   int `xml:"tt:BitrateLimit"`
	} `xml:"tt:RateControl"`
	H264 *h264 `xml:"tt:H264"` // nil for another codec
	session
}

type h264 struct {
	GOP     int    `xml:"tt:GovLength"`
	Profile string `xml:"tt:H264Profile"`
}

// videoEncoders are the configurations of the video encoders, Media 5.5. The clips are
// encoded beforehand: to set one is to choose among the modes of the camera.
func (s *service) videoEncoders() kind[camera.VideoEncoder] {
	const slot = camera.SlotVideoEncoder
	return kind[camera.VideoEncoder]{
		service: s, name: "VideoEncoder", slot: slot,
		all:   s.cam.VideoEncoders,
		token: func(c camera.VideoEncoder) string { return c.Token },
		element: func(c camera.VideoEncoder) any {
			v := videoEncoder{
				entity:     s.entity(slot, c.Token, c.Name),
				Encoding:   c.Mode.Codec,
				Resolution: resolution{c.Mode.Width, c.Mode.Height},
				Quality:    c.Quality,
				session:    newSession(c.SessionTimeout),
			}
			v.RateControl.FrameRate, v.RateControl.Interval, v.RateControl.Bitrate = c.FrameRate, c.Interval, c.Bitrate
			if c.Mode.Codec == camera.H264 {
				v.H264 = &h264{c.Mode.GOP, c.Mode.Profile}
			}
			return v
		},
		options: s.videoEncoderOptions,
		change:  s.changeVideoEncoder,
		save:    s.cam.SetVideoEncoder,
	}
}

type videoEncoderOptions struct {
	Quality   intRange      `xml:"tt:QualityRange"`
	JPEG      *codecOptions `xml:"tt:JPEG"`
	H264      *codecOptions `xml:"tt:H264"`
	Extension struct {
		JPEG *codecOptions `xml:"tt:JPEG"`
		H264 *codecOptions `xml:"tt:H264"`
	} `xml:"tt:Extension"`
}

// codecOptions are a tt:JpegOptions or a tt:H264Options, and in the Extension, where there
// is a range of bitrates, a tt:JpegOptions2 or a tt:H264Options2.
type codecOptions struct {
	Resolutions []resolution `xml:"tt:ResolutionsAvailable"`
	GOPs        *intRange    `xml:"tt:GovLengthRange"` // of H.264 alone
	FrameRates  intRange     `xml:"tt:FrameRateRange"`
	Intervals   intRange     `xml:"tt:EncodingIntervalRange"`
	Profiles    []string     `xml:"tt:H264ProfilesSupported"` // of H.264 alone
	Bitrates    *intRange    `xml:"tt:BitrateRange"`
}

// videoEncoderOptions leaves H.265 out: the schema has no place for it.
func (s *service) videoEncoderOptions() any {
	o := videoEncoderOptions{
		Quality: intRange{camera.MinQuality, camera.MaxQuality},
		JPEG:    s.codecOptions(camera.JPEG),
		H264:    s.codecOptions(camera.H264),
	}
	o.Extension.JPEG, o.Extension.H264 = o.JPEG.withBitrates(), o.H264.withBitrates()
	return o
}

// codecOptions are the ranges that hold all the modes of a codec, or nil when there is none.
func (s *service) codecOptions(codec camera.Codec) *codecOptions {
	modes := slices.DeleteFunc(s.cam.VideoModes(), func(m camera.VideoMode) bool { return m.Codec != codec })
	if len(modes) == 0 {
		return nil
	}
	o := &codecOptions{FrameRates: frameRates(modes[0]), Intervals: intRange{everyPicture, everyPicture}}
	for _, m := range modes {
		if size := (resolution{m.Width, m.Height}); !slices.Contains(o.Resolutions, size) {
			o.Resolutions = append(o.Resolutions, size)
		}
		o.FrameRates.Max = max(o.FrameRates.Max, m.MaxFrameRate())
	}
	if codec != camera.H264 {
		return o
	}
	o.GOPs = &intRange{modes[0].GOP, modes[0].GOP}
	for _, m := range modes {
		o.GOPs.Min, o.GOPs.Max = min(o.GOPs.Min, m.GOP), max(o.GOPs.Max, m.GOP)
		if !slices.Contains(o.Profiles, m.Profile) {
			o.Profiles = append(o.Profiles, m.Profile)
		}
	}
	return o
}

func (o *codecOptions) withBitrates() *codecOptions {
	if o == nil {
		return nil
	}
	more, all := *o, bitrates()
	more.Bitrates = &all
	return &more
}

// changeVideoEncoder takes any combination of what the options say, Media 5.5.5: the length
// of the GOP and the profile of H.264 may be those of another mode than the one of that
// size, and then the mode's own are what the encoder has.
func (s *service) changeVideoEncoder(c *camera.VideoEncoder, in *sent) {
	c.Name = in.text("Name")
	codec := camera.Codec(in.text("Encoding"))
	size := resolution{in.integer("Resolution/Width"), in.integer("Resolution/Height")}
	c.Quality = in.number("Quality")
	c.SessionTimeout = in.duration("SessionTimeout")
	if in.has("RateControl") {
		c.FrameRate = in.integer("RateControl/FrameRateLimit")
		c.Interval = in.integer("RateControl/EncodingInterval")
		c.Bitrate = in.integer("RateControl/BitrateLimit")
	}
	var specific h264
	hasSpecific := codec == camera.H264 && in.has("H264") // some clients send it, empty, for JPEG
	if hasSpecific {
		specific = h264{in.integer("H264/GovLength"), in.text("H264/H264Profile")}
	}

	mode, ok := s.chooseMode(c.Mode, codec, size, specific.GOP)
	if !ok {
		in.refuse("there is no %.64q in %dx%d: want what is in the options", codec, size.Width, size.Height)
		return
	}
	if hasSpecific {
		if o := s.codecOptions(camera.H264); !o.GOPs.holds(specific.GOP) || !slices.Contains(o.Profiles, specific.Profile) {
			in.refuse("there is no H264 of the profile %.64q with a GovLength of %d: want what is in the options",
				specific.Profile, specific.GOP)
		}
	}
	c.Mode = mode
	// Adapted and not refused, Media 5.5.5, be it because the new mode is slower.
	c.FrameRate = frameRates(mode).adapt(c.FrameRate)
	c.Interval = everyPicture
	c.Bitrate = bitrates().adapt(c.Bitrate)
}

// chooseMode finds a mode by its codec and size: of several, the one that the encoder has,
// or else one of that GOP, or else the first. H.265 is not in the options, and is only for
// the encoder that has it.
func (s *service) chooseMode(have camera.VideoMode, codec camera.Codec, size resolution, gop int) (camera.VideoMode, bool) {
	modes := slices.DeleteFunc(s.cam.VideoModes(), func(m camera.VideoMode) bool {
		return m.Codec != codec || size != resolution{m.Width, m.Height} || m.Codec == camera.H265 && m != have
	})
	if len(modes) == 0 {
		return camera.VideoMode{}, false
	}
	if slices.Contains(modes, have) {
		return have, true
	}
	i := slices.IndexFunc(modes, func(m camera.VideoMode) bool { return m.GOP == gop })
	return modes[max(i, 0)], true
}
