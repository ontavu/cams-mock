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
	"encoding/xml"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/beevik/etree"
	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/service/device"
	"github.com/ontavu/cams-mock/internal/service/media"
	"github.com/ontavu/cams-mock/internal/service/servicetest"
	"github.com/ontavu/cams-mock/internal/soap"
	client "github.com/ontavu/onvif/v2/media"
	"github.com/ontavu/onvif/v2/networking"
	"github.com/ontavu/onvif/v2/xsd/onvif"
)

const path = "/onvif/media_service"

// withAAC gives a camera sound, whose rate in kHz is not that in Hz.
func withAAC(spec *camera.Spec) {
	spec.Audio = camera.AudioMode{Codec: camera.AAC, SampleRate: 44100, Channels: 2, Bitrate: 128}
}

// streams keeps what it is asked, as "lab-1/main".
type streams struct{ asked []string }

func (s *streams) Synchronize(camera, profile string) { s.asked = append(s.asked, camera+"/"+profile) }

// lab is a camera that is served.
type lab struct {
	cam     *camera.Camera
	streams *streams
	server  *servicetest.Server
	changes []camera.Change
}

// start serves a camera which has, beside its fixed profiles, an empty one, "mine".
func start(t testing.TB, change ...func(*camera.Spec)) *lab {
	t.Helper()
	l := &lab{cam: servicetest.Camera(t, change...), streams: &streams{}}
	l.cam.OnChange(func(c camera.Change) { l.changes = append(l.changes, c) })
	if _, err := l.cam.CreateProfile("Mine", "mine"); err != nil {
		t.Fatal(err)
	}
	l.server = servicetest.Serve(t, l.cam, media.New(l.cam, l.streams, anyFilter))
	return l
}

// anyFilter is a check that refuses none.
func anyFilter(camera.FilterSpec) error { return nil }

// state is all that the operations can change.
func (l *lab) state() string {
	return fmt.Sprintf("%+v", []any{l.cam.Profiles(), l.cam.VideoEncoders(), l.cam.AudioEncoders(), l.cam.MetadataConfigs(),
		l.cam.SourceConfigs(camera.SlotVideoSource), l.cam.SourceConfigs(camera.SlotAudioSource)})
}

// answers fails the test unless the reply is that tree.
func (l *lab) answers(t testing.TB, operation, want string) {
	t.Helper()
	if got := l.server.Post(t, "operator", path, operation).Tree(); got != want {
		t.Errorf("%s\nis answered\n%swant\n%s", operation, got, want)
	}
}

// accepts fails the test unless the reply is that of an operation that says nothing.
func (l *lab) accepts(t testing.TB, operation string) {
	t.Helper()
	name, _, _ := strings.Cut(strings.TrimPrefix(operation, "<"), ">")
	l.answers(t, operation, name+"Response\n")
}

// refuses fails the test unless the reply is that fault, as "Sender ter:InvalidArgVal
// ter:NoProfile", with a reason, and unless all is as it was before.
func (l *lab) refuses(t testing.TB, operation, want string) {
	t.Helper()
	before := l.state()
	reply := l.server.Post(t, "operator", path, operation)
	role, subcodes := reply.Fault()
	if got := strings.Join(append([]string{role}, subcodes...), " "); got != want {
		t.Errorf("%s\nis answered %q, want %q: %s", operation, got, want, reply.Raw)
	}
	reason := soap.Text(reply.Body, "Reason/Text")
	if reason == "" {
		t.Errorf("%s\nis refused without a reason", operation)
	}
	// The words of ONVIF Core table 5.
	if want == invalidArgs && !strings.HasPrefix(reason, "Invalid Args: ") {
		t.Errorf("%s\nis refused for the reason %q", operation, reason)
	}
	if after := l.state(); after != before {
		t.Errorf("%s\nis refused, and changed\n%s\ninto\n%s", operation, before, after)
	}
}

const (
	invalidArgs   = "Sender ter:InvalidArgs"
	noProfile     = "Sender ter:InvalidArgVal ter:NoProfile"
	noConfig      = "Sender ter:InvalidArgVal ter:NoConfig"
	configModify  = "Sender ter:InvalidArgVal ter:ConfigModify"
	badSetup      = "Sender ter:InvalidArgVal ter:InvalidStreamSetup"
	noAudio       = "Receiver ter:ActionNotSupported ter:AudioNotSupported"
	incomplete    = "Receiver ter:Action ter:IncompleteConfiguration"
	notAuthorized = "Sender ter:NotAuthorized"
)

// nest is a tree as servicetest writes one: a line, and the blocks that are inside, two
// spaces further in.
func nest(line string, blocks ...string) string {
	var b strings.Builder
	b.WriteString(line + "\n")
	for _, block := range blocks {
		for line := range strings.Lines(block) {
			b.WriteString("  " + line)
		}
	}
	return b.String()
}

// The configurations that a camera with sound has at the start, each after the name of
// its element.
const (
	videoSource = ` token="video-source"
  tt:Name "video-source"
  tt:UseCount "3"
  tt:SourceToken "video"
  tt:Bounds height="720" width="1280" x="0" y="0"
`
	audioSource = ` token="audio-source"
  tt:Name "audio-source"
  tt:UseCount "3"
  tt:SourceToken "audio"
`
	audioEncoder = ` token="audio-encoder"
  tt:Name "audio-encoder"
  tt:UseCount "3"
  tt:Encoding "AAC"
  tt:Bitrate "128"
  tt:SampleRate "44"
` + ends
	metadata = ` token="metadata"
  tt:Name "metadata"
  tt:UseCount "3"
  tt:Analytics "true"
` + ends

	// ends is how the configurations of what is encoded end.
	ends = `  tt:Multicast
    tt:Address
      tt:Type "IPv4"
      tt:IPv4Address "0.0.0.0"
    tt:Port "0"
    tt:TTL "0"
    tt:AutoStart "false"
  tt:SessionTimeout "PT1M"
`
)

// videoEncoder is the configuration of the n-th profile.
func videoEncoder(n int, encoding string, width, height, rate int) string {
	token := fmt.Sprintf("video-encoder-%d", n)
	return encoderTree(camera.VideoEncoder{Token: token, Name: token, Quality: 3, FrameRate: rate, Interval: 1, Bitrate: 2048, SessionTimeout: time.Minute,
		Mode: camera.VideoMode{Codec: camera.Codec(encoding), Profile: "Main", Width: width, Height: height, GOP: 25}})
}

// encoderTree is any configuration of a video encoder that one profile uses.
func encoderTree(v camera.VideoEncoder) string {
	h264 := ""
	if v.Mode.Codec == camera.H264 {
		h264 = fmt.Sprintf("  tt:H264\n    tt:GovLength \"%d\"\n    tt:H264Profile \"%s\"\n", v.Mode.GOP, v.Mode.Profile)
	}
	return fmt.Sprintf(` token="%s"
  %s  tt:UseCount "1"
  tt:Encoding "%s"
  tt:Resolution
    tt:Width "%d"
    tt:Height "%d"
  tt:Quality "%v"
  tt:RateControl
    tt:FrameRateLimit "%d"
    tt:EncodingInterval "%d"
    tt:BitrateLimit "%d"
`, v.Token, nameTree(v.Name), v.Mode.Codec, v.Mode.Width, v.Mode.Height, v.Quality, v.FrameRate, v.Interval, v.Bitrate) + h264 + endsAfter(v.SessionTimeout)
}

// nameTree is a tt:Name, which may be empty.
func nameTree(name string) string {
	if name == "" {
		return "tt:Name\n"
	}
	return fmt.Sprintf("tt:Name %q\n", name)
}

// endsAfter is ends with another timeout.
func endsAfter(timeout time.Duration) string {
	return strings.Replace(ends, "PT1M", soap.FormatDuration(timeout), 1)
}

