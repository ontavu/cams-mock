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

package service

import (
	"encoding/xml"
	"fmt"

	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/soap"
)

var mediaOperations = map[string]operation{
	"GetProfiles": {answer: (*server).profiles},
	"GetProfile":  {answer: (*server).profile},
}

type rectangle struct {
	X      int `xml:"x,attr"`
	Y      int `xml:"y,attr"`
	Width  int `xml:"width,attr"`
	Height int `xml:"height,attr"`
}

type videoSource struct {
	Token       string    `xml:"token,attr"`
	Name        string    `xml:"tt:Name"`
	UseCount    int       `xml:"tt:UseCount"`
	SourceToken string    `xml:"tt:SourceToken"`
	Bounds      rectangle `xml:"tt:Bounds"`
}

type videoEncoder struct {
	Token            string  `xml:"token,attr"`
	Name             string  `xml:"tt:Name"`
	UseCount         int     `xml:"tt:UseCount"`
	Encoding         string  `xml:"tt:Encoding"`
	Width            int     `xml:"tt:Resolution>tt:Width"`
	Height           int     `xml:"tt:Resolution>tt:Height"`
	Quality          float64 `xml:"tt:Quality"`
	FrameRate        int     `xml:"tt:RateControl>tt:FrameRateLimit"`
	EncodingInterval int     `xml:"tt:RateControl>tt:EncodingInterval"`
	Bitrate          int     `xml:"tt:RateControl>tt:BitrateLimit"`
	GOP              int     `xml:"tt:H264>tt:GovLength"`
	H264Profile      string  `xml:"tt:H264>tt:H264Profile"`
	// The schema requires a multicast configuration. This one is of nothing.
	MulticastType      string `xml:"tt:Multicast>tt:Address>tt:Type"`
	MulticastAddress   string `xml:"tt:Multicast>tt:Address>tt:IPv4Address"`
	MulticastPort      int    `xml:"tt:Multicast>tt:Port"`
	MulticastTTL       int    `xml:"tt:Multicast>tt:TTL"`
	MulticastAutoStart bool   `xml:"tt:Multicast>tt:AutoStart"`
	SessionTimeout     string `xml:"tt:SessionTimeout"`
}

type profile struct {
	Token   string       `xml:"token,attr"`
	Fixed   bool         `xml:"fixed,attr"`
	Name    string       `xml:"tt:Name"`
	Source  videoSource  `xml:"tt:VideoSourceConfiguration"`
	Encoder videoEncoder `xml:"tt:VideoEncoderConfiguration"`
}

// describe writes a stream the way the media service does. Every stream is
// encoded from the one sensor, whose size is the largest stream's.
func (s *server) describe(p camera.Profile) profile {
	largest := s.camera.Profiles[0]
	return profile{
		Token: p.Token,
		Fixed: true,
		Name:  p.Name,
		Source: videoSource{
			Token:       "source",
			Name:        "source",
			UseCount:    len(s.camera.Profiles),
			SourceToken: "sensor",
			Bounds:      rectangle{Width: largest.Width, Height: largest.Height},
		},
		Encoder: videoEncoder{
			Token:            "encoder-" + p.Token,
			Name:             "encoder-" + p.Token,
			UseCount:         1,
			Encoding:         "H264",
			Width:            p.Width,
			Height:           p.Height,
			Quality:          5,
			FrameRate:        p.FrameRate,
			EncodingInterval: 1,
			Bitrate:          p.Bitrate,
			GOP:              p.GOP,
			H264Profile:      "Main",
			MulticastType:    "IPv4",
			MulticastAddress: "0.0.0.0",
			SessionTimeout:   "PT60S",
		},
	}
}

func (s *server) profiles(request) (any, error) {
	reply := struct {
		XMLName  xml.Name  `xml:"trt:GetProfilesResponse"`
		Profiles []profile `xml:"trt:Profiles"`
	}{}
	for _, p := range s.camera.Profiles {
		reply.Profiles = append(reply.Profiles, s.describe(p))
	}
	return reply, nil
}

func (s *server) profile(r request) (any, error) {
	token := r.args.Child(namespaceMedia, "ProfileToken").Value()
	p, ok := s.camera.Profile(token)
	if !ok {
		return nil, fmt.Errorf("%w: %.40q", soap.NoProfile, token)
	}
	return struct {
		XMLName xml.Name `xml:"trt:GetProfileResponse"`
		Profile profile  `xml:"trt:Profile"`
	}{Profile: s.describe(p)}, nil
}
