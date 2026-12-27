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
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/beevik/etree"
	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/service/media"
	"github.com/ontavu/cams-mock/internal/service/servicetest"
	"github.com/ontavu/cams-mock/internal/soap"
)

// Of a source configuration, the name alone can change.
func TestSetSource(t *testing.T) {
	l := start(t, withAAC)
	for _, test := range []struct {
		request, kind, tree string
		slot                camera.Slot
	}{
		{setVideoSource, "VideoSource", videoSource, camera.SlotVideoSource},
		{setAudioSource, "AudioSource", audioSource, camera.SlotAudioSource},
	} {
		request, slot := test.request, test.slot
		want := l.cam.SourceConfigs(slot)
		has := func() {
			t.Helper()
			if got := l.cam.SourceConfigs(slot); !slices.Equal(got, want) {
				t.Errorf("the configuration is %+v, want %+v", got, want)
			}
			l.answers(t, element("Get"+test.kind+"Configuration", "ConfigurationToken", want[0].Token),
				nest("trt:Get"+test.kind+"ConfigurationResponse", "trt:Configuration"+put(t, test.tree, nameTree(want[0].Token), nameTree(want[0].Name))))
		}
		l.accepts(t, request)
		has()
		for _, name := range []string{"Côté rue", ""} {
			want[0].Name = name
			l.accepts(t, put(t, request, "<tt:Name>"+want[0].Token, "<tt:Name>"+name))
			has()
		}
	}
	l.accepts(t, put(t, setVideoSource, `width="1280"`, `width=" 1280 "`))
	l.refuses(t, put(t, setAudioSource, "<tt:SourceToken>audio", "<tt:SourceToken>video"), configModify)
	for old, new := range map[string]string{
		"<tt:SourceToken>video": "<tt:SourceToken>other", `x="0"`: `x="1"`, `y="0"`: `y="-1"`,
		`width="1280"`: `width="640"`, `height="720"`: `height="721"`,
	} {
		l.refuses(t, put(t, setVideoSource, old, new), configModify)
	}
}

// encoder gives a camera's first video encoder.
func (l *lab) encoder() camera.VideoEncoder { return l.cam.VideoEncoders()[0] }