var (
	mainEncoder = videoEncoder(1, "H264", 1280, 720, 25)
	subEncoder  = videoEncoder(2, "H264", 640, 360, 25)
	jpegEncoder = videoEncoder(3, "JPEG", 640, 360, 10)
)

// profile is one of a camera with sound, after the name of its element.
func profile(token, encoder string) string {
	return nest(` fixed="true" token="`+token+`"`,
		`tt:Name "`+token+"\"\n",
		"tt:VideoSourceConfiguration"+videoSource,
		"tt:AudioSourceConfiguration"+audioSource,
		"tt:VideoEncoderConfiguration"+encoder,
		"tt:AudioEncoderConfiguration"+audioEncoder,
		"tt:MetadataConfiguration"+metadata)
}

const mine = ` fixed="false" token="mine"
  tt:Name "Mine"
`

const capabilities = `trt:Capabilities SnapshotUri="false"
  trt:ProfileCapabilities MaximumNumberOfProfiles="16"
  trt:StreamingCapabilities NonAggregateControl="false" RTPMulticast="false" RTP_RTSP_TCP="true" RTP_TCP="false"
`

const videoSourceOptions = `trt:Options
  tt:BoundsRange
    tt:XRange
      tt:Min "0"
      tt:Max "0"
    tt:YRange
      tt:Min "0"
      tt:Max "0"
    tt:WidthRange
      tt:Min "1280"
      tt:Max "1280"
    tt:HeightRange
      tt:Min "720"
      tt:Max "720"
  tt:VideoSourceTokensAvailable "video"
`

const (
	jpegOptions = `tt:JPEG
  tt:ResolutionsAvailable
    tt:Width "640"
    tt:Height "360"
  tt:FrameRateRange
    tt:Min "1"
    tt:Max "10"
  tt:EncodingIntervalRange
    tt:Min "1"
    tt:Max "1"
`
	h264Options = `tt:H264
  tt:ResolutionsAvailable
    tt:Width "1280"
    tt:Height "720"
  tt:ResolutionsAvailable
    tt:Width "640"
    tt:Height "360"
  tt:GovLengthRange
    tt:Min "25"
    tt:Max "25"
  tt:FrameRateRange
    tt:Min "1"
    tt:Max "25"
  tt:EncodingIntervalRange
    tt:Min "1"
    tt:Max "1"
  tt:H264ProfilesSupported "Main"
`
	bitrateRange = `  tt:BitrateRange
    tt:Min "64"
    tt:Max "8192"
`
	qualityRange = `tt:QualityRange
  tt:Min "1"
  tt:Max "5"
`
)

var videoEncoderOptions = nest("trt:Options", qualityRange, jpegOptions, h264Options,
	nest("tt:Extension", jpegOptions+bitrateRange, h264Options+bitrateRange))

// What a client sends to have a configuration as it is, with all that its schema has a
// place for and that the camera reads, or passes over.
const (
	multicastSent = `<tt:Multicast><tt:Address><tt:Type>IPv4</tt:Type><tt:IPv4Address>239.1.2.3</tt:IPv4Address></tt:Address>` +
		`<tt:Port>9000</tt:Port><tt:TTL>5</tt:TTL><tt:AutoStart>true</tt:AutoStart></tt:Multicast>`
	endSent = multicastSent + `<tt:SessionTimeout>PT1M</tt:SessionTimeout></trt:Configuration><trt:ForcePersistence>true</trt:ForcePersistence>`

	setVideoSource = `<trt:SetVideoSourceConfiguration><trt:Configuration token="video-source">` +
		`<tt:Name>video-source</tt:Name><tt:UseCount>3</tt:UseCount><tt:SourceToken>video</tt:SourceToken>` +
		`<tt:Bounds x="0" y="0" width="1280" height="720"/>` +
		`</trt:Configuration><trt:ForcePersistence>true</trt:ForcePersistence></trt:SetVideoSourceConfiguration>`
	setVideoEncoder = `<trt:SetVideoEncoderConfiguration><trt:Configuration token="video-encoder-1">` +
		`<tt:Name>video-encoder-1</tt:Name><tt:UseCount>1</tt:UseCount><tt:Encoding>H264</tt:Encoding>` +
		`<tt:Resolution><tt:Width>1280</tt:Width><tt:Height>720</tt:Height></tt:Resolution><tt:Quality>3</tt:Quality>` +
		`<tt:RateControl><tt:FrameRateLimit>25</tt:FrameRateLimit><tt:EncodingInterval>1</tt:EncodingInterval><tt:BitrateLimit>2048</tt:BitrateLimit></tt:RateControl>` +
		`<tt:H264><tt:GovLength>25</tt:GovLength><tt:H264Profile>Main</tt:H264Profile></tt:H264>` +
		endSent + `</trt:SetVideoEncoderConfiguration>`
	setAudioSource = `<trt:SetAudioSourceConfiguration><trt:Configuration token="audio-source">` +
		`<tt:Name>audio-source</tt:Name><tt:UseCount>3</tt:UseCount><tt:SourceToken>audio</tt:SourceToken>` +
		`</trt:Configuration><trt:ForcePersistence>true</trt:ForcePersistence></trt:SetAudioSourceConfiguration>`
	setAudioEncoder = `<trt:SetAudioEncoderConfiguration><trt:Configuration token="audio-encoder">` +
		`<tt:Name>audio-encoder</tt:Name><tt:UseCount>3</tt:UseCount><tt:Encoding>AAC</tt:Encoding>` +
		`<tt:Bitrate>128</tt:Bitrate><tt:SampleRate>44</tt:SampleRate>` +
		endSent + `</trt:SetAudioEncoderConfiguration>`
	setMetadata = `<trt:SetMetadataConfiguration><trt:Configuration token="metadata" CompressionType="None">` +
		`<tt:Name>metadata</tt:Name><tt:UseCount>3</tt:UseCount>` +
		`<tt:PTZStatus><tt:Status>false</tt:Status><tt:Position>false</tt:Position><tt:FieldOfView>false</tt:FieldOfView></tt:PTZStatus>` +
		`<tt:Events><tt:Filter><wsnt:TopicExpression Dialect="` + concreteSet + `">tns1:Device//.</wsnt:TopicExpression></tt:Filter>` +
		`<tt:SubscriptionPolicy/></tt:Events><tt:Analytics>true</tt:Analytics>` +
		endSent + `</trt:SetMetadataConfiguration>`

	concreteSet = "http://www.onvif.org/ver10/tev/topicExpression/ConcreteSet"
)

// put gives a request with a part of it, which has to be there, written otherwise.
func put(t testing.TB, request, old, new string) string {
	t.Helper()
	if !strings.Contains(request, old) {
		t.Fatalf("there is no %s in %s", old, request)
	}
	return strings.Replace(request, old, new, 1)
}

// element writes a request with its tokens, each with its name before it.
func element(operation string, tokens ...string) string {
	var b strings.Builder
	for i := 0; i < len(tokens); i += 2 {
		fmt.Fprintf(&b, "<trt:%s>%s</trt:%[1]s>", tokens[i], tokens[i+1])
	}
	return "<trt:" + operation + ">" + b.String() + "</trt:" + operation + ">"
}

func streamURI(stream, protocol, profile string) string {
	return `<trt:GetStreamUri><trt:StreamSetup><tt:Stream>` + stream + `</tt:Stream><tt:Transport><tt:Protocol>` + protocol +
		`</tt:Protocol></tt:Transport></trt:StreamSetup><trt:ProfileToken>` + profile + `</trt:ProfileToken></trt:GetStreamUri>`
}

// exchange is a request, and its answer: as a tree, and as the client of onvif/v2 has it.
type exchange struct {
	request, tree string
	call          func(*testing.T, *networking.Client)
}

