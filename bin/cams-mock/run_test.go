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

package main

import (
	"bufio"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/beevik/etree"
	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/liberrors"
	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/cams-mock/internal/config"
	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/onvif/v2/device"
	"github.com/ontavu/onvif/v2/event"
	"github.com/ontavu/onvif/v2/media"
	"github.com/ontavu/onvif/v2/networking"
	"github.com/ontavu/onvif/v2/sdk"
	"github.com/ontavu/onvif/v2/xsd/onvif"
)

// clips are the files of the built-in clips, for those of a user.
var clips = filepath.Join("..", "..", "internal", "media", "clips")

// 32 cameras, each on its port with its own identity, and a viewer on each, all at once.
func TestManyCameras(t *testing.T) {
	cfg := configure(t, "", "lab,count=32")
	addresses := start(t, cfg)
	var viewers []*viewer
	for i, address := range addresses {
		c := cfg.Cameras[i]
		if want := fmt.Sprintf("http://127.0.0.1:%d/onvif/device_service", c.HTTPPort); address != want {
			t.Errorf("camera %d is at %s, want %s", i, address, want)
		}
		client := connect(t, address)
		info, err := client.GetDeviceInformation(t.Context(), device.GetDeviceInformation{})
		if err != nil {
			t.Fatal(err)
		}
		if info.SerialNumber != string(c.UUID) || info.FirmwareVersion == "" {
			t.Errorf("camera %d has the serial number %q and the version %q, want %s and any", i, info.SerialNumber, info.FirmwareVersion, c.UUID)
		}
		stream := client.FetchStreamURI(t.Context()) // of the first by name, main
		if want := streamURL(cfg, c.Name, "main"); stream != want {
			t.Errorf("camera %d streams at %q, want %s", i, stream, want)
		}
		viewers = append(viewers, view(t, stream))
	}
	for _, v := range viewers {
		v.keyFrame(t)
	}
}

// The parts of a camera are wired to one another: its profiles are those of its clip, its
// streams are asked for a key frame, and a change of its users holds for all.
func TestOneCamera(t *testing.T) {
	cfg := configure(t, `{"clips": {"street": [`+strconv.Quote(filepath.Join(clips, "bars-h265-360p.mp4"))+`]},
		"policies": {"mine": {"activities": []}}}`, "front,clip=street,events=mine,audio=aac", "back,audio=pcma")
	addresses := start(t, cfg)

	// The one file of the user's gives main, and the built-in bars mjpeg.
	front := connect(t, addresses[0])
	got := map[string]string{}
	for token, p := range front.FetchMediaProfiles(t.Context()).Profiles {
		got[string(token)] = fmt.Sprint(p.Profile.VideoEncoderConfiguration.Encoding)
	}
	if want := map[string]string{"main": "H265", "mjpeg": "JPEG"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("the profiles are %v, want %v", got, want)
	}
	// The sound of each is its own.
	for i, want := range []string{"AAC", "G711"} {
		main := connect(t, addresses[i]).FetchMediaProfiles(t.Context()).Profiles["main"].Profile
		if got := fmt.Sprint(main.AudioEncoderConfiguration.Encoding); got != want {
			t.Errorf("camera %d has the sound %q, want %s", i, got, want)
		}
	}
	hevc := view(t, streamURL(cfg, "front", "main"))
	if codec := hevc.format.Codec(); codec != "H265" {
		t.Errorf("main plays %s", codec)
	}

	// The ports of RTP and RTCP are those of the configuration.
	v, err := watch(t, streamURL(cfg, "back", "sub"), password, gortsplib.ProtocolUDP)
	if err != nil {
		t.Fatal(err)
	}
	v.keyFrame(t)

	// A clip has a key frame a second: more come only when they are asked for.
	back := connect(t, addresses[1])
	begun := time.Now()
	for range 20 {
		if _, err := media.Call_SetSynchronizationPoint(t.Context(), back.calls, media.SetSynchronizationPoint{ProfileToken: "sub"}); err != nil {
			t.Fatal(err)
		}
		v.keyFrame(t)
	}
	if took := time.Since(begun); took > 10*time.Second {
		t.Errorf("20 key frames, each asked for, took %v", took)
	}

	// What a camera is told is for it alone.
	const guest, guests = "guest", "Guest-pa55word"
	users := []onvif.User{{Username: guest, Password: guests, UserLevel: "User"}}
	if _, err := back.CreateUsers(t.Context(), device.CreateUsers{User: users}); err != nil {
		t.Fatal(err)
	}
	for i, want := range []int{http.StatusUnauthorized, http.StatusOK} {
		if got := digest(t, cfg.Cameras[i].HTTPPort, guest, guests); got != want {
			t.Errorf("a user of the second camera gets the status %d from camera %d, want %d", got, i, want)
		}
	}

	// A camera that restarts lets its viewers go.
	if _, err := device.Call_SystemReboot(t.Context(), front.calls, device.SystemReboot{}); err != nil {
		t.Fatal(err)
	}
	left := make(chan error, 1)
	go func() { left <- hevc.Wait() }()
	select {
	case <-left:
	case <-time.After(patience):
		t.Errorf("the viewer of a camera that restarts is there after %v", patience)
	}
}