func TestSetVideoEncoder(t *testing.T) {
	modes := servicetest.Camera(t).VideoModes()
	large, small, jpeg := modes[0], modes[1], modes[2]
	toSmall := func(request string) string {
		return put(t, request, "<tt:Width>1280</tt:Width><tt:Height>720", "<tt:Width>640</tt:Width><tt:Height>360")
	}
	toJPEG := func(request string) string { return toSmall(put(t, request, "H264", "JPEG")) }
	between := func(request, start, end string) string {
		from := strings.Index(request, start)
		to := strings.Index(request, end)
		if from < 0 || to < from {
			t.Fatalf("there is no %s to %s in %s", start, end, request)
		}
		return request[:from] + request[to+len(end):]
	}
	withoutRate := between(setVideoEncoder, "<tt:RateControl>", "</tt:RateControl>")
	without264 := between(setVideoEncoder, "<tt:H264>", "</tt:H264>")

	const get = "<trt:GetVideoEncoderConfiguration><trt:ConfigurationToken>video-encoder-1</trt:ConfigurationToken></trt:GetVideoEncoderConfiguration>"
	has := func(t *testing.T, l *lab, want camera.VideoEncoder) {
		t.Helper()
		if got := l.encoder(); got != want {
			t.Errorf("the encoder is %+v, want %+v", got, want)
		}
		l.answers(t, get, nest("trt:GetVideoEncoderConfigurationResponse", "trt:Configuration"+encoderTree(want)))
	}
	first := camera.VideoEncoder{Token: "video-encoder-1", Name: "video-encoder-1", Mode: large, Quality: 3, FrameRate: 25,
		Interval: 1, Bitrate: 2048, SessionTimeout: time.Minute}
	for name, test := range map[string]struct {
		request string
		change  func(*camera.VideoEncoder)
	}{
		"as it is":         {setVideoEncoder, func(*camera.VideoEncoder) {}},
		"a name":           {put(t, setVideoEncoder, "<tt:Name>video-encoder-1", "<tt:Name>é"), func(v *camera.VideoEncoder) { v.Name = "é" }},
		"another size":     {toSmall(setVideoEncoder), func(v *camera.VideoEncoder) { v.Mode = small }},
		"JPEG":             {toJPEG(withoutRate), func(v *camera.VideoEncoder) { v.Mode, v.FrameRate = jpeg, 10 }},
		"a quality":        {put(t, setVideoEncoder, "<tt:Quality>3", "<tt:Quality>4.5"), func(v *camera.VideoEncoder) { v.Quality = 4.5 }},
		"the best quality": {put(t, setVideoEncoder, "<tt:Quality>3", "<tt:Quality> 5 "), func(v *camera.VideoEncoder) { v.Quality = 5 }},
		"a timeout":        {put(t, setVideoEncoder, "PT1M", "PT10S"), func(v *camera.VideoEncoder) { v.SessionTimeout = 10 * time.Second }},

		// The specifics of H.264 say nothing of JPEG: the client of onvif/v2 sends them empty.
		"JPEG, with those of H.264": {
			put(t, put(t, toJPEG(setVideoEncoder), "<tt:GovLength>25", "<tt:GovLength>0"), "<tt:H264Profile>Main", "<tt:H264Profile>"),
			func(v *camera.VideoEncoder) { v.Mode, v.FrameRate = jpeg, 10 },
		},

		// Media 5.5.5: the rate control is adapted, and never refused.
		"a lower rate": {put(t, setVideoEncoder, "<tt:FrameRateLimit>25", "<tt:FrameRateLimit>5"), func(v *camera.VideoEncoder) { v.FrameRate = 5 }},
		"no rate":      {put(t, setVideoEncoder, "<tt:FrameRateLimit>25", "<tt:FrameRateLimit>0"), func(v *camera.VideoEncoder) { v.FrameRate = 1 }},
		"too much": {put(t, setVideoEncoder, "<tt:FrameRateLimit>25</tt:FrameRateLimit><tt:EncodingInterval>1</tt:EncodingInterval><tt:BitrateLimit>2048",
			"<tt:FrameRateLimit>26</tt:FrameRateLimit><tt:EncodingInterval>2</tt:EncodingInterval><tt:BitrateLimit>8193"),
			func(v *camera.VideoEncoder) { v.Bitrate = 8192 }},
		"too little": {put(t, setVideoEncoder, "<tt:FrameRateLimit>25</tt:FrameRateLimit><tt:EncodingInterval>1</tt:EncodingInterval><tt:BitrateLimit>2048",
			"<tt:FrameRateLimit>-1</tt:FrameRateLimit><tt:EncodingInterval>0</tt:EncodingInterval><tt:BitrateLimit>63"),
			func(v *camera.VideoEncoder) { v.FrameRate, v.Bitrate = 1, 64 }},
	} {
		t.Run(name, func(t *testing.T) {
			l := start(t)
			l.accepts(t, test.request)
			want := first
			test.change(&want)
			has(t, l, want)
		})
	}

	// An optional element that is absent leaves what was there.
	t.Run("absent", func(t *testing.T) {
		l := start(t)
		want := first
		want.FrameRate, want.Bitrate = 12, 512
		if err := l.cam.SetVideoEncoder(want); err != nil {
			t.Fatal(err)
		}
		for _, request := range []string{withoutRate, between(withoutRate, "<tt:H264>", "</tt:H264>")} {
			l.accepts(t, request)
			has(t, l, want)
		}
		l.accepts(t, without264)
		has(t, l, first)
	})

	// Each of the encoders is read and set by its token.
	t.Run("the second", func(t *testing.T) {
		l := start(t)
		l.accepts(t, put(t, put(t, put(t, toSmall(setVideoEncoder), `token="video-encoder-1"`, `token="video-encoder-2"`),
			"<tt:Name>video-encoder-1", "<tt:Name>é"), "<tt:Quality>3", "<tt:Quality>4.5"))
		want := camera.VideoEncoder{Token: "video-encoder-2", Name: "é", Mode: small, Quality: 4.5, FrameRate: 25,
			Interval: 1, Bitrate: 2048, SessionTimeout: time.Minute}
		l.answers(t, element("GetVideoEncoderConfiguration", "ConfigurationToken", "video-encoder-2"),
			nest("trt:GetVideoEncoderConfigurationResponse", "trt:Configuration"+encoderTree(want)))
		has(t, l, first)
	})

	// The whole of it differs from what it was, but for the token and what cannot change.
	t.Run("all", func(t *testing.T) {
		l := start(t, mixed)
		l.accepts(t, `<trt:SetVideoEncoderConfiguration><trt:Configuration token="video-encoder-1"><tt:Name>é</tt:Name><tt:UseCount>9</tt:UseCount>`+
			`<tt:Encoding>H264</tt:Encoding><tt:Resolution><tt:Width>640</tt:Width><tt:Height>360</tt:Height></tt:Resolution><tt:Quality>4.5</tt:Quality>`+
			`<tt:RateControl><tt:FrameRateLimit>4</tt:FrameRateLimit><tt:EncodingInterval>1</tt:EncodingInterval><tt:BitrateLimit>512</tt:BitrateLimit></tt:RateControl>`+
			`<tt:H264><tt:GovLength>14</tt:GovLength><tt:H264Profile>High</tt:H264Profile></tt:H264>`+multicastSent+
			`<tt:SessionTimeout>PT10S</tt:SessionTimeout></trt:Configuration></trt:SetVideoEncoderConfiguration>`)
		l.answers(t, get, `trt:GetVideoEncoderConfigurationResponse
  trt:Configuration token="video-encoder-1"
    tt:Name "é"
    tt:UseCount "1"
    tt:Encoding "H264"
    tt:Resolution
      tt:Width "640"
      tt:Height "360"
    tt:Quality "4.5"
    tt:RateControl
      tt:FrameRateLimit "4"
      tt:EncodingInterval "1"
      tt:BitrateLimit "512"
    tt:H264
      tt:GovLength "14"
      tt:H264Profile "High"
    tt:Multicast
      tt:Address
        tt:Type "IPv4"
        tt:IPv4Address "0.0.0.0"
      tt:Port "0"
      tt:TTL "0"
      tt:AutoStart "false"
    tt:SessionTimeout "PT10S"
`)
	})

	t.Run("refused", func(t *testing.T) {
		l := start(t)
		for _, request := range []string{
			put(t, setVideoEncoder, "<tt:Width>1280", "<tt:Width>1920"),
			put(t, setVideoEncoder, "<tt:Height>720", "<tt:Height>360"),
			put(t, setVideoEncoder, "H264", "JPEG"), // which is there in another size
			put(t, setVideoEncoder, "H264", "MPEG4"),
			put(t, setVideoEncoder, "H264", "H265"),
			put(t, setVideoEncoder, "H264", "h264"),
			put(t, setVideoEncoder, "<tt:Quality>3", "<tt:Quality>0.9"),
			put(t, setVideoEncoder, "<tt:Quality>3", "<tt:Quality>5.1"),
			put(t, setVideoEncoder, "<tt:Quality>3", "<tt:Quality>NaN"),
			put(t, setVideoEncoder, "<tt:Quality>3", "<tt:Quality>INF"),
			put(t, setVideoEncoder, "<tt:GovLength>25", "<tt:GovLength>24"),
			put(t, setVideoEncoder, "<tt:GovLength>25", "<tt:GovLength>26"),
			put(t, setVideoEncoder, "<tt:H264Profile>Main", "<tt:H264Profile>High"),
			put(t, setVideoEncoder, "<tt:H264Profile>Main", "<tt:H264Profile>"),
		} {
			l.refuses(t, request, configModify)
		}
	})
}