// call asks through the client of onvif/v2, and looks at what it reads.
func call[Q, R any](ask func(context.Context, *networking.Client, Q) (R, error), request Q, right func(R) bool) func(*testing.T, *networking.Client) {
	return func(t *testing.T, c *networking.Client) {
		t.Helper()
		reply, err := ask(t.Context(), c, request)
		if err != nil {
			t.Fatal(err)
		}
		if !right(reply) {
			t.Errorf("the client reads %+v", reply)
		}
	}
}

func anything[R any](R) bool { return true }

// exchanges has every operation, for a camera with sound.
func exchanges() map[string]exchange {
	const (
		video    = "video-source"
		encoder  = "video-encoder-1"
		audio    = "audio-source"
		sound    = "audio-encoder"
		objects  = "metadata"
		profileT = "ProfileToken"
		configT  = "ConfigurationToken"
	)
	setup := onvif.StreamSetup{Stream: "RTP-Unicast", Transport: onvif.Transport{Protocol: "UDP"}}
	return map[string]exchange{
		"GetServiceCapabilities": {"<trt:GetServiceCapabilities/>", nest("trt:GetServiceCapabilitiesResponse", capabilities),
			call(client.Call_GetServiceCapabilities, client.GetServiceCapabilities{}, func(r client.GetServiceCapabilitiesResponse) bool {
				return r.Capabilities == client.Capabilities{
					ProfileCapabilities:   client.ProfileCapabilities{MaximumNumberOfProfiles: 16},
					StreamingCapabilities: client.StreamingCapabilities{RTP_RTSP_TCP: true},
				}
			})},

		"GetProfiles": {"<trt:GetProfiles/>", nest("trt:GetProfilesResponse",
			"trt:Profiles"+profile("main", mainEncoder), "trt:Profiles"+profile("sub", subEncoder),
			"trt:Profiles"+profile("mjpeg", jpegEncoder), "trt:Profiles"+mine),
			call(client.Call_GetProfiles, client.GetProfiles{}, func(r client.GetProfilesResponse) bool {
				return len(r.Profiles) == 4 && r.Profiles[2].Token == "mjpeg" && r.Profiles[2].VideoEncoderConfiguration.Encoding == "JPEG"
			})},
		"GetProfile": {element("GetProfile", profileT, "main"), nest("trt:GetProfileResponse", "trt:Profile"+profile("main", mainEncoder)),
			call(client.Call_GetProfile, client.GetProfile{ProfileToken: "main"}, func(r client.GetProfileResponse) bool {
				p := r.Profile
				return p.Token == "main" && p.Fixed && p.Name == "main" && p.VideoSourceConfiguration.Bounds.Width == 1280 &&
					p.VideoEncoderConfiguration.H264.H264Profile == "Main" && p.AudioSourceConfiguration.SourceToken == "audio" &&
					p.AudioEncoderConfiguration.SampleRate == 44 && p.MetadataConfiguration.SessionTimeout == "PT1M"
			})},
		"CreateProfile": {element("CreateProfile", "Name", "Côté rue", "Token", "rue"),
			nest("trt:CreateProfileResponse", nest(`trt:Profile fixed="false" token="rue"`, "tt:Name \"Côté rue\"\n")),
			call(client.Call_CreateProfile, client.CreateProfile{Name: "Côté rue"}, func(r client.CreateProfileResponse) bool {
				return r.Profile.Token == "profile-1" && r.Profile.Name == "Côté rue" && !r.Profile.Fixed
			})},
		"DeleteProfile": {element("DeleteProfile", profileT, "mine"), "trt:DeleteProfileResponse\n",
			call(client.Call_DeleteProfile, client.DeleteProfile{ProfileToken: "mine"}, anything)},

		"GetStreamUri": {streamURI("RTP-Unicast", "UDP", "main"), `trt:GetStreamUriResponse
  trt:MediaUri
    tt:Uri "rtsp://127.0.0.1:8554/lab-1/main"
    tt:InvalidAfterConnect "false"
    tt:InvalidAfterReboot "false"
    tt:Timeout "PT0S"
`, call(client.Call_GetStreamUri, client.GetStreamUri{StreamSetup: setup, ProfileToken: "main"}, func(r client.GetStreamUriResponse) bool {
			return r.MediaUri == onvif.MediaUri{Uri: "rtsp://127.0.0.1:8554/lab-1/main", Timeout: "PT0S"}
		})},
		"SetSynchronizationPoint": {element("SetSynchronizationPoint", profileT, "main"), "trt:SetSynchronizationPointResponse\n",
			call(client.Call_SetSynchronizationPoint, client.SetSynchronizationPoint{ProfileToken: "main"}, anything)},

		"GetVideoSources": {"<trt:GetVideoSources/>", `trt:GetVideoSourcesResponse
  trt:VideoSources token="video"
    tt:Framerate "25"
    tt:Resolution
      tt:Width "1280"
      tt:Height "720"
`, call(client.Call_GetVideoSources, client.GetVideoSources{}, func(r client.GetVideoSourcesResponse) bool {
			return len(r.VideoSources) == 1 && r.VideoSources[0].Token == "video" && r.VideoSources[0].Framerate == 25 &&
				r.VideoSources[0].Resolution == onvif.VideoResolution{Width: 1280, Height: 720}
		})},
		"GetAudioSources": {"<trt:GetAudioSources/>", `trt:GetAudioSourcesResponse
  trt:AudioSources token="audio"
    tt:Channels "2"
`, call(client.Call_GetAudioSources, client.GetAudioSources{}, func(r client.GetAudioSourcesResponse) bool {
			return len(r.AudioSources) == 1 && r.AudioSources[0].Token == "audio" && r.AudioSources[0].Channels == 2
		})},
		"GetGuaranteedNumberOfVideoEncoderInstances": {element("GetGuaranteedNumberOfVideoEncoderInstances", configT, video),
			`trt:GetGuaranteedNumberOfVideoEncoderInstancesResponse
  trt:TotalNumber "3"
`, call(client.Call_GetGuaranteedNumberOfVideoEncoderInstances, client.GetGuaranteedNumberOfVideoEncoderInstances{ConfigurationToken: video},
				func(r client.GetGuaranteedNumberOfVideoEncoderInstancesResponse) bool {
					return r == client.GetGuaranteedNumberOfVideoEncoderInstancesResponse{TotalNumber: 3}
				})},

		"GetVideoSourceConfigurations": {"<trt:GetVideoSourceConfigurations/>",
			nest("trt:GetVideoSourceConfigurationsResponse", "trt:Configurations"+videoSource),
			call(client.Call_GetVideoSourceConfigurations, client.GetVideoSourceConfigurations{}, func(r client.GetVideoSourceConfigurationsResponse) bool {
				return len(r.Configurations) == 1 && r.Configurations[0].Bounds == onvif.IntRectangle{Width: 1280, Height: 720}
			})},
		"GetVideoSourceConfiguration": {element("GetVideoSourceConfiguration", configT, video),
			nest("trt:GetVideoSourceConfigurationResponse", "trt:Configuration"+videoSource),
			call(client.Call_GetVideoSourceConfiguration, client.GetVideoSourceConfiguration{ConfigurationToken: video}, func(r client.GetVideoSourceConfigurationResponse) bool {
				return r.Configuration.Token == video && r.Configuration.UseCount == 3 && r.Configuration.SourceToken == "video"
			})},
		"GetCompatibleVideoSourceConfigurations": {element("GetCompatibleVideoSourceConfigurations", profileT, "mine"),
			nest("trt:GetCompatibleVideoSourceConfigurationsResponse", "trt:Configurations"+videoSource),
			call(client.Call_GetCompatibleVideoSourceConfigurations, client.GetCompatibleVideoSourceConfigurations{ProfileToken: "mine"},
				func(r client.GetCompatibleVideoSourceConfigurationsResponse) bool { return len(r.Configurations) == 1 })},
		"GetVideoSourceConfigurationOptions": {element("GetVideoSourceConfigurationOptions", configT, video, profileT, "main"),
			nest("trt:GetVideoSourceConfigurationOptionsResponse", videoSourceOptions),
			call(client.Call_GetVideoSourceConfigurationOptions, client.GetVideoSourceConfigurationOptions{}, func(r client.GetVideoSourceConfigurationOptionsResponse) bool {
				return r.Options.VideoSourceTokensAvailable == "video" && r.Options.BoundsRange.HeightRange == onvif.IntRange{Min: 720, Max: 720}
			})},
		"SetVideoSourceConfiguration": {setVideoSource, "trt:SetVideoSourceConfigurationResponse\n",
			call(client.Call_SetVideoSourceConfiguration, client.SetVideoSourceConfiguration{Configuration: onvif.VideoSourceConfiguration{
				ConfigurationEntity: onvif.ConfigurationEntity{Token: video, Name: "a"}, SourceToken: "video", Bounds: onvif.IntRectangle{Width: 1280, Height: 720},
			}}, anything)},
		"AddVideoSourceConfiguration": {element("AddVideoSourceConfiguration", profileT, "mine", configT, video), "trt:AddVideoSourceConfigurationResponse\n",
			call(client.Call_AddVideoSourceConfiguration, client.AddVideoSourceConfiguration{ProfileToken: "mine", ConfigurationToken: video}, anything)},
		"RemoveVideoSourceConfiguration": {element("RemoveVideoSourceConfiguration", profileT, "main"), "trt:RemoveVideoSourceConfigurationResponse\n",
			call(client.Call_RemoveVideoSourceConfiguration, client.RemoveVideoSourceConfiguration{ProfileToken: "main"}, anything)},

		"GetVideoEncoderConfigurations": {"<trt:GetVideoEncoderConfigurations/>", nest("trt:GetVideoEncoderConfigurationsResponse",
			"trt:Configurations"+mainEncoder, "trt:Configurations"+subEncoder, "trt:Configurations"+jpegEncoder),
			call(client.Call_GetVideoEncoderConfigurations, client.GetVideoEncoderConfigurations{}, func(r client.GetVideoEncoderConfigurationsResponse) bool {
				return len(r.Configurations) == 3 && r.Configurations[2].RateControl == onvif.VideoRateControl{FrameRateLimit: 10, EncodingInterval: 1, BitrateLimit: 2048}
			})},
		"GetVideoEncoderConfiguration": {element("GetVideoEncoderConfiguration", configT, encoder),
			nest("trt:GetVideoEncoderConfigurationResponse", "trt:Configuration"+mainEncoder),
			call(client.Call_GetVideoEncoderConfiguration, client.GetVideoEncoderConfiguration{ConfigurationToken: encoder}, func(r client.GetVideoEncoderConfigurationResponse) bool {
				c := r.Configuration
				return c.Token == encoder && c.Encoding == "H264" && c.Resolution == onvif.VideoResolution{Width: 1280, Height: 720} &&
					c.Quality == 3 && c.H264.GovLength == 25 && c.Multicast.Address.IPv4Address == "0.0.0.0"
			})},
		"GetCompatibleVideoEncoderConfigurations": {element("GetCompatibleVideoEncoderConfigurations", profileT, "main"),
			nest("trt:GetCompatibleVideoEncoderConfigurationsResponse",
				"trt:Configurations"+mainEncoder, "trt:Configurations"+subEncoder, "trt:Configurations"+jpegEncoder),
			call(client.Call_GetCompatibleVideoEncoderConfigurations, client.GetCompatibleVideoEncoderConfigurations{ProfileToken: "main"},
				func(r client.GetCompatibleVideoEncoderConfigurationsResponse) bool { return len(r.Configurations) == 3 })},
		"GetVideoEncoderConfigurationOptions": {element("GetVideoEncoderConfigurationOptions", configT, encoder, profileT, "main"),
			nest("trt:GetVideoEncoderConfigurationOptionsResponse", videoEncoderOptions),
			call(client.Call_GetVideoEncoderConfigurationOptions, client.GetVideoEncoderConfigurationOptions{}, func(r client.GetVideoEncoderConfigurationOptionsResponse) bool {
				return r.Options.QualityRange == onvif.IntRange{Min: 1, Max: 5} && r.Options.H264.FrameRateRange.Max == 25 &&
					r.Options.Extension.JPEG.BitrateRange == onvif.IntRange{Min: 64, Max: 8192}
			})},
		"SetVideoEncoderConfiguration": {setVideoEncoder, "trt:SetVideoEncoderConfigurationResponse\n",
			call(client.Call_SetVideoEncoderConfiguration, client.SetVideoEncoderConfiguration{Configuration: onvif.VideoEncoderConfiguration{
				ConfigurationEntity: onvif.ConfigurationEntity{Token: encoder}, Encoding: "JPEG", Resolution: onvif.VideoResolution{Width: 640, Height: 360},
				Quality: 1, SessionTimeout: "PT0S",
			}}, anything)},
		"AddVideoEncoderConfiguration": {element("AddVideoEncoderConfiguration", profileT, "mine", configT, encoder), "trt:AddVideoEncoderConfigurationResponse\n",
			call(client.Call_AddVideoEncoderConfiguration, client.AddVideoEncoderConfiguration{ProfileToken: "mine", ConfigurationToken: encoder}, anything)},
		"RemoveVideoEncoderConfiguration": {element("RemoveVideoEncoderConfiguration", profileT, "main"), "trt:RemoveVideoEncoderConfigurationResponse\n",
			call(client.Call_RemoveVideoEncoderConfiguration, client.RemoveVideoEncoderConfiguration{ProfileToken: "main"}, anything)},

		"GetAudioSourceConfigurations": {"<trt:GetAudioSourceConfigurations/>",
			nest("trt:GetAudioSourceConfigurationsResponse", "trt:Configurations"+audioSource),
			call(client.Call_GetAudioSourceConfigurations, client.GetAudioSourceConfigurations{}, func(r client.GetAudioSourceConfigurationsResponse) bool {
				return len(r.Configurations) == 1 && r.Configurations[0].SourceToken == "audio"
			})},
		"GetAudioSourceConfiguration": {element("GetAudioSourceConfiguration", configT, audio),
			nest("trt:GetAudioSourceConfigurationResponse", "trt:Configuration"+audioSource),
			call(client.Call_GetAudioSourceConfiguration, client.GetAudioSourceConfiguration{ConfigurationToken: audio}, func(r client.GetAudioSourceConfigurationResponse) bool {
				return r.Configuration.Token == audio && r.Configuration.UseCount == 3
			})},
		"GetCompatibleAudioSourceConfigurations": {element("GetCompatibleAudioSourceConfigurations", profileT, "mine"),
			nest("trt:GetCompatibleAudioSourceConfigurationsResponse", "trt:Configurations"+audioSource),
			call(client.Call_GetCompatibleAudioSourceConfigurations, client.GetCompatibleAudioSourceConfigurations{ProfileToken: "mine"},
				func(r client.GetCompatibleAudioSourceConfigurationsResponse) bool { return len(r.Configurations) == 1 })},
		"GetAudioSourceConfigurationOptions": {element("GetAudioSourceConfigurationOptions", configT, audio, profileT, "main"),
			nest("trt:GetAudioSourceConfigurationOptionsResponse", nest("trt:Options", "tt:InputTokensAvailable \"audio\"\n")),
			call(client.Call_GetAudioSourceConfigurationOptions, client.GetAudioSourceConfigurationOptions{},
				func(r client.GetAudioSourceConfigurationOptionsResponse) bool {
					return r.Options.InputTokensAvailable == "audio"
				})},
		"SetAudioSourceConfiguration": {setAudioSource, "trt:SetAudioSourceConfigurationResponse\n",
			call(client.Call_SetAudioSourceConfiguration, client.SetAudioSourceConfiguration{Configuration: onvif.AudioSourceConfiguration{
				ConfigurationEntity: onvif.ConfigurationEntity{Token: audio, Name: "a"}, SourceToken: "audio",
			}}, anything)},
		"AddAudioSourceConfiguration": {element("AddAudioSourceConfiguration", profileT, "mine", configT, audio), "trt:AddAudioSourceConfigurationResponse\n",
			call(client.Call_AddAudioSourceConfiguration, client.AddAudioSourceConfiguration{ProfileToken: "mine", ConfigurationToken: audio}, anything)},
		"RemoveAudioSourceConfiguration": {element("RemoveAudioSourceConfiguration", profileT, "main"), "trt:RemoveAudioSourceConfigurationResponse\n",
			call(client.Call_RemoveAudioSourceConfiguration, client.RemoveAudioSourceConfiguration{ProfileToken: "main"}, anything)},

		"GetAudioEncoderConfigurations": {"<trt:GetAudioEncoderConfigurations/>",
			nest("trt:GetAudioEncoderConfigurationsResponse", "trt:Configurations"+audioEncoder),
			call(client.Call_GetAudioEncoderConfigurations, client.GetAudioEncoderConfigurations{}, func(r client.GetAudioEncoderConfigurationsResponse) bool {
				return len(r.Configurations) == 1 && r.Configurations[0].Encoding == "AAC"
			})},
		"GetAudioEncoderConfiguration": {element("GetAudioEncoderConfiguration", configT, sound),
			nest("trt:GetAudioEncoderConfigurationResponse", "trt:Configuration"+audioEncoder),
			call(client.Call_GetAudioEncoderConfiguration, client.GetAudioEncoderConfiguration{ConfigurationToken: sound}, func(r client.GetAudioEncoderConfigurationResponse) bool {
				return r.Configuration.Bitrate == 128 && r.Configuration.SampleRate == 44
			})},
		"GetCompatibleAudioEncoderConfigurations": {element("GetCompatibleAudioEncoderConfigurations", profileT, "mine"),
			nest("trt:GetCompatibleAudioEncoderConfigurationsResponse", "trt:Configurations"+audioEncoder),
			call(client.Call_GetCompatibleAudioEncoderConfigurations, client.GetCompatibleAudioEncoderConfigurations{ProfileToken: "mine"},
				func(r client.GetCompatibleAudioEncoderConfigurationsResponse) bool { return len(r.Configurations) == 1 })},
		"GetAudioEncoderConfigurationOptions": {element("GetAudioEncoderConfigurationOptions", configT, sound, profileT, "main"),
			`trt:GetAudioEncoderConfigurationOptionsResponse
  trt:Options
    tt:Options
      tt:Encoding "AAC"
      tt:BitrateList
        tt:Items "128"
      tt:SampleRateList
        tt:Items "44"
`, call(client.Call_GetAudioEncoderConfigurationOptions, client.GetAudioEncoderConfigurationOptions{}, func(r client.GetAudioEncoderConfigurationOptionsResponse) bool {
				o := r.Options.Options
				return o.Encoding == "AAC" && slices.Equal(o.BitrateList.Items, []int{128}) && slices.Equal(o.SampleRateList.Items, []int{44})
			})},
		"SetAudioEncoderConfiguration": {setAudioEncoder, "trt:SetAudioEncoderConfigurationResponse\n",
			call(client.Call_SetAudioEncoderConfiguration, client.SetAudioEncoderConfiguration{Configuration: onvif.AudioEncoderConfiguration{
				ConfigurationEntity: onvif.ConfigurationEntity{Token: sound}, Encoding: "AAC", Bitrate: 128, SampleRate: 44, SessionTimeout: "PT0S",
			}}, anything)},
		"AddAudioEncoderConfiguration": {element("AddAudioEncoderConfiguration", profileT, "mine", configT, sound), "trt:AddAudioEncoderConfigurationResponse\n",
			call(client.Call_AddAudioEncoderConfiguration, client.AddAudioEncoderConfiguration{ProfileToken: "mine", ConfigurationToken: sound}, anything)},
		"RemoveAudioEncoderConfiguration": {element("RemoveAudioEncoderConfiguration", profileT, "main"), "trt:RemoveAudioEncoderConfigurationResponse\n",
			call(client.Call_RemoveAudioEncoderConfiguration, client.RemoveAudioEncoderConfiguration{ProfileToken: "main"}, anything)},

		"GetMetadataConfigurations": {"<trt:GetMetadataConfigurations/>",
			nest("trt:GetMetadataConfigurationsResponse", "trt:Configurations"+metadata),
			call(client.Call_GetMetadataConfigurations, client.GetMetadataConfigurations{}, func(r client.GetMetadataConfigurationsResponse) bool {
				return len(r.Configurations) == 1 && bool(r.Configurations[0].Analytics)
			})},
		"GetMetadataConfiguration": {element("GetMetadataConfiguration", configT, objects),
			nest("trt:GetMetadataConfigurationResponse", "trt:Configuration"+metadata),
			call(client.Call_GetMetadataConfiguration, client.GetMetadataConfiguration{ConfigurationToken: objects}, func(r client.GetMetadataConfigurationResponse) bool {
				return r.Configuration.Token == objects && r.Configuration.UseCount == 3
			})},
		"GetCompatibleMetadataConfigurations": {element("GetCompatibleMetadataConfigurations", profileT, "mine"),
			nest("trt:GetCompatibleMetadataConfigurationsResponse", "trt:Configurations"+metadata),
			call(client.Call_GetCompatibleMetadataConfigurations, client.GetCompatibleMetadataConfigurations{ProfileToken: "mine"},
				func(r client.GetCompatibleMetadataConfigurationsResponse) bool { return len(r.Configurations) == 1 })},
		"GetMetadataConfigurationOptions": {element("GetMetadataConfigurationOptions", configT, objects, profileT, "main"),
			`trt:GetMetadataConfigurationOptionsResponse
  trt:Options
    tt:PTZStatusFilterOptions
      tt:PanTiltStatusSupported "false"
      tt:ZoomStatusSupported "false"
`, call(client.Call_GetMetadataConfigurationOptions, client.GetMetadataConfigurationOptions{}, func(r client.GetMetadataConfigurationOptionsResponse) bool {
				return !r.Options.PTZStatusFilterOptions.PanTiltStatusSupported
			})},
		"SetMetadataConfiguration": {setMetadata, "trt:SetMetadataConfigurationResponse\n",
			call(client.Call_SetMetadataConfiguration, client.SetMetadataConfiguration{Configuration: onvif.MetadataConfiguration{
				ConfigurationEntity: onvif.ConfigurationEntity{Token: objects}, SessionTimeout: "PT0S",
			}}, anything)},
		"AddMetadataConfiguration": {element("AddMetadataConfiguration", profileT, "mine", configT, objects), "trt:AddMetadataConfigurationResponse\n",
			call(client.Call_AddMetadataConfiguration, client.AddMetadataConfiguration{ProfileToken: "mine", ConfigurationToken: objects}, anything)},
		"RemoveMetadataConfiguration": {element("RemoveMetadataConfiguration", profileT, "main"), "trt:RemoveMetadataConfigurationResponse\n",
			call(client.Call_RemoveMetadataConfiguration, client.RemoveMetadataConfiguration{ProfileToken: "main"}, anything)},
	}
}

