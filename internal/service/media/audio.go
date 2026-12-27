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

	"github.com/beevik/etree"
	"github.com/ontavu/cams-mock/internal/camera"
)

func (s *service) getAudioSources(*etree.Element) (any, error) {
	type source struct {
		Token    string `xml:"token,attr"`
		Channels int    `xml:"tt:Channels"`
	}
	var reply struct {
		XMLName xml.Name `xml:"trt:GetAudioSourcesResponse"`
		Sources []source `xml:"trt:AudioSources"`
	}
	token, _ := s.cam.AudioSource()
	for _, encoder := range s.cam.AudioEncoders() { // one, of the one source
		reply.Sources = append(reply.Sources, source{token, encoder.Mode.Channels})
	}
	return reply, nil
}

// audioSources are the configurations of the one source of sound, Media 5.7. Only the name
// of one can change.
func (s *service) audioSources() kind[camera.SourceConfig] {
	const slot = camera.SlotAudioSource
	return kind[camera.SourceConfig]{
		service: s, name: "AudioSource", slot: slot,
		all:   func() []camera.SourceConfig { return s.cam.SourceConfigs(slot) },
		token: func(c camera.SourceConfig) string { return c.Token },
		element: func(c camera.SourceConfig) any {
			return struct {
				entity
				SourceToken string `xml:"tt:SourceToken"`
			}{s.entity(slot, c.Token, c.Name), c.Source}
		},
		options: func() any {
			token, _ := s.cam.AudioSource()
			return struct {
				Tokens string `xml:"tt:InputTokensAvailable"`
			}{token}
		},
		change: func(c *camera.SourceConfig, in *sent) {
			c.Name, c.Source = in.text("Name"), in.text("SourceToken")
		},
		save: func(c camera.SourceConfig) error { return s.cam.SetSourceConfig(slot, c) },
	}
}

// sound is how an encoder is set, in the words and units of Media 5.23.27.
type sound struct {
	Encoding   string `xml:"tt:Encoding"`
	Bitrate    int    `xml:"tt:Bitrate"`    // kbit/s
	SampleRate int    `xml:"tt:SampleRate"` // kHz
}

func soundOf(m camera.AudioMode) sound {
	encoding := string(m.Codec)
	if m.Codec == camera.PCMU || m.Codec == camera.PCMA {
		encoding = "G711" // both laws have one name
	}
	return sound{encoding, m.Bitrate, (m.SampleRate + 500) / 1000}
}

// audioEncoders are the configurations of the audio encoder, Media 5.8. The clip has one
// mode, which cannot change.
func (s *service) audioEncoders() kind[camera.AudioEncoder] {
	const slot = camera.SlotAudioEncoder
	return kind[camera.AudioEncoder]{
		service: s, name: "AudioEncoder", slot: slot,
		all:   s.cam.AudioEncoders,
		token: func(c camera.AudioEncoder) string { return c.Token },
		element: func(c camera.AudioEncoder) any {
			return struct {
				entity
				sound
				session
			}{s.entity(slot, c.Token, c.Name), soundOf(c.Mode), newSession(c.SessionTimeout)}
		},
		options: s.audioEncoderOptions,
		change: func(c *camera.AudioEncoder, in *sent) {
			c.Name = in.text("Name")
			c.SessionTimeout = in.duration("SessionTimeout")
			wanted := sound{in.text("Encoding"), in.integer("Bitrate"), in.integer("SampleRate")}
			if have := soundOf(c.Mode); wanted != have {
				in.refuse("the sound is %s at %d kbit/s and %d kHz, and nothing else", have.Encoding, have.Bitrate, have.SampleRate)
			}
		},
		save: s.cam.SetAudioEncoder,
	}
}

func (s *service) audioEncoderOptions() any {
	type option struct {
		Encoding    string `xml:"tt:Encoding"`
		Bitrates    []int  `xml:"tt:BitrateList>tt:Items"`
		SampleRates []int  `xml:"tt:SampleRateList>tt:Items"`
	}
	var o struct {
		Options []option `xml:"tt:Options"`
	}
	for _, encoder := range s.cam.AudioEncoders() {
		have := soundOf(encoder.Mode)
		o.Options = append(o.Options, option{have.Encoding, []int{have.Bitrate}, []int{have.SampleRate}})
	}
	return o
}