// mixed gives a camera modes that differ in all, for three encoders: three of H.264 have one
// size, and H.265 has it too. The first of a codec has neither the largest size, nor the
// highest rate, nor a GOP at an end of their range, and the last of H.264 has no such GOP.
func mixed(spec *camera.Spec) {
	spec.Modes = []camera.VideoMode{
		{Codec: camera.H264, Profile: "High", Width: 640, Height: 360, FPS: 5, GOP: 14},
		{Codec: camera.JPEG, Width: 320, Height: 180, FPS: 2, GOP: 1},
		{Codec: camera.H264, Profile: "Baseline", Width: 640, Height: 360, FPS: 29.97, GOP: 15},
		{Codec: camera.H265, Width: 640, Height: 360, FPS: 50, GOP: 100},
		{Codec: camera.JPEG, Width: 640, Height: 360, FPS: 10, GOP: 1},
		{Codec: camera.H264, Profile: "Main", Width: 1280, Height: 720, FPS: 15, GOP: 11},
		{Codec: camera.H264, Profile: "Main", Width: 640, Height: 360, FPS: 5, GOP: 13},
	}
}

// Media 5.5.4 and 5.5.5: whatever the options allow is accepted, in any combination. What
// depends on the mode is tried in all of them, and the rest, at both ends and in the middle,
// with each size: in H.264 without its element, and with the first and the last that has one.
func TestAnyCombinationOfOptions(t *testing.T) {
	l := start(t, mixed)
	reply := l.server.Post(t, "viewer", path, "<trt:GetVideoEncoderConfigurationOptions/>")
	options := reply.Body.FindElement("Options")
	if options == nil {
		t.Fatalf("there are no options: %s", reply.Raw)
	}
	texts := func(e *etree.Element, path string) []string {
		t.Helper()
		var all []string
		for _, found := range e.FindElements(path) {
			all = append(all, found.Text())
		}
		if len(all) == 0 {
			t.Fatalf("the options have no %s", path)
		}
		return all
	}
	between := func(e *etree.Element, path string) []int {
		t.Helper()
		var least, most int
		if _, err := fmt.Sscan(texts(e, path+"/Min")[0]+" "+texts(e, path+"/Max")[0], &least, &most); err != nil {
			t.Fatal(err)
		}
		return slices.Compact([]int{least, (least + most) / 2, most})
	}
	count := 0
	ask := func(encoding string, resolution *etree.Element, h264 string, rate, interval, bitrate, quality int) {
		t.Helper()
		count++
		width, height := soap.Text(resolution, "Width"), soap.Text(resolution, "Height")
		request := fmt.Sprintf(`<trt:SetVideoEncoderConfiguration><trt:Configuration token="video-encoder-%d"><tt:Name/><tt:UseCount>0</tt:UseCount>`+
			`<tt:Encoding>%s</tt:Encoding><tt:Resolution><tt:Width>%s</tt:Width><tt:Height>%s</tt:Height></tt:Resolution><tt:Quality>%d</tt:Quality>`+
			`<tt:RateControl><tt:FrameRateLimit>%d</tt:FrameRateLimit><tt:EncodingInterval>%d</tt:EncodingInterval><tt:BitrateLimit>%d</tt:BitrateLimit></tt:RateControl>`+
			`%s`+endSent+`</trt:SetVideoEncoderConfiguration>`, 1+count%2, encoding, width, height, quality, rate, interval, bitrate, h264)
		l.accepts(t, request)
		got := l.cam.VideoEncoders()[count%2]
		if string(got.Mode.Codec) != encoding || fmt.Sprint(got.Mode.Width) != width || fmt.Sprint(got.Mode.Height) != height ||
			got.Quality != float64(quality) || got.Bitrate != bitrate || got.FrameRate != min(rate, got.Mode.MaxFrameRate()) {
			t.Errorf("%s\ngives %+v", request, got)
		}
	}
	for _, encoding := range []string{"H264", "JPEG"} {
		of, more := options.FindElement(encoding), options.FindElement("Extension/"+encoding)
		h264 := []string{""}
		if encoding == "H264" {
			lengths := between(of, "GovLengthRange")
			for length := lengths[0]; length <= lengths[len(lengths)-1]; length++ {
				for _, profile := range texts(of, "H264ProfilesSupported") {
					h264 = append(h264, fmt.Sprintf("<tt:H264><tt:GovLength>%d</tt:GovLength><tt:H264Profile>%s</tt:H264Profile></tt:H264>", length, profile))
				}
			}
		}
		rates, intervals := between(of, "FrameRateRange"), between(of, "EncodingIntervalRange")
		bitrates, qualities := between(more, "BitrateRange"), between(options, "QualityRange")
		for _, resolution := range of.FindElements("ResolutionsAvailable") {
			for _, specifics := range h264 {
				for _, rate := range rates {
					ask(encoding, resolution, specifics, rate, intervals[0], bitrates[0], qualities[0])
				}
			}
			for _, interval := range intervals {
				for _, bitrate := range bitrates {
					for _, quality := range qualities {
						// For JPEG, which has one variant, these three are one.
						for _, specifics := range slices.Compact([]string{h264[0], h264[min(1, len(h264)-1)], h264[len(h264)-1]}) {
							ask(encoding, resolution, specifics, rates[0], interval, bitrate, quality)
						}
					}
				}
			}
		}
	}
	// 2 sizes; 1 + 5 lengths x 3 profiles, or none for JPEG, at 3 rates; and 3 bitrates at 3
	// qualities, with the one interval and 3 of those variants, or 1.
	if want := 2*(16*3+9*3) + 2*(3+9); count != want {
		t.Errorf("%d combinations were asked, want %d", count, want)
	}
}