// Without a login, everybody may do everything.
func TestNoAuth(t *testing.T) {
	cfg := configure(t, "", "front")
	cfg.InsecureNoAuth, cfg.Password = true, ""
	start(t, cfg)
	reply, err := said(t, dial(t, cfg.Cameras[0].HTTPPort), post("<GetUsers/>", ""))
	if err != nil || reply.StatusCode != http.StatusOK {
		t.Errorf("the answer is %v, %v", reply, err)
	}
	view(t, streamURL(cfg, "front", "main")).next(t)
}

// Each service is at its own address alone, the one that GetServices gives, as with a camera
// that is strict: a client that asks elsewhere is told so here too. The addresses of the
// subscriptions are of the events.
func TestAddresses(t *testing.T) {
	const deviceAt, mediaAt, eventAt = "/onvif/device_service", "/onvif/media_service", "/onvif/event_service"
	cfg := withoutLogin(t, "", "front")
	root := strings.TrimSuffix(start(t, cfg)[0], deviceAt)
	ask := newCaller(t)
	told := map[string]string{}
	for _, s := range ask.ask(t, root+deviceAt, "<tds:GetServices><tds:IncludeCapability>false</tds:IncludeCapability></tds:GetServices>").FindElements("Service") {
		told[s.FindElement("Namespace").Text()] = s.FindElement("XAddr").Text()
	}
	if want := map[string]string{ns.Device: root + deviceAt, ns.Media: root + mediaAt, ns.Event: root + eventAt}; !maps.Equal(told, want) {
		t.Errorf("GetServices tells of %v, want %v", told, want)
	}
	subscription := strings.TrimPrefix(ask.subscribe(t, root+eventAt, createPullPoint), root)
	if !strings.HasPrefix(subscription, "/onvif/subscription/") {
		t.Errorf("a subscription is at %s", subscription)
	}

	// answer is the status, and of a message its element, or the subcodes and the reason of a fault.
	answer := func(address, operation string) string {
		t.Helper()
		reply, err := ask.Post(root+address, "application/soap+xml", strings.NewReader(envelope(operation)))
		if err != nil {
			t.Fatal(err)
		}
		document := etree.NewDocument()
		if strings.HasPrefix(reply.Header.Get("Content-Type"), "application/soap+xml") {
			_, err = document.ReadFrom(reply.Body)
		}
		if err := errors.Join(err, reply.Body.Close()); err != nil {
			t.Fatal(err)
		}
		body := document.FindElement("Envelope/Body/*")
		switch {
		case body == nil:
			return strconv.Itoa(reply.StatusCode)
		case body.Tag == "Fault":
			return fmt.Sprintf("%d %s, %s", reply.StatusCode, strings.Join(subcodes(body), " "), body.FindElement("Reason/Text").Text())
		}
		return fmt.Sprint(reply.StatusCode, " ", body.FullTag())
	}
	const capabilities = "GetServiceCapabilities"
	for _, s := range []struct {
		prefix, operation, done string
		addresses               []string // the first is the one that a client is told
	}{
		{"tds", capabilities, "200 tds:GetServiceCapabilitiesResponse", []string{deviceAt}},
		{"trt", capabilities, "200 trt:GetServiceCapabilitiesResponse", []string{mediaAt}},
		{"tev", capabilities, "200 tev:GetServiceCapabilitiesResponse", []string{eventAt, subscription}},
		// The one of WS-BaseNotification that is the same at both. It has nothing to give, and says so.
		{"wsnt", "GetCurrentMessage", "500 wsnt:NoCurrentMessageOnTopicFault, no current message is kept of any topic", []string{eventAt, subscription}},
	} {
		for _, address := range []string{deviceAt, mediaAt, eventAt, subscription} {
			want := s.done
			if !slices.Contains(s.addresses, address) {
				want = "400 ter:UnknownAction, Unknown Action: " + s.operation + " is at " + s.addresses[0]
			}
			if got := answer(address, "<"+s.prefix+":"+s.operation+"/>"); got != want {
				t.Errorf("%s:%s at %s is answered %q, want %q", s.prefix, s.operation, address, got, want)
			}
		}
		// The last is that of a stream, which only RTSP is for.
		for _, address := range []string{"/", "/onvif/", "/onvif/ptz_service", deviceAt + "/", "/front/main"} {
			if got := answer(address, "<"+s.prefix+":"+s.operation+"/>"); got != "404" {
				t.Errorf("%s:%s at %s is answered %q, want 404", s.prefix, s.operation, address, got)
			}
		}
	}
}

