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

package media_test

import (
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/onvif/v2/sdk"
)

func TestStreamURI(t *testing.T) {
	l := start(t, withAAC, func(spec *camera.Spec) { spec.Host = "2001:db8::7" })
	at := func(profile, protocol, want string) {
		t.Helper()
		l.answers(t, streamURI("RTP-Unicast", protocol, profile), `trt:GetStreamUriResponse
  trt:MediaUri
    tt:Uri "`+want+`"
    tt:InvalidAfterConnect "false"
    tt:InvalidAfterReboot "false"
    tt:Timeout "PT0S"
`)
	}
	at("main", "UDP", "rtsp://[2001:db8::7]:8554/lab-1/main")
	at("sub", "RTSP", "rtsp://[2001:db8::7]:8554/lab-1/sub")
	at("mjpeg", "HTTP", "http://[2001:db8::7]:8081/lab-1/mjpeg") // the port of the web service

	for _, setup := range [][]string{
		{"000", "TCP"}, {"00", "UDP"}, {"0000", "UDP"}, {"0", "UDP"},
		{"RTP-Multicast", "UDP"}, {"RTP-Unicast", "TCP"}, {"RTP-Unicast", "udp"}, {"RTP-Unicast", ""}, {"", "UDP"}, {"RTP_unicast", "UDP"},
	} {
		l.refuses(t, streamURI(setup[0], setup[1], "main"), badSetup)
		// The profile is looked at first, and what it lacks last.
		l.refuses(t, streamURI(setup[0], setup[1], "none"), noProfile)
		l.refuses(t, streamURI(setup[0], setup[1], "mine"), badSetup)
	}

	// A source and its encoder make a stream, of pictures or of sound, and nothing less.
	add := func(kind, token string) {
		t.Helper()
		l.accepts(t, element("Add"+kind+"Configuration", "ProfileToken", "mine", "ConfigurationToken", token))
	}
	remove := func(kind string) {
		t.Helper()
		l.accepts(t, element("Remove"+kind+"Configuration", "ProfileToken", "mine"))
	}
	none := func() {
		t.Helper()
		l.refuses(t, streamURI("RTP-Unicast", "UDP", "mine"), incomplete)
	}
	none()
	add("Metadata", "metadata")
	none()
	add("VideoSource", "video-source")
	none()
	add("AudioEncoder", "audio-encoder")
	none()
	add("VideoEncoder", "video-encoder-1")
	at("mine", "UDP", "rtsp://[2001:db8::7]:8554/lab-1/mine")
	remove("VideoSource")
	none()
	add("AudioSource", "audio-source")
	at("mine", "UDP", "rtsp://[2001:db8::7]:8554/lab-1/mine")
	remove("VideoEncoder")
	at("mine", "UDP", "rtsp://[2001:db8::7]:8554/lab-1/mine")
	remove("AudioEncoder")
	none()
}

// cams-agent has its streams from these functions of onvif/v2, whose requests are not what
// the schema says, and plays the profiles that have an address.
func TestStreamsOfTheAgent(t *testing.T) {
	for name, change := range map[string]func(*camera.Spec){"with sound": withAAC, "without": func(*camera.Spec) {}} {
		t.Run(name, func(t *testing.T) {
			l := start(t, change)
			l.accepts(t, element("DeleteProfile", "ProfileToken", "mine")) // it is empty, and has no stream
			profiles, ok := sdk.NewProfileS(l.server.Client(t, "viewer"))
			if !ok {
				t.Fatal("the client finds no Profile S")
			}
			got := map[string]string{}
			for token, p := range profiles.FetchMediaProfiles(t.Context()).Profiles {
				v := p.Profile.VideoEncoderConfiguration
				got[string(token)] = fmt.Sprintf("%s %dx%d %d %s", v.Encoding, v.Resolution.Width, v.Resolution.Height, v.H264.GovLength, p.Uris.Stream.Uri)
			}
			if want := map[string]string{
				"main":  "H264 1280x720 25 rtsp://127.0.0.1:8554/lab-1/main",
				"sub":   "H264 640x360 25 rtsp://127.0.0.1:8554/lab-1/sub",
				"mjpeg": "JPEG 640x360 0 rtsp://127.0.0.1:8554/lab-1/mjpeg",
			}; !maps.Equal(got, want) {
				t.Errorf("the agent has the profiles\n%q, want\n%q", got, want)
			}
		})
	}
}

func TestSynchronizationPoint(t *testing.T) {
	l := start(t)
	l.accepts(t, element("SetSynchronizationPoint", "ProfileToken", " sub "))
	l.accepts(t, element("SetSynchronizationPoint", "ProfileToken", "mine"))
	if want := []string{"lab-1/sub", "lab-1/mine"}; !slices.Equal(l.streams.asked, want) {
		t.Errorf("the streams were asked for %q, want %q", l.streams.asked, want)
	}
	// The name is that of the camera, whichever it is.
	yard := start(t, func(spec *camera.Spec) { spec.Name = "yard" })
	yard.accepts(t, element("SetSynchronizationPoint", "ProfileToken", "sub"))
	if want := []string{"yard/sub"}; !slices.Equal(yard.streams.asked, want) {
		t.Errorf("the streams were asked for %q, want %q", yard.streams.asked, want)
	}
}