func TestVideoEncoderOptionsOfManyModes(t *testing.T) {
	l := start(t, mixed)
	ranges := func(name string, least, most int) string {
		return fmt.Sprintf("tt:%s\n  tt:Min \"%d\"\n  tt:Max \"%d\"\n", name, least, most)
	}
	size := func(width, height int) string {
		return fmt.Sprintf("tt:ResolutionsAvailable\n  tt:Width \"%d\"\n  tt:Height \"%d\"\n", width, height)
	}
	jpeg := nest("tt:JPEG", size(320, 180), size(640, 360), ranges("FrameRateRange", 1, 10), ranges("EncodingIntervalRange", 1, 1))
	h264 := nest("tt:H264", size(640, 360), size(1280, 720), ranges("GovLengthRange", 11, 15), ranges("FrameRateRange", 1, 30),
		ranges("EncodingIntervalRange", 1, 1),
		"tt:H264ProfilesSupported \"High\"\ntt:H264ProfilesSupported \"Baseline\"\ntt:H264ProfilesSupported \"Main\"\n")
	l.answers(t, "<trt:GetVideoEncoderConfigurationOptions/>", nest("trt:GetVideoEncoderConfigurationOptionsResponse",
		nest("trt:Options", qualityRange, jpeg, h264, nest("tt:Extension", jpeg+bitrateRange, h264+bitrateRange))))
}