// A profile has an address exactly when there is a stream there: the pictures of a source that
// has its encoder, and with them the sound of one that has its own. ONVIF would have sound alone
// too: README.md says that it is not there.
func TestWhatAProfilePlays(t *testing.T) {
	cfg := withoutLogin(t, "", "front,audio=pcmu")
	start(t, cfg)
	service := fmt.Sprintf("http://127.0.0.1:%d/onvif/media_service", cfg.Cameras[0].HTTPPort)
	address := streamURL(cfg, "front", "mine")
	ask := newCaller(t)
	asks := func(operation, rest string) *etree.Element {
		t.Helper()
		return ask.ask(t, service, "<trt:"+operation+"><trt:ProfileToken>mine</trt:ProfileToken>"+rest+"</trt:"+operation+">")
	}
	told := func() string { // what GetStreamUri says
		t.Helper()
		reply := asks("GetStreamUri", "<trt:StreamSetup><tt:Stream>RTP-Unicast</tt:Stream><tt:Transport><tt:Protocol>RTSP</tt:Protocol></tt:Transport></trt:StreamSetup>")
		if given := reply.FindElement("MediaUri/Uri"); given != nil && given.Text() == address {
			return "an address"
		}
		if reason := reply.FindElement("Reason/Text"); reason != nil && strings.Contains(reason.Text(), "pictures") {
			return strings.Join(subcodes(reply), " ")
		}
		return textOf(t, reply)
	}
	described := func() string { // the tracks that DESCRIBE gives, or its status
		t.Helper()
		u, err := base.ParseURL(address)
		if err != nil {
			t.Fatal(err)
		}
		c := &gortsplib.Client{Scheme: u.Scheme, Host: u.Host}
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		stream, _, err := c.Describe(u)
		var bad liberrors.ErrClientBadStatusCode
		if errors.As(err, &bad) {
			return strconv.Itoa(int(bad.Code))
		}
		if err != nil {
			t.Fatal(err)
		}
		var tracks []string
		for _, m := range stream.Medias {
			tracks = append(tracks, string(m.Type))
		}
		return strings.Join(tracks, " ")
	}

	parts := []struct{ kind, token string }{{"VideoSource", "video-source"}, {"VideoEncoder", "video-encoder-1"},
		{"AudioSource", "audio-source"}, {"AudioEncoder", "audio-encoder"}}
	for has := range 1 << len(parts) {
		name := "nothing"
		for i, part := range parts {
			if has>>i&1 == 1 {
				name += "+" + part.kind
			}
		}
		t.Run(name, func(t *testing.T) {
			ask.ask(t, service, "<trt:CreateProfile><trt:Name>Mine</trt:Name><trt:Token>mine</trt:Token></trt:CreateProfile>")
			for i, part := range parts {
				if has>>i&1 == 1 {
					asks("Add"+part.kind+"Configuration", "<trt:ConfigurationToken>"+part.token+"</trt:ConfigurationToken>")
				}
			}
			uri, tracks := "ter:Action ter:IncompleteConfiguration", "404"
			if has&3 == 3 {
				uri, tracks = "an address", "video"
				if has>>2 == 3 {
					tracks = "video audio"
				}
			}
			is(t, told(), uri)
			is(t, described(), tracks)
			asks("DeleteProfile", "")
		})
	}
}

// writer is where run writes, for a test that looks at each time that it does.
type writer func(p []byte) (int, error)

func (f writer) Write(p []byte) (int, error) { return f(p) }

// A line for each camera, in the order of the ports, once they are all bound.
func TestOutput(t *testing.T) {
	needsLinux(t, "127.0.0.2 is on its loopback, and not on that of others")
	cfg := configure(t, `{"clips": {"still": [`+strconv.Quote(filepath.Join(clips, "bars-mjpeg-360p.mp4"))+`]},
		"cameras": [{"name": "zoe", "clip": "still"}, {"name": "door", "profiles": [{"name": "small", "codec": "h264", "width": 640, "height": 360}]}]}`,
		"attic,uuid=6F9619FF-8B86-4D01-B42D-00CF4FC964FF")
	cfg.Advertise = "2001:db8::7"
	for range draws {
		draw(cfg)
		ctx, stop := context.WithCancel(t.Context())
		var out string
		err := run(ctx, cfg, writer(func(p []byte) (int, error) {
			for _, p := range portsOf(cfg) {
				if free, err := p.take(); err == nil {
					t.Errorf("a line is written, and %s is not bound", p.address())
					if err := free(); err != nil {
						t.Error(err)
					}
				}
			}
			// On the address of the interface alone: another of the loopback is free.
			ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.2", strconv.Itoa(cfg.Cameras[0].HTTPPort)))
			if err != nil {
				t.Error(err)
			} else if err := ln.Close(); err != nil {
				t.Error(err)
			}
			out += string(p)
			stop()
			return len(p), nil
		}))
		stop()
		if errors.Is(err, syscall.EADDRINUSE) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		first, rtsp := cfg.Cameras[0].HTTPPort, cfg.RTSPPort
		want := fmt.Sprintf(`zoe %s http://[2001:db8::7]:%d/onvif/device_service rtsp://[2001:db8::7]:%d/zoe/mjpeg
door %s http://[2001:db8::7]:%d/onvif/device_service rtsp://[2001:db8::7]:%d/door/small
attic 6f9619ff-8b86-4d01-b42d-00cf4fc964ff http://[2001:db8::7]:%d/onvif/device_service rtsp://[2001:db8::7]:%d/attic/main
`, cfg.Cameras[0].UUID, first, rtsp, cfg.Cameras[1].UUID, first+1, rtsp, first+2, rtsp)
		if out != want {
			t.Errorf("the output is\n%swant\n%s", out, want)
		}
		return
	}
	t.Fatalf("one of the ports was taken, %d times", draws)
}

// refuses runs a configuration that cannot be played, and gives the error. Nothing is
// written, and no goroutine is left.
func refuses(t *testing.T, cfg *config.Config) error {
	t.Helper()
	before := runtime.NumGoroutine()
	var out text
	ctx, stop := context.WithTimeout(t.Context(), patience)
	defer stop()
	err := run(ctx, cfg, &out)
	if err == nil {
		t.Fatal("it is played")
	}
	if out.String() != "" {
		t.Errorf("it writes %q", out.String())
	}
	noneLeft(t, before)
	return err
}

