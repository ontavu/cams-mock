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
	"context"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/soap"
	"github.com/ontavu/onvif/v2/device"
	"github.com/ontavu/onvif/v2/networking"
	"github.com/ontavu/onvif/v2/sdk"
	xonvif "github.com/ontavu/onvif/v2/xsd/onvif"
)

var account = networking.ClientAuth{Username: "admin", Password: "secret-of-a-test"}

// start serves a camera on a loopback address, its clock being now.
func start(t *testing.T, auth bool, now func() time.Time) (camera.Camera, *httptest.Server) {
	t.Helper()
	cam, err := camera.New("front-door", "")
	if err != nil {
		t.Fatal(err)
	}
	var credentials *soap.Credentials
	if auth {
		credentials = &soap.Credentials{Username: account.Username, Password: account.Password}
	}
	srv := httptest.NewServer(New(cam, credentials, now))
	t.Cleanup(srv.Close)
	return cam, srv
}

// connect reaches a camera with the library cams-agent reaches one with.
func connect(t *testing.T, srv *httptest.Server, auth networking.ClientAuth) (*networking.Client, sdk.Appliance) {
	t.Helper()
	client, err := networking.NewClient(networking.ClientInfo{Xaddr: srv.Listener.Addr().String()}, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	appliance, err := sdk.WrapClient(t.Context(), client, auth)
	if err != nil {
		t.Fatal(err)
	}
	return client, appliance
}

func TestClientOfCamsAgent(t *testing.T) {
	cam, srv := start(t, true, time.Now)
	client, appliance := connect(t, srv, account)

	ref, err := device.Call_GetEndpointReference(t.Context(), client, device.GetEndpointReference{})
	if err != nil {
		t.Fatal(err)
	}
	if ref.GUID != cam.EndpointReference() {
		t.Errorf("identifier %q, want %q", ref.GUID, cam.EndpointReference())
	}

	profileS, ok := appliance.ProfileS()
	if !ok {
		t.Fatalf("no Profile S client over %v", appliance.GetServices())
	}
	offered := profileS.FetchMediaProfiles(t.Context()).Profiles
	if len(offered) != len(cam.Profiles) {
		t.Fatalf("%d profiles, want %d", len(offered), len(cam.Profiles))
	}
	for _, want := range cam.Profiles {
		got := offered[xonvif.ReferenceToken(want.Token)]
		if got == nil {
			t.Errorf("no profile %q", want.Token)
			continue
		}
		enc := got.Profile.VideoEncoderConfiguration
		if enc.Encoding != "H264" || int(enc.Resolution.Width) != want.Width || int(enc.Resolution.Height) != want.Height ||
			int(enc.H264.GovLength) != want.GOP || int(enc.RateControl.FrameRateLimit) != want.FrameRate ||
			int(enc.RateControl.BitrateLimit) != want.Bitrate {
			t.Errorf("profile %q is %+v, want %+v", want.Token, enc, want)
		}
		// Nothing is streamed yet, and nothing says it is.
		if uri := got.Uris.Stream.Uri; uri != "" {
			t.Errorf("profile %q streams at %q", want.Token, uri)
		}
	}

	info, err := device.Call_GetDeviceInformation(t.Context(), client, device.GetDeviceInformation{})
	if err != nil {
		t.Fatal(err)
	}
	if info.Model != cam.Model || info.SerialNumber != cam.Serial || info.Manufacturer != cam.Manufacturer ||
		info.FirmwareVersion != cam.Firmware || info.HardwareId != cam.Hardware {
		t.Errorf("the device says it is %+v", info)
	}
}

// A client stamps its credentials by the camera's clock, which it asks for
// first and with no credentials. So a camera whose clock is wrong is reached
// all the same.
func TestCameraWhoseClockIsWrong(t *testing.T) {
	for title, now := range map[string]func() time.Time{
		"slow": func() time.Time { return time.Now().Add(-36 * time.Hour) },
		"fast": func() time.Time { return time.Now().Add(400 * 24 * time.Hour) },
		"1970": func() time.Time { return time.Unix(3600, 0).In(time.FixedZone("", 7200)) },
	} {
		t.Run(title, func(t *testing.T) {
			_, srv := start(t, true, now)
			client, _ := connect(t, srv, account)
			if _, err := device.Call_GetDeviceInformation(t.Context(), client, device.GetDeviceInformation{}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// message is a request with no credentials.
func message(namespace, body string) string {
	return `<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope" xmlns:o="` + namespace + `"><s:Body>` +
		body + `</s:Body></s:Envelope>`
}

func post(t *testing.T, srv *httptest.Server, path, contentType, body string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(data)
}

const soapType = "application/soap+xml; charset=utf-8"

func TestRequests(t *testing.T) {
	_, locked := start(t, true, time.Now)
	_, open := start(t, false, time.Now)
	for _, tc := range []struct {
		title      string
		srv        *httptest.Server
		path, body string
		status     int
		says       string
	}{
		// ONVIF Core section 5.12.2.3: the access class PRE_AUTH.
		{"the time, to anybody", locked, DevicePath, message(namespaceDevice, `<o:GetSystemDateAndTime/>`), 200, "UTCDateTime"},
		{"the services, to anybody", locked, DevicePath, message(namespaceDevice, `<o:GetCapabilities/>`), 200, mediaPath},
		{"the identifier, to anybody", locked, DevicePath, message(namespaceDevice, `<o:GetEndpointReference/>`), 200, "urn:uuid:"},
		// And every other one.
		{"the device, to nobody", locked, DevicePath, message(namespaceDevice, `<o:GetDeviceInformation/>`), 400, "ter:NotAuthorized"},
		{"the scopes, to nobody", locked, DevicePath, message(namespaceDevice, `<o:GetScopes/>`), 400, "ter:NotAuthorized"},
		{"the streams, to nobody", locked, mediaPath, message(namespaceMedia, `<o:GetProfiles/>`), 400, "ter:NotAuthorized"},
		{"what is not there, to nobody", locked, DevicePath, message(namespaceDevice, `<o:SystemReboot/>`), 400, "ter:NotAuthorized"},
		{"an open operation at another service", locked, mediaPath, message(namespaceDevice, `<o:GetCapabilities/>`), 400, "ter:NotAuthorized"},
		{"the device of an open camera", open, DevicePath, message(namespaceDevice, `<o:GetDeviceInformation/>`), 200, "cams-mock"},
		{"the scopes of an open camera", open, DevicePath, message(namespaceDevice, `<o:GetScopes/>`), 200, "onvif://www.onvif.org/name/front-door"},

		{"every service, asked for", open, DevicePath, message(namespaceDevice, `<o:GetCapabilities><o:Category>All</o:Category></o:GetCapabilities>`), 200, mediaPath},
		{"a service there is not", open, DevicePath, message(namespaceDevice, `<o:GetCapabilities><o:Category>PTZ</o:Category></o:GetCapabilities>`), 500, "ter:NoSuchService"},
		{"a category that is none", open, DevicePath, message(namespaceDevice, `<o:GetCapabilities><o:Category>x</o:Category></o:GetCapabilities>`), 400, "ter:InvalidArgVal"},
		{"a profile", open, mediaPath, message(namespaceMedia, `<o:GetProfile><o:ProfileToken>sub</o:ProfileToken></o:GetProfile>`), 200, "encoder-sub"},
		{"a profile there is not", open, mediaPath, message(namespaceMedia, `<o:GetProfile><o:ProfileToken>x</o:ProfileToken></o:GetProfile>`), 400, "ter:NoProfile"},
		{"no profile", open, mediaPath, message(namespaceMedia, `<o:GetProfile/>`), 400, "ter:NoProfile"},
		{"a stream, which there is not yet", open, mediaPath, message(namespaceMedia, `<o:GetStreamUri><o:ProfileToken>main</o:ProfileToken></o:GetStreamUri>`), 500, "ter:ActionNotSupported"},
		{"an operation of another service", open, DevicePath, message(namespaceMedia, `<o:GetProfiles/>`), 400, "ter:UnknownAction"},
		{"no operation", open, DevicePath, message(namespaceDevice, ``), 400, "ter:Tag"},
		{"no XML", open, DevicePath, "hello", 400, "ter:WellFormed"},
		{"nothing", open, DevicePath, "", 400, "Bad Request"},
		{"too much", open, DevicePath, message(namespaceDevice, strings.Repeat(" ", maxRequestBytes)), 413, ""},
	} {
		t.Run(tc.title, func(t *testing.T) {
			status, reply := post(t, tc.srv, tc.path, soapType, tc.body)
			if status != tc.status || !strings.Contains(reply, tc.says) {
				t.Fatalf("%d %s, want %d and %q", status, reply, tc.status, tc.says)
			}
		})
	}

	t.Run("another type", func(t *testing.T) {
		if status, _ := post(t, open, DevicePath, "application/json", "{}"); status != http.StatusUnsupportedMediaType {
			t.Fatalf("status %d", status)
		}
	})
	t.Run("another method", func(t *testing.T) {
		resp, err := open.Client().Head(open.URL + DevicePath)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("status %d", resp.StatusCode)
		}
	})
}

// A category asked for alone is answered alone.
func TestOneCategoryOfCapabilities(t *testing.T) {
	_, srv := start(t, false, time.Now)
	_, reply := post(t, srv, DevicePath, soapType,
		message(namespaceDevice, `<o:GetCapabilities><o:Category>Media</o:Category></o:GetCapabilities>`))
	if !strings.Contains(reply, mediaPath) || strings.Contains(reply, DevicePath) {
		t.Fatalf("answered %s", reply)
	}
}

// Every element of a reply is in the namespace the WSDL gives it. The client
// above does not look: it takes an element by its local name alone.
func TestNamespacesOnTheWire(t *testing.T) {
	_, srv := start(t, false, time.Now)
	// The elements each WSDL declares itself, in its own namespace. Those of the
	// types they are made of are onvif.xsd's.
	own := map[string]bool{
		"SystemDateAndTime": true, "Capabilities": true, "GUID": true, "Manufacturer": true, "Model": true,
		"FirmwareVersion": true, "SerialNumber": true, "HardwareId": true, "Scopes": true, "Profiles": true, "Profile": true,
	}
	for _, tc := range []struct{ path, namespace, operation string }{
		{DevicePath, namespaceDevice, `<o:GetSystemDateAndTime/>`},
		{DevicePath, namespaceDevice, `<o:GetCapabilities/>`},
		{DevicePath, namespaceDevice, `<o:GetEndpointReference/>`},
		{DevicePath, namespaceDevice, `<o:GetDeviceInformation/>`},
		{DevicePath, namespaceDevice, `<o:GetScopes/>`},
		{mediaPath, namespaceMedia, `<o:GetProfiles/>`},
		{mediaPath, namespaceMedia, `<o:GetProfile><o:ProfileToken>main</o:ProfileToken></o:GetProfile>`},
	} {
		t.Run(tc.operation, func(t *testing.T) {
			status, reply := post(t, srv, tc.path, soapType, message(tc.namespace, tc.operation))
			if status != http.StatusOK {
				t.Fatalf("%d %s", status, reply)
			}
			m, err := soap.Parse([]byte(reply))
			if err != nil {
				t.Fatal(err)
			}
			op, err := m.Operation()
			if err != nil {
				t.Fatal(err)
			}
			if op.XMLName.Space != tc.namespace || !strings.HasSuffix(op.XMLName.Local, "Response") {
				t.Fatalf("a reply of %v", op.XMLName)
			}
			if len(op.Children) == 0 {
				t.Fatal("an empty reply")
			}
			var walk func(e *soap.Element, depth int)
			walk = func(e *soap.Element, depth int) {
				want := namespaceSchema
				if depth == 0 {
					if !own[e.XMLName.Local] {
						t.Errorf("%s is no element of the reply", e.XMLName.Local)
					}
					want = tc.namespace
				}
				if e.XMLName.Space != want {
					t.Errorf("%s is in %q, want %q", e.XMLName.Local, e.XMLName.Space, want)
				}
				for i := range e.Children {
					walk(&e.Children[i], depth+1)
				}
			}
			for i := range op.Children {
				walk(&op.Children[i], 0)
			}
			// What a prefix left undeclared would do is an element whose name holds
			// it, which a strict reader refuses.
			if err := xml.Unmarshal([]byte(reply), new(struct{})); err != nil {
				t.Error(err)
			}
		})
	}
}

// The addresses a camera gives are those it was reached at, whatever the
// client says it asked.
func TestAddressesAreTheCameras(t *testing.T) {
	_, srv := start(t, false, time.Now)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+DevicePath,
		strings.NewReader(message(namespaceDevice, `<o:GetCapabilities/>`)))
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "elsewhere.example"
	req.Header.Set("Content-Type", soapType)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "elsewhere") || !strings.Contains(string(data), srv.URL+mediaPath) {
		t.Fatalf("answered %s", data)
	}
}