// Of several modes of one codec and size, the one that the encoder has goes first, then
// that of the GOP, then the first.
func TestModeAmongSeveral(t *testing.T) {
	request := func(length string) string {
		sent := put(t, setVideoEncoder, "<tt:Width>1280</tt:Width><tt:Height>720", "<tt:Width>640</tt:Width><tt:Height>360")
		if length == "" {
			return put(t, sent, "<tt:H264><tt:GovLength>25</tt:GovLength><tt:H264Profile>Main</tt:H264Profile></tt:H264>", "")
		}
		return put(t, sent, "<tt:GovLength>25", "<tt:GovLength>"+length)
	}
	for _, test := range []struct {
		token, length string
		want          int // the GOP
	}{
		{"video-encoder-1", "14", 14},
		{"video-encoder-1", "15", 15},
		{"video-encoder-1", "13", 13},
		{"video-encoder-1", "12", 14}, // no mode has it
		{"video-encoder-1", "11", 14}, // no mode of this size has it
		{"video-encoder-1", "", 14},
		{"video-encoder-2", "15", 14}, // it has that of 14, and keeps it
		{"video-encoder-2", "13", 14},
	} {
		l := start(t, mixed)
		l.accepts(t, put(t, request(test.length), "video-encoder-1", test.token))
		i := slices.IndexFunc(l.cam.VideoEncoders(), func(v camera.VideoEncoder) bool { return v.Token == test.token })
		if got := l.cam.VideoEncoders()[i].Mode; got.GOP != test.want || got.Width != 640 {
			t.Errorf("%s, with a GOP of %q, has the mode %+v, want that of %d", test.token, test.length, got, test.want)
		}
	}
	// Once it has the second of the three, it keeps it.
	l := start(t, mixed)
	for _, length := range []string{"15", "14", "12", "11", ""} {
		l.accepts(t, request(length))
		if got := l.encoder().Mode.GOP; got != 15 {
			t.Errorf("with a GOP of %q, the encoder has the mode of %d, want 15", length, got)
		}
	}
	// It is the profile of the mode that stays, like its GOP.
	if got := l.encoder().Mode.Profile; got != "Baseline" {
		t.Errorf("the profile is %q", got)
	}
}