// says fails the test unless an error has all of these texts.
func says(t *testing.T, err error, texts ...string) {
	t.Helper()
	t.Logf("%v", err)
	for _, want := range texts {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error is %q, want %q in it", err, want)
		}
	}
}

// One port that is taken stops all, and those opened before it are free again. Those after it
// were never opened, and any other run of the machine may have them.
func TestPortTaken(t *testing.T) {
	for _, tc := range []struct {
		name  string
		taken int // in the order in which they are opened
		says  []string
	}{
		{"of the first camera", 0, []string{`camera "lab-1":`, "--http-port"}},
		{"of the last camera", 2, []string{`camera "lab-3":`, "--http-port"}},
		{"of RTSP", 5, []string{"RTSP", "--rtsp-port"}},
		{"of RTP", 3, []string{"RTSP", "--rtp-port"}},
		{"of RTCP", 4, []string{"RTSP", "--rtp-port"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := configure(t, "", "lab,count=3")
			for range draws {
				draw(cfg)
				all := portsOf(cfg)
				// The web of each camera, then, as gortsplib has it, RTP and RTCP before RTSP.
				opened := []port{all[0], all[1], all[2], all[4], all[5], all[3]}
				taken := opened[tc.taken]
				free, err := taken.take()
				if err != nil {
					continue
				}
				err = refuses(t, cfg)
				if !errors.Is(err, syscall.EADDRINUSE) {
					t.Errorf("run gives %v", err)
				}
				ours := strings.Contains(err.Error(), taken.address())
				if ours {
					says(t, err, tc.says...)
					allFree(t, cfg, opened[tc.taken:]...)
				}
				if err := free(); err != nil {
					t.Error(err)
				}
				if ours {
					return
				}
			}
			t.Fatalf("another port was taken, %d times", draws)
		})
	}
}

// A mistake is found before anything is bound, and said for a user to mend it.
func TestRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		file, camera string
		change       func(*config.Config)
		says         []string
	}{
		"no such clip": {camera: "front,clip=bras",
			says: []string{`camera "front":`, `clip "bras"`, "bars, test, test2"}},
		"no such clip, beside those of the file": {
			file:   `{"clips": {"street": [` + strconv.Quote(filepath.Join(clips, "bars-h264-360p.mp4")) + `]}}`,
			camera: "front,clip=bras",
			says:   []string{`camera "front":`, `clip "bras"`, "bars, street, test, test2"}},
		"no such file": {file: `{"clips": {"street": ["/nowhere/street.mp4"]}}`, camera: "front",
			says: []string{`clip "street"`, "/nowhere/street.mp4", "no such file"}},
		"no such policy": {camera: "front,events=rurl-road",
			says: []string{`camera "front":`, `policy "rurl-road"`, "city-street, front-door, quiet, rural-road, steady"}},
		"no such policy, beside those of the file": {file: `{"policies": {"busy": {"activities": []}, "alley": {"activities": []}}}`, camera: "front,events=rurl-road",
			says: []string{`camera "front":`, `policy "rurl-road"`, "steady, alley, busy"}},
		"a policy that is wrong, and of no camera": {file: `{"policies": {"busy": {"activities": 3}}}`, camera: "front",
			says: []string{"policy", `"busy"`, "want a list"}},
		"a mode that the clip has not": {
			file: `{"cameras": [{"name": "front", "profiles": [{"name": "small", "codec": "h264", "width": 640, "height": 360},
				{"name": "huge", "codec": "h264", "width": 1920, "height": 1080}]}]}`,
			says: []string{`camera "front":`, `profile "huge"`, `clip "bars"`, "h264 1920x1080",
				"h264 1280x720, h264 640x360, h265 640x360, jpeg 640x360"}},
		"a mode that the clip has not, but for its height": {
			file: `{"cameras": [{"name": "front", "profiles": [{"name": "tall", "codec": "h264", "width": 640, "height": 480}]}]}`,
			says: []string{`camera "front":`, `profile "tall"`, `clip "bars"`, "h264 640x480",
				"h264 1280x720, h264 640x360, h265 640x360, jpeg 640x360"}},
		"no such interface": {camera: "front", change: func(cfg *config.Config) { cfg.Interface = "eth77" },
			says: []string{"--interface", `"eth77"`, "lo"}},
	} {
		t.Run(name, func(t *testing.T) {
			var cameras []string
			if tc.camera != "" {
				cameras = append(cameras, tc.camera)
			}
			cfg := configure(t, tc.file, cameras...)
			if tc.change != nil {
				tc.change(cfg)
			}
			// All ports are taken: whoever would bind one first would say so.
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			cfg.Cameras[0].HTTPPort = ln.Addr().(*net.TCPAddr).Port
			cfg.RTSPPort = cfg.Cameras[0].HTTPPort
			says(t, refuses(t, cfg), tc.says...)
			if err := ln.Close(); err != nil {
				t.Error(err)
			}
		})
	}
}

// dial opens a connection to a port, until the end of the test.
func dial(t testing.TB, number int) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", port{"tcp", number}.address())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	})
	return c
}

// post is a request to the device service of a camera, with those headers.
func post(operation, headers string) string {
	body := `<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns="http://www.onvif.org/ver10/device/wsdl"><s:Body>` +
		operation + `</s:Body></s:Envelope>`
	return fmt.Sprintf("POST /onvif/device_service HTTP/1.1\r\nHost: a\r\nContent-Type: application/soap+xml\r\n%sContent-Length: %d\r\n\r\n%s",
		headers, len(body), body)
}