// Every operation is answered as the schema has it, and as a client reads it.
func TestReplies(t *testing.T) {
	all := exchanges()
	if got, want := slices.Sorted(maps.Keys(all)), operations(t); !slices.Equal(got, want) {
		t.Fatalf("the exchanges are %q, and the operations %q", got, want)
	}
	for name, x := range all {
		t.Run(name, func(t *testing.T) {
			start(t, withAAC).answers(t, x.request, x.tree)
			// Again on a camera of its own: a profile is deleted once.
			x.call(t, start(t, withAAC).server.Client(t, "operator"))
		})
	}
}

// operations are those of the table, sorted.
func operations(t testing.TB) []string {
	return slices.Sorted(maps.Keys(media.New(servicetest.Camera(t), &streams{}, anyFilter).Operations))
}

// mandatory has the functions of the media service that Profile S v1.3 wants of a device,
// by section. Of the conditional ones, sections 8.2, 8.9 and 8.11, all are here: 8.11 has
// no function of its own.
var mandatory = map[string][]string{
	"7.8.3 Video Streaming":         {"GetProfiles", "GetStreamUri"},
	"7.9.3 Video Streaming – MJPEG": {},
	"7.10.3 Video Encoder Configuration": {
		"GetVideoEncoderConfiguration", "GetVideoEncoderConfigurations", "AddVideoEncoderConfiguration",
		"RemoveVideoEncoderConfiguration", "SetVideoEncoderConfiguration", "GetCompatibleVideoEncoderConfigurations",
		"GetVideoEncoderConfigurationOptions", "GetGuaranteedNumberOfVideoEncoderInstances",
	},
	"7.11.3 Media Profile Configuration": {"GetProfiles", "GetProfile", "CreateProfile", "DeleteProfile"},
	"7.12.3 Video Source Configuration": {
		"GetVideoSources", "GetVideoSourceConfiguration", "GetVideoSourceConfigurations", "AddVideoSourceConfiguration",
		"RemoveVideoSourceConfiguration", "SetVideoSourceConfiguration", "GetCompatibleVideoSourceConfigurations",
		"GetVideoSourceConfigurationOptions",
	},
	"7.13.3 Metadata Configuration": {
		"GetMetadataConfiguration", "GetMetadataConfigurations", "AddMetadataConfiguration", "RemoveMetadataConfiguration",
		"SetMetadataConfiguration", "GetCompatibleMetadataConfigurations", "GetMetadataConfigurationOptions",
	},
	"8.2.3 Video Streaming – H264": {"SetSynchronizationPoint"},
	"8.9.3 Audio Streaming": {
		"GetAudioSources", "GetAudioSourceConfiguration", "GetAudioSourceConfigurations", "AddAudioSourceConfiguration",
		"RemoveAudioSourceConfiguration", "SetAudioSourceConfiguration", "GetCompatibleAudioSourceConfigurations",
		"GetAudioSourceConfigurationOptions", "GetAudioEncoderConfiguration", "GetAudioEncoderConfigurations",
		"AddAudioEncoderConfiguration", "RemoveAudioEncoderConfiguration", "SetAudioEncoderConfiguration",
		"GetCompatibleAudioEncoderConfigurations", "GetAudioEncoderConfigurationOptions",
	},
	"8.11.3 Audio Streaming – AAC": {},
}