// H.265 is an extra, which the schema of Media has no word for: these replies are not valid.
func TestH265(t *testing.T) {
	hevc := camera.VideoMode{Codec: camera.H265, Width: 1280, Height: 720, FPS: 25, GOP: 25}
	other := camera.VideoMode{Codec: camera.H265, Width: 640, Height: 360, FPS: 25, GOP: 25}
	jpeg := camera.VideoMode{Codec: camera.JPEG, Width: 640, Height: 360, FPS: 10, GOP: 1}
	l := start(t, func(spec *camera.Spec) { spec.Modes = []camera.VideoMode{hevc, other, jpeg} })
	l.answers(t, element("GetVideoEncoderConfiguration", "ConfigurationToken", "video-encoder-1"),
		nest("trt:GetVideoEncoderConfigurationResponse", "trt:Configuration"+videoEncoder(1, "H265", 1280, 720, 25)))
	l.answers(t, "<trt:GetVideoEncoderConfigurationOptions/>", nest("trt:GetVideoEncoderConfigurationOptionsResponse",
		nest("trt:Options", qualityRange, jpegOptions, nest("tt:Extension", jpegOptions+bitrateRange))))

	// It is taken back as it was given, with other limits too.
	h265 := put(t, setVideoEncoder, "H264", "H265")
	l.accepts(t, h265)
	l.accepts(t, put(t, h265, "<tt:BitrateLimit>2048", "<tt:BitrateLimit>512"))
	if got := l.encoder(); got.Mode != hevc || got.Bitrate != 512 {
		t.Errorf("the encoder is %+v", got)
	}
	// It is not in the options, and so not to be asked for, as in another size.
	small := "<tt:Width>640</tt:Width><tt:Height>360"
	l.refuses(t, put(t, h265, "<tt:Width>1280</tt:Width><tt:Height>720", small), configModify)
	l.refuses(t, put(t, h265, "video-encoder-1", "video-encoder-3"), configModify)
	// Nor in the size that an encoder has in H.264, or in JPEG.
	several := start(t, mixed)
	for _, token := range []string{"video-encoder-2", "video-encoder-3"} {
		several.refuses(t, put(t, put(t, h265, "video-encoder-1", token), "<tt:Width>1280</tt:Width><tt:Height>720", small), configModify)
	}
	// Nor to be had back once it is left.
	l.accepts(t, put(t, put(t, setVideoEncoder, "H264", "JPEG"), "<tt:Width>1280</tt:Width><tt:Height>720", small))
	if got := l.encoder().Mode; got != jpeg {
		t.Errorf("the mode is %+v", got)
	}
	l.refuses(t, h265, configModify)
}