// said is the answer to a request, without its body.
func said(t testing.TB, c net.Conn, request string) (*http.Response, error) {
	t.Helper()
	return saidWithin(t, c, request, patience)
}

func saidWithin(t testing.TB, c net.Conn, request string, most time.Duration) (*http.Response, error) {
	t.Helper()
	if err := c.SetDeadline(time.Now().Add(most)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(c, request); err != nil {
		return nil, err
	}
	reply, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		return nil, err
	}
	if _, err := io.Copy(io.Discard, reply.Body); err != nil {
		t.Fatal(err)
	}
	return reply, reply.Body.Close()
}

// A client has all of a camera by the port of its web, which is what it is given for RTSP
// through HTTP. Sixteen viewers there hold as many connections as the web has places, and it
// answers beside them.
func TestTunnelByTheWeb(t *testing.T) {
	cfg := configure(t, "", "front,audio=aac", "back")
	addresses := start(t, cfg)
	front, back := connect(t, addresses[0]), connect(t, addresses[1])
	// given is the address that a camera tells for RTSP through HTTP: that of its own port.
	given := func(c client, number int) string {
		t.Helper()
		reply, err := media.Call_GetStreamUri(t.Context(), c.calls, media.GetStreamUri{
			StreamSetup:  onvif.StreamSetup{Stream: "RTP-Unicast", Transport: onvif.Transport{Protocol: "HTTP"}},
			ProfileToken: "main",
		})
		if err != nil {
			t.Fatal(err)
		}
		address := string(reply.MediaUri.Uri)
		if want := tunnelURL(cfg, number, "main"); address != want {
			t.Fatalf("the address for HTTP is %s, want %s", address, want)
		}
		return address
	}
	address := given(front, 0)
	view(t, given(back, 1)).keyFrame(t) // by the port of the second camera
	if v, err := watch(t, address, "wrong", gortsplib.ProtocolTCP); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("a wrong password gives %v, %v, want the status 401", v, err)
	}
	var viewers []*viewer
	for range 16 {
		viewers = append(viewers, view(t, address))
	}
	if _, err := front.GetDeviceInformation(t.Context(), device.GetDeviceInformation{}); err != nil {
		t.Errorf("the web of a camera that has its viewers: %v", err)
	}
	for _, v := range viewers {
		v.keyFrame(t)
	}
	// The path says which camera, whatever the port.
	view(t, strings.Replace(tunnelURL(cfg, 0, "main"), "/front/", "/back/", 1)).keyFrame(t)

	if _, err := device.Call_SystemReboot(t.Context(), front.calls, device.SystemReboot{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a camera that restarts and plays nothing", func() bool {
		_, err := watch(t, address, password, gortsplib.ProtocolTCP)
		return err != nil && strings.Contains(err.Error(), "503")
	})
}

// Told to stop, run ends at once, with its clients there, silent ones included. Those of the
// web who are slow are cut after three seconds: TestClose of the web package sees that.
func TestStops(t *testing.T) {
	cfg := configure(t, "", "front,audio=aac", "back")
	r := launch(t, cfg)
	viewers := []*viewer{view(t, streamURL(cfg, "front", "main")), view(t, tunnelURL(cfg, 0, "main"))}
	for _, v := range viewers {
		v.next(t)
	}
	if _, err := said(t, dial(t, cfg.Cameras[0].HTTPPort), post("<GetSystemDateAndTime/>", "")); err != nil { // and it stays
		t.Fatal(err)
	}
	dial(t, cfg.RTSPPort) // who says nothing
	dial(t, cfg.Cameras[1].HTTPPort)
	start := time.Now()
	r.stop()
	if err := r.end(t); err != nil {
		t.Errorf("run gives %v", err)
	}
	took := time.Since(start)
	t.Logf("it ends after %v", took)
	if took >= 3*time.Second {
		t.Errorf("it ends after %v", took)
	}
	allFree(t, cfg)
	for _, v := range viewers {
		v.Close()
	}
	noneLeft(t, r.before)
}

// Nobody is told of cameras that do not answer any more, when it is told to stop before.
func TestNoLineOnceItIsOver(t *testing.T) {
	cfg := configure(t, "", "lab,count=32")
	ctx, stop := context.WithCancel(t.Context())
	stop()
	for range draws {
		draw(cfg)
		var out text
		err := run(ctx, cfg, &out)
		if errors.Is(err, syscall.EADDRINUSE) {
			continue
		}
		if err != nil || out.String() != "" {
			t.Errorf("run gives %v, and writes %q", err, out.String())
		}
		return
	}
	t.Fatalf("one of the ports was taken, %d times", draws)
}

// breaks is why breakListener needs Linux.
const breaks = "a listener is found in /proc/self/fd"

// breakListener has the system end a listener of this process, as if it had failed.
func breakListener(t *testing.T, number int) {
	t.Helper()
	files, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		fd, err := strconv.Atoi(f.Name())
		if err != nil {
			t.Fatal(err)
		}
		// The errors are those of the files that are no sockets.
		if listens, err := syscall.GetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_ACCEPTCONN); err != nil || listens == 0 {
			continue
		}
		if at, err := syscall.Getsockname(fd); err == nil {
			if at, ok := at.(*syscall.SockaddrInet4); ok && at.Port == number {
				if err := syscall.Shutdown(fd, syscall.SHUT_RDWR); err != nil {
					t.Fatal(err)
				}
				return
			}
		}
	}
	t.Fatalf("nobody listens on %d", number)
}

