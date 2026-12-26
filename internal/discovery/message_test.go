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

package discovery

import (
	"strings"
	"testing"

	"github.com/ontavu/cams-mock/internal/camera"
)

const probeID = "urn:uuid:0a6dc791-2be6-4991-9af1-454778a1917a"

// probeOf is a Probe as go-wsd sends one, whose types and scopes are given as
// the elements that hold them.
func probeOf(inside string) string {
	return `<?xml version="1.0" encoding="UTF-8"?>` +
		`<soap-env:Envelope xmlns:soap-env="http://www.w3.org/2003/05/soap-envelope" xmlns:a="http://schemas.xmlsoap.org/ws/2004/08/addressing">` +
		`<soap-env:Header><a:Action soap-env:mustUnderstand="1">http://schemas.xmlsoap.org/ws/2005/04/discovery/Probe</a:Action>` +
		`<a:MessageID>` + probeID + `</a:MessageID>` +
		`<a:ReplyTo><a:Address>http://schemas.xmlsoap.org/ws/2004/08/addressing/role/anonymous</a:Address></a:ReplyTo>` +
		`<a:To soap-env:mustUnderstand="1">urn:schemas-xmlsoap-org:ws:2005:04:discovery</a:To></soap-env:Header>` +
		`<soap-env:Body><d:Probe xmlns:d="http://schemas.xmlsoap.org/ws/2005/04/discovery">` + inside + `</d:Probe></soap-env:Body></soap-env:Envelope>`
}

func testTarget(t *testing.T) Target {
	t.Helper()
	cam, err := camera.New("front-door", "")
	if err != nil {
		t.Fatal(err)
	}
	return Target{
		EndpointReference: cam.EndpointReference(),
		Scopes:            cam.Scopes(),
		XAddrs:            []string{"http://192.0.2.7:8080/onvif/device_service"},
	}
}

func TestMatches(t *testing.T) {
	target := testTarget(t)
	const device = `xmlns:x="http://www.onvif.org/ver10/device/wsdl"`
	const network = `xmlns:y="http://www.onvif.org/ver10/network/wsdl"`
	for _, tc := range []struct {
		title, inside string
		matches       bool
	}{
		{"anything", ``, true},
		{"no type in particular", `<d:Types/>`, true},
		{"a device", `<d:Types ` + device + `>x:Device</d:Types>`, true},
		{"a transmitter", `<d:Types ` + network + `>y:NetworkVideoTransmitter</d:Types>`, true},
		{"both", `<d:Types ` + device + ` ` + network + `> x:Device
			y:NetworkVideoTransmitter </d:Types>`, true},
		{"a device, by the default namespace", `<d:Types xmlns="http://www.onvif.org/ver10/device/wsdl">Device</d:Types>`, true},
		{"a device and a printer", `<d:Types ` + device + ` xmlns:p="urn:p">x:Device p:Printer</d:Types>`, false},
		{"the device of another namespace", `<d:Types xmlns:x="urn:x">x:Device</d:Types>`, false},
		{"a prefix nobody declared", `<d:Types>z:Device</d:Types>`, false},

		{"no scope", `<d:Scopes/>`, true},
		{"every ONVIF device", `<d:Scopes>onvif://www.onvif.org</d:Scopes>`, true},
		{"its name", `<d:Scopes>onvif://www.onvif.org/name/front-door</d:Scopes>`, true},
		{"its name, the host in another case", `<d:Scopes>ONVIF://WWW.onvif.org/name/front-door/</d:Scopes>`, true},
		{"its name and its hardware", `<d:Scopes>onvif://www.onvif.org/name/front-door onvif://www.onvif.org/hardware</d:Scopes>`, true},
		// ONVIF Core section 7.3.2.2.2: a segment is matched whole.
		{"the start of its name", `<d:Scopes>onvif://www.onvif.org/name/front</d:Scopes>`, false},
		{"its name in another case", `<d:Scopes>onvif://www.onvif.org/name/Front-Door</d:Scopes>`, false},
		{"more than its name", `<d:Scopes>onvif://www.onvif.org/name/front-door/left</d:Scopes>`, false},
		{"its name and another's", `<d:Scopes>onvif://www.onvif.org/name/front-door onvif://www.onvif.org/name/garden</d:Scopes>`, false},
		{"another authority", `<d:Scopes>onvif://www.example.org/name/front-door</d:Scopes>`, false},
		{"a scope that is no URI", `<d:Scopes>://%zz</d:Scopes>`, false},
		{"a scope that climbs", `<d:Scopes>onvif://www.onvif.org/name/..</d:Scopes>`, false},

		{"by the rule of URIs", `<d:Scopes MatchBy="` + matchByURI + `">onvif://www.onvif.org/name</d:Scopes>`, true},
		{"by the rule of strings", `<d:Scopes MatchBy="` + matchByString + `">onvif://www.onvif.org/name/front-door</d:Scopes>`, true},
		{"by the rule of strings, in part", `<d:Scopes MatchBy="` + matchByString + `">onvif://www.onvif.org/name</d:Scopes>`, false},
		{"by a rule nobody knows", `<d:Scopes MatchBy="urn:rule">onvif://www.onvif.org</d:Scopes>`, false},
	} {
		t.Run(tc.title, func(t *testing.T) {
			p, err := parseProbe([]byte(probeOf(tc.inside)))
			if err != nil {
				t.Fatal(err)
			}
			if p.messageID != probeID {
				t.Errorf("message %q", p.messageID)
			}
			if got := target.matches(p); got != tc.matches {
				t.Errorf("matches = %v, want %v", got, tc.matches)
			}
		})
	}
}

