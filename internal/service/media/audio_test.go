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
	"testing"
	"time"

	"github.com/ontavu/cams-mock/internal/camera"
)

func TestSetAudioEncoder(t *testing.T) {
	for _, test := range []struct {
		mode           camera.AudioMode
		encoding       string
		rate           string // in kHz
		channels       string
		bitrate, other string
	}{
		{camera.AudioMode{Codec: camera.PCMU, SampleRate: 8000, Channels: 1, Bitrate: 64}, "G711", "8", "1", "64", "AAC"},
		{camera.AudioMode{Codec: camera.PCMA, SampleRate: 8000, Channels: 1, Bitrate: 64}, "G711", "8", "1", "64", "PCMA"},
		{camera.AudioMode{Codec: camera.AAC, SampleRate: 44100, Channels: 2, Bitrate: 128}, "AAC", "44", "2", "128", "G711"},
		{camera.AudioMode{Codec: camera.AAC, SampleRate: 22050, Channels: 1, Bitrate: 32}, "AAC", "22", "1", "32", "G726"},
		{camera.AudioMode{Codec: camera.AAC, SampleRate: 7500, Channels: 1, Bitrate: 32}, "AAC", "8", "1", "32", ""},
	} {
		l := start(t, func(spec *camera.Spec) { spec.Audio = test.mode })
		tree := put(t, put(t, put(t, audioEncoder, `"AAC"`, `"`+test.encoding+`"`), `"128"`, `"`+test.bitrate+`"`), `"44"`, `"`+test.rate+`"`)
		has := func(tree string) {
			t.Helper()
			l.answers(t, element("GetAudioEncoderConfiguration", "ConfigurationToken", "audio-encoder"),
				nest("trt:GetAudioEncoderConfigurationResponse", "trt:Configuration"+tree))
		}
		has(tree)
		l.answers(t, "<trt:GetAudioSources/>", `trt:GetAudioSourcesResponse
  trt:AudioSources token="audio"
    tt:Channels "`+test.channels+`"
`)
		l.answers(t, "<trt:GetAudioEncoderConfigurationOptions/>", `trt:GetAudioEncoderConfigurationOptionsResponse
  trt:Options
    tt:Options
      tt:Encoding "`+test.encoding+`"
      tt:BitrateList
        tt:Items "`+test.bitrate+`"
      tt:SampleRateList
        tt:Items "`+test.rate+`"
`)

		request := put(t, put(t, put(t, setAudioEncoder, "AAC", test.encoding), "<tt:Bitrate>128", "<tt:Bitrate>"+test.bitrate),
			"<tt:SampleRate>44", "<tt:SampleRate>"+test.rate)
		l.accepts(t, request)
		has(tree)
		l.accepts(t, put(t, put(t, request, "<tt:Name>audio-encoder", "<tt:Name>é"), "PT1M", "PT5S"))
		has(put(t, put(t, tree, nameTree("audio-encoder"), nameTree("é")), "PT1M", "PT5S"))
		want := camera.AudioEncoder{Token: "audio-encoder", Name: "é", Mode: test.mode, SessionTimeout: 5 * time.Second}
		if got := l.cam.AudioEncoders()[0]; got != want {
			t.Errorf("the encoder is %+v, want %+v", got, want)
		}
		l.refuses(t, put(t, request, "<tt:Encoding>"+test.encoding, "<tt:Encoding>"+test.other), configModify)
		l.refuses(t, put(t, request, "<tt:Bitrate>"+test.bitrate, "<tt:Bitrate>63"), configModify)
		l.refuses(t, put(t, request, "<tt:SampleRate>"+test.rate, fmt.Sprintf("<tt:SampleRate>%d", test.mode.SampleRate)), configModify)
	}
}