// When a server fails, all stop, and its error is given.
func TestServerFails(t *testing.T) {
	needsLinux(t, breaks)
	for i, tc := range []struct {
		name string
		says []string
	}{
		{"of the web", []string{`camera "lab-2": web server: `, "accept"}},
		{"of RTSP", []string{"RTSP server: ", "accept"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := configure(t, "", "lab,count=2")
			r := launch(t, cfg)
			v := view(t, streamURL(cfg, "lab-1", "main"))
			v.next(t)
			breakListener(t, []int{cfg.Cameras[1].HTTPPort, cfg.RTSPPort}[i])
			err := r.end(t)
			if err == nil {
				t.Fatal("run gives no error")
			}
			says(t, err, tc.says...)
			if err := v.Wait(); err == nil {
				t.Error("the viewer goes on")
			}
			allFree(t, cfg)
			v.Close()
			noneLeft(t, r.before)
		})
	}
}

// The failures that come after the first may come from it.
func TestFirstFailure(t *testing.T) {
	needsLinux(t, breaks)
	cfg := configure(t, "", "lab,count=2")
	for range draws {
		draw(cfg)
		err := run(t.Context(), cfg, writer(func([]byte) (int, error) {
			breakListener(t, cfg.Cameras[0].HTTPPort)
			// The RTSP server ends because the other has failed.
			eventually(t, "RTSP is over", func() bool {
				free, err := port{"tcp", cfg.RTSPPort}.take()
				return err == nil && free() == nil
			})
			return 0, errors.New("no space left")
		}))
		if errors.Is(err, syscall.EADDRINUSE) {
			continue
		}
		if err == nil {
			t.Fatal("run gives no error")
		}
		says(t, err, `camera "lab-1": web server: `)
		return
	}
	t.Fatalf("one of the ports was taken, %d times", draws)
}

// Whoever started it waits for the lines: when they cannot be written, it ends.
func TestOutputFails(t *testing.T) {
	cfg := configure(t, "", "lab,count=2")
	before, full := runtime.NumGoroutine(), errors.New("no space left")
	for range draws {
		draw(cfg)
		err := run(t.Context(), cfg, writer(func([]byte) (int, error) { return 0, full }))
		noneLeft(t, before)
		if errors.Is(err, syscall.EADDRINUSE) {
			continue
		}
		if !errors.Is(err, full) {
			t.Fatalf("run gives %v", err)
		}
		says(t, err, "the lines")
		allFree(t, cfg)
		return
	}
	t.Fatalf("one of the ports was taken, %d times", draws)
}

// The connections of the web are bounded for all the cameras together: one that waits at one
// of them is closed for who comes to another.
func TestConnectionsOfTheProcess(t *testing.T) {
	const most = 256
	cfg := configure(t, "", "lab,count=9")
	start(t, cfg)
	answered := func(c net.Conn) bool {
		reply, err := said(t, c, post("<GetSystemDateAndTime/>", ""))
		return err == nil && reply.StatusCode == http.StatusOK
	}
	var all []net.Conn
	closed := func() (n int) {
		for _, c := range all {
			if err := c.SetReadDeadline(time.Now().Add(time.Millisecond)); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
				n++
			}
		}
		return n
	}
	for i := range most {
		c := dial(t, cfg.Cameras[i%8].HTTPPort)
		if !answered(c) {
			t.Fatalf("connection %d has no answer", i)
		}
		all = append(all, c)
	}
	if n := closed(); n != 0 {
		t.Errorf("there are %d connections, and %d are closed", most, n)
	}
	if !answered(dial(t, cfg.Cameras[8].HTTPPort)) {
		t.Errorf("there are %d connections that wait, and one more is not answered", most)
	}
	eventually(t, "a connection closed for one more", func() bool { return closed() > 0 })
	if n := closed(); n > 1 {
		t.Errorf("%d connections are closed for one more", n)
	}
}

// counted is a transport that counts the requests, and keeps the errors of those that fail.
type counted struct {
	*http.Transport
	mu     sync.Mutex
	asked  int
	failed []error
}

func (c *counted) RoundTrip(r *http.Request) (*http.Response, error) {
	reply, err := c.Transport.RoundTrip(r)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asked++
	if err != nil {
		c.failed = append(c.failed, err)
	}
	return reply, err
}