// unread are datagrams that are no Probe of this protocol, each of them dropped
// with no answer.
var unread = map[string]string{
	"nothing":          "",
	"no XML":           "M-SEARCH * HTTP/1.1\r\n\r\n",
	"a Probe cut":      probeOf("")[:400],
	"another version":  strings.ReplaceAll(probeOf(""), "http://schemas.xmlsoap.org/ws/2005/04/discovery", "http://docs.oasis-open.org/ws-dd/ns/discovery/2009/01"),
	"another action":   strings.Replace(probeOf(""), "discovery/Probe<", "discovery/Resolve<", 1),
	"no identifier":    strings.Replace(probeOf(""), probeID, "", 1),
	"a huge one":       strings.Replace(probeOf(""), probeID, strings.Repeat("a", maxMessageID+1), 1),
	"an empty body":    strings.Replace(probeOf(""), `<d:Probe xmlns:d="http://schemas.xmlsoap.org/ws/2005/04/discovery"></d:Probe>`, "", 1),
	"no header at all": `<e:Envelope xmlns:e="http://www.w3.org/2003/05/soap-envelope"><e:Body/></e:Envelope>`,
}

func TestParseProbeRefuses(t *testing.T) {
	for title, datagram := range unread {
		t.Run(title, func(t *testing.T) {
			if p, err := parseProbe([]byte(datagram)); err == nil {
				t.Fatalf("read as %+v", p)
			}
		})
	}
}

func FuzzParseProbe(f *testing.F) {
	f.Add([]byte(probeOf(`<d:Types xmlns:x="http://www.onvif.org/ver10/device/wsdl">x:Device</d:Types><d:Scopes>onvif://a/b</d:Scopes>`)))
	for _, datagram := range unread {
		f.Add([]byte(datagram))
	}
	cam, err := camera.New("front-door", "")
	if err != nil {
		f.Fatal(err)
	}
	target := Target{EndpointReference: cam.EndpointReference(), Scopes: cam.Scopes()}
	f.Fuzz(func(t *testing.T, data []byte) {
		p, err := parseProbe(data)
		if err != nil {
			return
		}
		if p.messageID == "" || len(p.messageID) > maxMessageID {
			t.Fatalf("a message identifier of %d bytes", len(p.messageID))
		}
		target.matches(p)
	})
}