// The source is as the largest mode, wherever that is among them, and each encoder counts
// once, whatever the number of modes.
func TestSourceOfManyModes(t *testing.T) {
	l := start(t, mixed)
	asTheLargest := func() {
		t.Helper()
		l.answers(t, "<trt:GetVideoSourceConfigurationOptions/>", nest("trt:GetVideoSourceConfigurationOptionsResponse", videoSourceOptions))
		l.answers(t, "<trt:GetVideoSources/>", `trt:GetVideoSourcesResponse
  trt:VideoSources token="video"
    tt:Framerate "15"
    tt:Resolution
      tt:Width "1280"
      tt:Height "720"
`)
	}
	asTheLargest()
	// The first encoder, which had that mode, takes another: the source does not follow.
	l.accepts(t, put(t, put(t, setVideoEncoder, "<tt:Width>1280</tt:Width><tt:Height>720", "<tt:Width>640</tt:Width><tt:Height>360"),
		"<tt:GovLength>25", "<tt:GovLength>14"))
	asTheLargest()
	l.answers(t, element("GetGuaranteedNumberOfVideoEncoderInstances", "ConfigurationToken", "video-source"),
		"trt:GetGuaranteedNumberOfVideoEncoderInstancesResponse\n  trt:TotalNumber \"3\"\n")
	l = start(t, func(spec *camera.Spec) { spec.Modes = spec.Modes[2:]; spec.Modes[0].FPS = 12.5 })
	l.answers(t, "<trt:GetVideoSources/>", `trt:GetVideoSourcesResponse
  trt:VideoSources token="video"
    tt:Framerate "12.5"
    tt:Resolution
      tt:Width "640"
      tt:Height "360"
`)
	// Without H.264, nothing is said of it.
	l.answers(t, "<trt:GetVideoEncoderConfigurationOptions/>", nest("trt:GetVideoEncoderConfigurationOptionsResponse",
		nest("trt:Options", qualityRange, put(t, jpegOptions, `Max "10"`, `Max "13"`), nest("tt:Extension", put(t, jpegOptions, `Max "10"`, `Max "13"`)+bitrateRange))))
	// The camera here has one encoder, and a source of another size.
	l.answers(t, element("GetGuaranteedNumberOfVideoEncoderInstances", "ConfigurationToken", "video-source"),
		"trt:GetGuaranteedNumberOfVideoEncoderInstancesResponse\n  trt:TotalNumber \"1\"\n")
	l.answers(t, "<trt:GetVideoEncoderConfigurations/>",
		nest("trt:GetVideoEncoderConfigurationsResponse", "trt:Configurations"+videoEncoder(1, "JPEG", 640, 360, 13)))
	l.answers(t, element("GetVideoSourceConfiguration", "ConfigurationToken", "video-source"),
		nest("trt:GetVideoSourceConfigurationResponse", "trt:Configuration"+
			put(t, put(t, videoSource, `UseCount "3"`, `UseCount "1"`), `height="720" width="1280"`, `height="360" width="640"`)))
	l.answers(t, "<trt:GetVideoSourceConfigurationOptions/>", nest("trt:GetVideoSourceConfigurationOptionsResponse",
		strings.NewReplacer(`"1280"`, `"640"`, `"720"`, `"360"`).Replace(videoSourceOptions)))
	// And without JPEG, nothing is said of that.
	l = start(t, func(spec *camera.Spec) { spec.Modes = spec.Modes[:2] })
	l.answers(t, "<trt:GetVideoEncoderConfigurationOptions/>", nest("trt:GetVideoEncoderConfigurationOptionsResponse",
		nest("trt:Options", qualityRange, h264Options, nest("tt:Extension", h264Options+bitrateRange))))
}

// Two clients at once: neither undoes what the other sets, and that it does not name.
func TestSetsAtOnce(t *testing.T) {
	cam := servicetest.Camera(t)
	set := media.New(cam, &streams{}, anyFilter).Operations["SetVideoEncoderConfiguration"].Handle
	send := func(rate string) error {
		doc := etree.NewDocument()
		if err := doc.ReadFromString(put(t, setVideoEncoder,
			"<tt:RateControl><tt:FrameRateLimit>25</tt:FrameRateLimit><tt:EncodingInterval>1</tt:EncodingInterval><tt:BitrateLimit>2048</tt:BitrateLimit></tt:RateControl>",
			rate)); err != nil {
			return err
		}
		_, err := set(context.Background(), &soap.Request{Body: doc.Root()})
		return err
	}
	stop, stopped := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				stopped <- nil
				return
			default:
			}
			if err := send(""); err != nil {
				stopped <- err
				return
			}
		}
	}()
	for bitrate := 1000; bitrate < 3000; bitrate++ {
		if err := send(fmt.Sprintf("<tt:RateControl><tt:FrameRateLimit>25</tt:FrameRateLimit><tt:EncodingInterval>1</tt:EncodingInterval>"+
			"<tt:BitrateLimit>%d</tt:BitrateLimit></tt:RateControl>", bitrate)); err != nil {
			t.Error(err)
			break
		}
		if got := cam.VideoEncoders()[0].Bitrate; got != bitrate {
			t.Errorf("the bitrate is %d, and was set to %d", got, bitrate)
			break
		}
	}
	close(stop)
	if err := <-stopped; err != nil {
		t.Error(err)
	}
}