// An agent asks for all the profiles of a camera at the same time, on as many connections as it
// has requests, which are more than the camera has places. All are answered.
func TestProfilesAtOnce(t *testing.T) {
	profiles := []string{`{"name": "p0", "codec": "jpeg", "width": 640, "height": 360}`} // which a camera has to have
	for i := range 15 {
		profiles = append(profiles, fmt.Sprintf(`{"name": "p%d", "codec": "h264", "width": 640, "height": 360}`, i+1))
	}
	cfg := configure(t, fmt.Sprintf(`{"cameras": [{"name": "lab", "profiles": [%s]}]}`, strings.Join(profiles, ", ")))
	at, err := url.Parse(start(t, cfg)[0])
	if err != nil {
		t.Fatal(err)
	}
	// That of an http.Client that is not told anything.
	transport := &counted{Transport: http.DefaultTransport.(*http.Transport).Clone()}
	t.Cleanup(transport.CloseIdleConnections)
	appliance, err := sdk.NewDevice(t.Context(), networking.ClientInfo{Xaddr: at.Host},
		networking.ClientAuth{Username: user, Password: password}, &http.Client{Transport: transport})
	if err != nil {
		t.Fatal(err)
	}
	camera, _ := appliance.ProfileS()
	got := camera.FetchMediaProfiles(t.Context()).Profiles
	if len(got) != len(profiles) {
		t.Errorf("there are %d profiles, want %d", len(got), len(profiles))
	}
	for token, p := range got {
		if want := streamURL(cfg, "lab", string(token)); string(p.Uris.Stream.Uri) != want {
			t.Errorf("the address of %s is %q, want %s", token, p.Uris.Stream.Uri, want)
		}
	}
	if n := len(transport.failed); n > 0 {
		t.Errorf("%d requests of %d fail, as by: %v", n, transport.asked, transport.failed[0])
	}
}

// So are the large requests that are in memory at once.
func TestLargeRequestsOfTheProcess(t *testing.T) {
	const most = 8
	cfg := configure(t, "", "lab,count=3")
	start(t, cfg)
	const large = "POST /onvif/device_service HTTP/1.1\r\nHost: a\r\nContent-Type: text/xml\r\nExpect: 100-continue\r\nContent-Length: 100000\r\n\r\n"
	for i := range most + 1 {
		reply, err := said(t, dial(t, cfg.Cameras[i%3].HTTPPort), large)
		if err != nil {
			t.Fatal(err)
		}
		want := http.StatusContinue // once it has its place
		if i == most {
			want = http.StatusServiceUnavailable
		}
		if reply.StatusCode != want {
			t.Errorf("large request %d gets the status %d, want %d", i, reply.StatusCode, want)
		}
	}
}

func md5Of(parts ...string) string {
	sum := md5.Sum([]byte(strings.Join(parts, ":")))
	return hex.EncodeToString(sum[:])
}

// digest logs in by HTTP Digest, RFC 2617, and gives the status.
func digest(t *testing.T, number int, user, password string) int {
	t.Helper()
	const path = "/onvif/device_service"
	c := dial(t, number)
	reply, err := said(t, c, post("<GetDeviceInformation/>", ""))
	if err != nil {
		t.Fatal(err)
	}
	challenge := map[string]string{}
	for _, m := range regexp.MustCompile(`(\w+)="([^"]*)"`).FindAllStringSubmatch(reply.Header.Get("WWW-Authenticate"), -1) {
		challenge[m[1]] = m[2]
	}
	response := md5Of(md5Of(user, challenge["realm"], password), challenge["nonce"], "00000001", "c", "auth", md5Of("POST", path))
	reply, err = said(t, c, post("<GetDeviceInformation/>", fmt.Sprintf(
		`Authorization: Digest username=%q, realm=%q, nonce=%q, uri=%q, qop=auth, nc=00000001, cnonce="c", response=%q`+"\r\n",
		user, challenge["realm"], challenge["nonce"], path, response)))
	if err != nil {
		t.Fatal(err)
	}
	return reply.StatusCode
}

// No password goes to the output, to the log, nor into an error, with --debug: the log then
// tells of the requests refused, which it does not without, see TestProcess.
func TestNoPasswordIsShown(t *testing.T) {
	before := utils.Logger
	defer func() { utils.Logger = before }()
	utils.Logger = utils.Logger.Level(infoLevel) // as main does
	t.Setenv("CAMS_ONVIF_USER", user)
	t.Setenv("CAMS_ONVIF_PASSWORD", password)
	logged.take()
	const wrong, other = "Wr0ng-that-nothing-else-has", "0ther-that-nothing-else-has"
	var shown strings.Builder
	cfg := configure(t, "", "front")
	t.Run("logins", func(t *testing.T) {
		r := launchBy(t, cfg, serveDebug)
		addresses := r.untilTheEnd(t)
		shown.WriteString(fmt.Sprintln(r.lines))
		for _, given := range []string{password, wrong} {
			right := given == password
			client, err := login(t, addresses[0], given)
			if err != nil {
				t.Fatal(err)
			}
			users := []onvif.User{{Username: "guest", Password: other, UserLevel: "User"}}
			if _, err := client.CreateUsers(t.Context(), device.CreateUsers{User: users}); (err == nil) != right {
				t.Errorf("by a token with %s: %v", given, err)
			}
			if status := digest(t, cfg.Cameras[0].HTTPPort, user, given); (status == http.StatusOK) != right {
				t.Errorf("by HTTP Digest with %s: status %d", given, status)
			}
			if _, err := watch(t, streamURL(cfg, "front", "main"), given, gortsplib.ProtocolTCP); (err == nil) != right {
				t.Errorf("by RTSP with %s: %v", given, err)
			}
		}
	})
	t.Run("refused", func(t *testing.T) {
		for name, value := range map[string]string{"CAMS_ONVIF_USER": strings.Repeat("a", 65), "CAMS_ONVIF_PASSWORD": strings.Repeat(password, 5)} {
			t.Run(name, func(t *testing.T) {
				t.Setenv(name, value)
				status, out, said := runArgs(t, "serve", "--debug", "--camera", "front")
				if status != utils.ExitUsage || !strings.Contains(said, name) {
					t.Errorf("status %d, and it says %q", status, said)
				}
				shown.WriteString(out + said)
			})
		}
	})
	shown.WriteString(logged.take())
	for _, refused := range []string{`"camera":"front","operation":"CreateUsers"`, `"camera":"front","profile":"main"`} {
		if !strings.Contains(shown.String(), refused) {
			t.Errorf("the log has no %s of the logins refused:\n%s", refused, shown.String())
		}
	}
	for _, secret := range []string{password, wrong, other} {
		if strings.Contains(shown.String(), secret) {
			t.Errorf("%s is shown:\n%s", secret, shown.String())
		}
	}
}