func TestMandatoryFunctions(t *testing.T) {
	// It is ONVIF Core section 8.1.2.3 that wants this one.
	wanted := map[string]bool{"GetServiceCapabilities": true}
	have := operations(t)
	for section, functions := range mandatory {
		for _, name := range functions {
			wanted[name] = true
			if !slices.Contains(have, name) {
				t.Errorf("section %s: there is no %s", section, name)
			}
		}
	}
	if want := slices.Sorted(maps.Keys(wanted)); !slices.Equal(have, want) {
		t.Errorf("the operations are %q, want %q", have, want)
	}
}

// Who may ask for what, by the access class that Media gives each operation.
func TestAccess(t *testing.T) {
	t.Run("with sound", func(t *testing.T) { access(t, start(t, withAAC)) })
	// The operations about sound are then refused, but still want a login first.
	t.Run("without", func(t *testing.T) { access(t, start(t)) })
}

func access(t *testing.T, l *lab) {
	open := []string{"GetServiceCapabilities"}
	actuate := []string{
		"CreateProfile", "DeleteProfile", "SetSynchronizationPoint", // Media 5.2.1, 5.2.22 and 5.18.1
	}
	for _, kind := range []string{"VideoSource", "VideoEncoder", "AudioSource", "AudioEncoder", "Metadata"} {
		actuate = append(actuate, "Set"+kind+"Configuration", "Add"+kind+"Configuration", "Remove"+kind+"Configuration")
	}
	for _, name := range operations(t) {
		// Without what it needs, an operation that is let through changes nothing.
		ask := func(user string) *servicetest.Reply { return l.server.Post(t, user, path, "<trt:"+name+"/>") }
		allowed := func(user string) {
			t.Helper()
			reply := ask(user)
			if role, subcodes := reply.Fault(); reply.Body == nil || strings.Join(append([]string{role}, subcodes...), " ") == notAuthorized {
				t.Errorf("%s: %q is refused: %s", name, user, reply.Raw)
			}
		}
		denied := func(user string) {
			t.Helper()
			if role, subcodes := ask(user).Fault(); strings.Join(append([]string{role}, subcodes...), " ") != notAuthorized {
				t.Errorf("%s: %q is answered %s, %q", name, user, role, subcodes)
			}
		}
		challenged := func() {
			t.Helper()
			if reply := ask(""); reply.Status != http.StatusUnauthorized {
				t.Errorf("%s: without a login, the reply is %d, %s", name, reply.Status, reply.Raw)
			}
		}
		switch {
		case slices.Contains(open, name):
			allowed("")
		case slices.Contains(actuate, name):
			allowed("operator")
			denied("viewer")
			challenged()
		default:
			allowed("viewer")
			challenged()
		}
	}
}

