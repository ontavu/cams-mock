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
	"github.com/ontavu/cams-mock/internal/soap"
)

// The words for a stream that is not multicast.
const (
	unicast = "RTP-Unicast" // of tt:StreamType

	// unicastOfSDK is no word of the schema, but what FetchMediaProfiles and FetchStreamURI
	// of github.com/ontavu/onvif/v2/sdk send, up to v2.0.2, and so cams-agent, which
	// has no stream without it. It is to go once they send RTP-Unicast.
	unicastOfSDK = "000"
)

// getStreamURI gives an address that is good for ever, Media 5.15.1.
func (s *service) getStreamURI(e *etree.Element) (any, error) {
	token, err := mandatory(e, "ProfileToken")
	if err != nil {
		return nil, err
	}
	stream, err := mandatory(e, "StreamSetup/Stream")
	if err != nil {
		return nil, err
	}
	protocol, err := mandatory(e, "StreamSetup/Transport/Protocol")
	if err != nil {
		return nil, err
	}
	profile, err := s.cam.Profile(token)
	if err != nil {
		return nil, err
	}
	// The setups of Media table 69. TCP is not one, though the schema has the word.
	if stream != unicast && stream != unicastOfSDK || !slices.Contains([]string{"UDP", "RTSP", "HTTP"}, protocol) {
		return nil, soap.Invalid("ter:InvalidStreamSetup",
			"%.64q over %.64q: want %s over UDP, RTSP or HTTP", stream, protocol, unicast)
	}
	pictures := profile.VideoSource != "" && profile.VideoEncoder != ""
	sound := profile.AudioSource != "" && profile.AudioEncoder != ""
	if !pictures && !sound {
		return nil, &soap.Fault{Receiver: true, Subcodes: []string{"ter:Action", "ter:IncompleteConfiguration"},
			Reason: "the profile has no source with its encoder, of pictures or of sound"}
	}
	type uri struct {
		Address             string `xml:"tt:Uri"`
		InvalidAfterConnect bool   `xml:"tt:InvalidAfterConnect"`
		InvalidAfterReboot  bool   `xml:"tt:InvalidAfterReboot"`
		Timeout             string `xml:"tt:Timeout"`
	}
	return struct {
		XMLName xml.Name `xml:"trt:GetStreamUriResponse"`
		URI     uri      `xml:"trt:MediaUri"`
	}{URI: uri{Address: s.cam.StreamURL(profile.Token, protocol == "HTTP"), Timeout: "PT0S"}}, nil
}

func (s *service) setSynchronizationPoint(e *etree.Element) (any, error) {
	token, err := mandatory(e, "ProfileToken")
	if err != nil {
		return nil, err
	}
	profile, err := s.cam.Profile(token)
	if err != nil {
		return nil, err
	}
	s.streams.Synchronize(s.cam.Name(), profile.Token)
	return replyTo(e), nil
}