func TestWarnings(t *testing.T) {
	const (
		noMulticast = "map[interface:lo message:"
		noAuth      = "map[message:--insecure-no-auth: "
	)
	street := `{"clips": {"street": [` + strconv.Quote(filepath.Join(clips, "bars-h264-360p.mp4")) + `],
		"alley": [` + strconv.Quote(filepath.Join(clips, "bars-h264-360p.mp4")) + `]}}`
	for name, tc := range map[string]struct {
		file, camera string
		change       func(*config.Config)
		want         []string // how they start, but for that of lo
	}{
		"none but that of lo": {camera: "a"},
		"no credential": {camera: "a", change: func(cfg *config.Config) { cfg.InsecureNoAuth, cfg.Password = true, "" },
			want: []string{noAuth}},
		// Once for two cameras, and not for a clip that nobody plays.
		"a clip without MJPEG": {file: street, camera: "a,clip=street,count=2", want: []string{"map[clip:street message:"}},
	} {
		t.Run(name, func(t *testing.T) {
			logged.take()
			cfg := configure(t, tc.file, tc.camera)
			if tc.change != nil {
				tc.change(cfg)
			}
			start(t, cfg)
			all := warnings(t)
			t.Logf("%q", all)
			got := slices.DeleteFunc(slices.Clone(all), func(w string) bool { return strings.HasPrefix(w, noMulticast) })
			if !slices.EqualFunc(got, tc.want, strings.HasPrefix) {
				t.Errorf("the warnings are %q, want %q", got, tc.want)
			}
			t.Run("that of lo", func(t *testing.T) {
				silentLoopback(t)
				is(t, len(all)-len(got), 1)
			})
		})
	}
}

// Without a login, who can reach the cameras matters.
func TestWarnings_NoAuth(t *testing.T) {
	cfg := configure(t, "", "a")
	cfg.InsecureNoAuth = true
	for host, open := range map[string]bool{"127.0.0.1": false, "::1": false, "192.0.2.7": true, "2001:db8::7": true} {
		logged.take()
		warn(cfg, host, nil)
		first := warnings(t)[0]
		if strings.Contains(first, "not a loopback address") != open || strings.Contains(first, host) != open {
			t.Errorf("on %s the warning is %q", host, first)
		}
	}
}

// The process itself, which is this test binary: it says where its cameras are, and to be
// told to stop is how it ends.
func TestProcess(t *testing.T) {
	p := launchSelf(t, "lab,count=2")
	first := p.cfg.Cameras[0].HTTPPort
	for i, line := range p.lines {
		if want := fmt.Sprintf("lab-%d %s http://127.0.0.1:%d/", i+1, p.cfg.Cameras[i].UUID, first+i); !strings.HasPrefix(line, want) {
			t.Errorf("line %d is %q, want it to start with %q", i, line, want)
		}
	}
	// What a client does wrong is for debug, which is not shown.
	if reply, err := said(t, dial(t, first), "GET / HTTP/1.1\r\nHost: a\r\n\r\n"); err != nil || reply.StatusCode != http.StatusNotFound {
		t.Errorf("a camera answers %v, %v", reply, err)
	}
	notifyTalker(t, fmt.Sprintf("http://127.0.0.1:%d/onvif/device_service", first))
	p.stop(t)
	ofLo := 0
	for line := range strings.Lines(p.logs.String()) {
		if !strings.Contains(line, "WRN this interface has no multicast") {
			t.Errorf("it says %q, want one warning alone, that of lo", line)
			continue
		}
		ofLo++
	}
	t.Run("the warning of lo", func(t *testing.T) {
		silentLoopback(t)
		is(t, ofLo, 1)
	})
}

// notifyTalker has a camera notify a consumer that says more than its answer, which net/http
// prints by the standard logger, and waits until it is done with it.
func notifyTalker(t *testing.T, camera string) {
	t.Helper()
	talker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer talker.Close()
	left := make(chan error, 1)
	go func() {
		c, err := talker.Accept()
		if err == nil {
			defer c.Close()
			_, err = http.ReadRequest(bufio.NewReader(c))
		}
		if err == nil {
			_, err = io.WriteString(c, "HTTP/1.1 204 No Content\r\n\r\nand more")
		}
		if err == nil {
			_, err = io.Copy(io.Discard, c)
		}
		left <- err
	}()
	address := event.EndpointReferenceType{Address: event.AttributedURIType("http://" + talker.Addr().String())}
	if _, err := event.Call_Subscribe(t.Context(), connect(t, camera).calls, event.Subscribe{ConsumerReference: address}); err != nil {
		t.Fatal(err)
	}
	if err := next(t, left, "end of the connection to the consumer"); err != nil && !errors.Is(err, syscall.ECONNRESET) {
		t.Error(err)
	}
}