// What is said of the service elsewhere is what it says of itself.
func TestOffered(t *testing.T) {
	offered := media.Offered()
	if offered.Namespace != ns.Media || offered.Path != "media_service" || offered.Category != "Media" {
		t.Errorf("the service is %+v", offered)
	}
	type capabilitiesReply struct {
		XMLName      xml.Name            `xml:"tds:GetCapabilitiesResponse"`
		Capabilities struct{ Media any } `xml:"tds:Capabilities"`
	}
	type servicesReply struct {
		XMLName xml.Name `xml:"tds:GetServicesResponse"`
		Service struct {
			Namespace    string                `xml:"tds:Namespace"`
			Address      string                `xml:"tds:XAddr"`
			Capabilities struct{ Content any } `xml:"tds:Capabilities"`
			Version      struct {
				Major int `xml:"tt:Major"`
				Minor int `xml:"tt:Minor"`
			} `xml:"tds:Version"`
		} `xml:"tds:Service"`
	}
	var legacy capabilitiesReply
	legacy.Capabilities.Media = offered.Legacy("http://127.0.0.1:8081/onvif/media_service")
	var services servicesReply
	services.Service.Namespace, services.Service.Address = offered.Namespace, "http://127.0.0.1:8081/onvif/media_service"
	services.Service.Capabilities.Content = offered.Capabilities
	server := servicetest.Serve(t, servicetest.Camera(t), soap.Service{Namespace: ns.Device, Operations: map[string]soap.Operation{
		"GetCapabilities": {Access: soap.PreAuth, Handle: func(context.Context, *soap.Request) (any, error) { return legacy, nil }},
		"GetServices":     {Access: soap.PreAuth, Handle: func(context.Context, *soap.Request) (any, error) { return services, nil }},
	}})
	if got, want := server.Post(t, "", path, "<tds:GetCapabilities/>").Tree(), `tds:GetCapabilitiesResponse
  tds:Capabilities
    tt:Media
      tt:XAddr "http://127.0.0.1:8081/onvif/media_service"
      tt:StreamingCapabilities
        tt:RTPMulticast "false"
        tt:RTP_TCP "false"
        tt:RTP_RTSP_TCP "true"
      tt:Extension
        tt:ProfileCapabilities
          tt:MaximumNumberOfProfiles "16"
`; got != want {
		t.Errorf("the legacy capabilities are\n%swant\n%s", got, want)
	}
	// The address is the one that is given, whichever it is.
	other, err := xml.Marshal(offered.Legacy("http://[2001:db8::7]/media"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "<tt:XAddr>http://[2001:db8::7]/media</tt:XAddr>"; !strings.Contains(string(other), want) {
		t.Errorf("the legacy capabilities are %s, want %s in them", other, want)
	}
	if got, want := server.Post(t, "", path, "<tds:GetServices/>").Tree(), nest("tds:GetServicesResponse", nest("tds:Service",
		"tds:Namespace \"http://www.onvif.org/ver10/media/wsdl\"\ntds:XAddr \"http://127.0.0.1:8081/onvif/media_service\"\n", nest("tds:Capabilities", capabilities),
		"tds:Version\n  tt:Major \"0\"\n  tt:Minor \"0\"\n")); got != want {
		t.Errorf("the services are\n%swant\n%s", got, want)
	}
}

// missing gives a request without each of its elements and attributes in turn, by the path
// of what is not there: "Configuration/Name", or "Configuration@token".
func missing(t testing.TB, request string) map[string]string {
	t.Helper()
	all := map[string]string{}
	doc := etree.NewDocument()
	if err := doc.ReadFromString(request); err != nil {
		t.Fatalf("%v: %s", err, request)
	}
	write := func(what string) {
		text, err := doc.WriteToString()
		if err != nil {
			t.Fatal(err)
		}
		all[strings.TrimPrefix(what, "/")] = text
	}
	var walk func(e *etree.Element, at string)
	walk = func(e *etree.Element, at string) {
		for i := range e.Attr {
			kept := slices.Clone(e.Attr)
			e.Attr = slices.Delete(e.Attr, i, i+1)
			write(at + "@" + kept[i].Key)
			e.Attr = kept
		}
		for _, child := range e.ChildElements() {
			i := child.Index()
			e.RemoveChildAt(i)
			write(at + "/" + child.Tag)
			e.InsertChildAt(i, child)
			walk(child, at+"/"+child.Tag)
		}
	}
	walk(doc.Root(), "")
	return all
}

// What the schema wants, and that is read, has to be there; without the rest a request is
// good.
func TestMissing(t *testing.T) {
	optional := map[string]bool{
		"Token": true,
		// Read by nobody: what counts the users of a configuration, multicast, and what is
		// obsolete, Media 5.5.5.
		"ForcePersistence": true, "Configuration/UseCount": true, "Configuration/Multicast": true,

		"Configuration/RateControl": true, "Configuration/H264": true, "Configuration/PTZStatus": true,
		"Configuration/PTZStatus/FieldOfView": true, "Configuration/Events": true, "Configuration/Analytics": true,
		"Configuration/Events/Filter": true, "Configuration/Events/SubscriptionPolicy": true,
		"Configuration/Events/Filter/TopicExpression": true, "Configuration/Events/Filter/TopicExpression@Dialect": true,
		"Configuration@CompressionType": true,
	}
	for name, x := range exchanges() {
		for what, request := range missing(t, x.request) {
			t.Run(name+" without "+what, func(t *testing.T) {
				l := start(t, withAAC)
				switch {
				case optional[what], strings.HasPrefix(what, "Configuration/Multicast/"), strings.HasSuffix(name, "Options"):
					if reply := l.server.Post(t, "operator", path, request); reply.Status != http.StatusOK {
						t.Errorf("%s\nis refused: %s", request, reply.Raw)
					}
				default:
					l.refuses(t, request, invalidArgs)
				}
			})
		}
	}
}

// What cannot be read as its type.
func TestUnreadable(t *testing.T) {
	l := start(t, withAAC)
	for request, all := range map[string][]string{
		setVideoSource: {`x="0"`, `y="0"`, `width="1280"`, `height="720"`},
		setVideoEncoder: {"<tt:Width>1280", "<tt:Height>720", "<tt:Quality>3", "<tt:FrameRateLimit>25", "<tt:EncodingInterval>1",
			"<tt:BitrateLimit>2048", "<tt:GovLength>25", "<tt:SessionTimeout>PT1M"},
		setAudioEncoder: {"<tt:Bitrate>128", "<tt:SampleRate>44", "<tt:SessionTimeout>PT1M"},
		setMetadata: {"<tt:Status>false", "<tt:Position>false", "<tt:FieldOfView>false", "<tt:Analytics>true",
			"<tt:SessionTimeout>PT1M"},
	} {
		for _, part := range all {
			for _, bad := range []string{"", "x", "2147483648000000000000 "} {
				start, end := part[:strings.IndexAny(part, `>"`)+1], ""
				if strings.HasSuffix(part, `"`) {
					end = `"`
				}
				if strings.Contains(part, "Quality") && strings.HasPrefix(bad, "2") {
					continue // it is a number, and too large a one
				}
				l.refuses(t, put(t, request, part, start+bad+end), invalidArgs)
			}
		}
	}
	// Go reads these, and XML Schema part 2 section 3.2.4 does not.
	for _, bad := range []string{"0x1p1", "0X1P1", "1_0"} {
		l.refuses(t, put(t, setVideoEncoder, "<tt:Quality>3", "<tt:Quality>"+bad), invalidArgs)
	}
	// An xs:int has 32 bits.
	l.refuses(t, put(t, setVideoEncoder, "<tt:BitrateLimit>2048", "<tt:BitrateLimit>2147483648"), invalidArgs)
}

func TestFaults(t *testing.T) {
	l := start(t, withAAC)
	kinds := map[string]string{
		"VideoSource": "video-source", "VideoEncoder": "video-encoder-1", "AudioSource": "audio-source",
		"AudioEncoder": "audio-encoder", "Metadata": "metadata",
	}
	for kind, token := range kinds {
		// A configuration goes into the slot of its kind and into no other.
		for other, wrong := range kinds {
			if other != kind {
				l.refuses(t, element("Add"+kind+"Configuration", "ProfileToken", "main", "ConfigurationToken", wrong), noConfig)
				l.refuses(t, element("Get"+kind+"Configuration", "ConfigurationToken", wrong), noConfig)
			}
		}
		l.refuses(t, element("Add"+kind+"Configuration", "ProfileToken", "none", "ConfigurationToken", token), noProfile)
		l.refuses(t, element("Add"+kind+"Configuration", "ProfileToken", "main", "ConfigurationToken", ""), noConfig)
		l.refuses(t, element("Add"+kind+"Configuration", "ProfileToken", "", "ConfigurationToken", token), noProfile)
		l.refuses(t, element("Get"+kind+"Configuration", "ConfigurationToken", ""), noConfig)
		l.refuses(t, element("GetCompatible"+kind+"Configurations", "ProfileToken", ""), noProfile)
		l.refuses(t, element("Remove"+kind+"Configuration", "ProfileToken", ""), noProfile)
		l.refuses(t, element("Remove"+kind+"Configuration", "ProfileToken", "none"), noProfile)
		l.refuses(t, element("GetCompatible"+kind+"Configurations", "ProfileToken", "none"), noProfile)
		options := "Get" + kind + "ConfigurationOptions"
		l.refuses(t, element(options, "ConfigurationToken", "none"), noConfig)
		l.refuses(t, element(options, "ProfileToken", "none"), noProfile)
		l.refuses(t, element(options, "ConfigurationToken", token, "ProfileToken", "none"), noProfile)
		l.refuses(t, element(options, "ConfigurationToken", "none", "ProfileToken", "main"), noConfig)
	}
	for kind, request := range map[string]string{
		"VideoSource": setVideoSource, "VideoEncoder": setVideoEncoder, "AudioSource": setAudioSource,
		"AudioEncoder": setAudioEncoder, "Metadata": setMetadata,
	} {
		l.refuses(t, put(t, request, `token="`+kinds[kind], `token="none`), noConfig)
		l.refuses(t, put(t, request, "<tt:Name>", "<tt:Name>"+strings.Repeat("a", 64)), configModify)
	}
	for _, request := range []string{setVideoEncoder, setAudioEncoder, setMetadata} {
		l.refuses(t, put(t, request, "PT1M", "-PT1M"), configModify)
	}

	l.refuses(t, element("GetProfile", "ProfileToken", "none"), noProfile)
	l.refuses(t, element("GetProfile", "ProfileToken", ""), noProfile)
	l.refuses(t, element("DeleteProfile", "ProfileToken", "none"), noProfile)
	l.refuses(t, element("DeleteProfile", "ProfileToken", "main"), "Sender ter:Action ter:DeletionOfFixedProfile")
	l.refuses(t, element("SetSynchronizationPoint", "ProfileToken", "none"), noProfile)
	l.refuses(t, element("GetGuaranteedNumberOfVideoEncoderInstances", "ConfigurationToken", "none"), noConfig)
	l.refuses(t, element("GetGuaranteedNumberOfVideoEncoderInstances", "ConfigurationToken", "video-encoder-1"), noConfig)

	l.refuses(t, element("CreateProfile", "Name", "a", "Token", "main"), "Sender ter:InvalidArgVal ter:ProfileExists")
	l.refuses(t, element("CreateProfile", "Name", "a", "Token", "a/b"), "Sender ter:InvalidArgVal")
	l.refuses(t, element("CreateProfile", "Name", strings.Repeat("a", 65)), "Sender ter:InvalidArgVal")
	for range camera.MaxProfiles - len(l.cam.Profiles()) {
		if _, err := l.cam.CreateProfile("a", ""); err != nil {
			t.Fatal(err)
		}
	}
	l.refuses(t, element("CreateProfile", "Name", "a"), "Receiver ter:Action ter:MaxNVTProfiles")

	if len(l.streams.asked) > 0 {
		t.Errorf("the streams were asked for %q", l.streams.asked)
	}
}

// What is not offered says so.
func TestNotSupported(t *testing.T) {
	l := start(t)
	for _, name := range []string{
		"GetSnapshotUri", "StartMulticastStreaming", "GetOSDs", "GetVideoSourceModes", "AddPTZConfiguration", "GetAudioOutputs",
	} {
		l.refuses(t, element(name, "ProfileToken", "main"), "Receiver ter:ActionNotSupported")
	}
	// Of those about sound, what is asked is not even read.
	count := 0
	for name, x := range exchanges() {
		if strings.Contains(name, "Audio") {
			count++
			l.refuses(t, x.request, noAudio)
			l.refuses(t, "<trt:"+name+"/>", noAudio)
		}
	}
	if count != 15 {
		t.Errorf("there are %d operations about sound", count)
	}
	l.answers(t, element("GetProfile", "ProfileToken", "main"), nest("trt:GetProfileResponse", nest(`trt:Profile fixed="true" token="main"`,
		"tt:Name \"main\"\n", "tt:VideoSourceConfiguration"+videoSource, "tt:VideoEncoderConfiguration"+mainEncoder,
		"tt:MetadataConfiguration"+metadata)))
}

// A client changes a part of what it was given, and sends it all back.
func TestTakesBackWhatItGives(t *testing.T) {
	l := start(t, withAAC, func(spec *camera.Spec) {
		spec.Modes = append(spec.Modes, camera.VideoMode{Codec: camera.H265, Width: 640, Height: 360, FPS: 25, GOP: 25})
		spec.Profiles = []camera.ProfileSpec{{Name: "a", Mode: spec.Modes[0]}, {Name: "b", Mode: spec.Modes[2]}, {Name: "c", Mode: spec.Modes[3]}}
	})
	// To the client of onvif/v2, Events is always there.
	m := l.cam.MetadataConfigs()[0]
	m.Events = true
	if err := l.cam.SetMetadata(m); err != nil {
		t.Fatal(err)
	}
	before := l.state()
	c := l.server.Client(t, "operator")
	profiles, err := client.Call_GetProfiles(t.Context(), c, client.GetProfiles{})
	if err != nil {
		t.Fatal(err)
	}
	if len(profiles.Profiles) != 4 {
		t.Fatalf("there are %d profiles", len(profiles.Profiles))
	}
	for _, p := range profiles.Profiles[:3] {
		call(client.Call_SetVideoSourceConfiguration, client.SetVideoSourceConfiguration{Configuration: p.VideoSourceConfiguration}, anything)(t, c)
		call(client.Call_SetVideoEncoderConfiguration, client.SetVideoEncoderConfiguration{Configuration: p.VideoEncoderConfiguration}, anything)(t, c)
		call(client.Call_SetAudioSourceConfiguration, client.SetAudioSourceConfiguration{Configuration: p.AudioSourceConfiguration}, anything)(t, c)
		call(client.Call_SetAudioEncoderConfiguration, client.SetAudioEncoderConfiguration{Configuration: p.AudioEncoderConfiguration}, anything)(t, c)
		call(client.Call_SetMetadataConfiguration, client.SetMetadataConfiguration{Configuration: p.MetadataConfiguration}, anything)(t, c)
	}
	if after := l.state(); after != before {
		t.Errorf("the state was\n%s\nand is\n%s", before, after)
	}
}

// FuzzRequest: whatever is asked, there is an answer, which is no failure of ours, and the
// camera still answers after.
func FuzzRequest(f *testing.F) {
	names := operations(f)
	for name, x := range exchanges() {
		doc := etree.NewDocument()
		if err := doc.ReadFromString(x.request); err != nil {
			f.Fatal(err)
		}
		_, inside, _ := strings.Cut(strings.TrimSuffix(x.request, "</trt:"+name+">"), ">")
		f.Add(uint(slices.Index(names, name)), inside)
	}
	f.Fuzz(func(t *testing.T, n uint, inside string) {
		cam := servicetest.Camera(t, withAAC, func(spec *camera.Spec) {
			spec.Modes = append(spec.Modes, camera.VideoMode{Codec: camera.H265, Width: 1920, Height: 1080, FPS: 25, GOP: 25})
		})
		handler := soap.NewHandler(device.Guard(cam), true, media.New(cam, &streams{}, anyFilter))
		ask := func(operation string) *servicetest.Reply {
			t.Helper()
			envelope := `<s:Envelope`
			for _, a := range ns.Declarations() {
				envelope += fmt.Sprintf(" %s=%q", a.Name.Local, a.Value)
			}
			r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(envelope+"><s:Body>"+operation+"</s:Body></s:Envelope>"))
			r.Header.Set("Content-Type", "application/soap+xml")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			doc := etree.NewDocument()
			if err := doc.ReadFromBytes(w.Body.Bytes()); err != nil {
				if w.Code == http.StatusRequestEntityTooLarge {
					return &servicetest.Reply{Status: w.Code}
				}
				t.Fatalf("%v: status %d, %s", err, w.Code, w.Body)
			}
			reply := &servicetest.Reply{Status: w.Code, Body: doc.FindElement("Envelope/Body/*")}
			// What panics, or fails, is answered so, and no refusal of the service is.
			if role, subcodes := reply.Fault(); role == "Receiver" && slices.Equal(subcodes, []string{"ter:Action"}) {
				t.Fatalf("%s\nis answered %s", operation, w.Body)
			}
			return reply
		}
		name := names[n%uint(len(names))]
		ask("<trt:" + name + ">" + inside + "</trt:" + name + ">")
		for _, name := range []string{"GetProfiles", "GetVideoEncoderConfigurationOptions"} {
			if reply := ask("<trt:" + name + "/>"); reply.Status != http.StatusOK {
				t.Fatalf("after %s with %q, %s is answered %d\n%s", names[n%uint(len(names))], inside, name, reply.Status, reply.Tree())
			}
		}
		for _, v := range cam.VideoEncoders() {
			if !slices.Contains(cam.VideoModes(), v.Mode) || v.Interval != 1 {
				t.Errorf("the encoder is %+v", v)
			}
		}
	})
}
