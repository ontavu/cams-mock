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

package soap_test

import (
	"context"
	"encoding/xml"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/soap"
	"github.com/ontavu/onvif/v2/networking"
	onvif "github.com/ontavu/onvif/v2/utils"
)

// Two requests as the client of onvif/v2 has them: it goes by the Go package of a
// request to choose the service, here soap_test, unless the request says where it
// goes.
type getModel struct {
	XMLName xml.Name `xml:"tds:GetModel"`
	Token   string   `xml:"tds:Token"`
}

type getMissing struct {
	XMLName xml.Name `xml:"tds:GetMissing"`
}

type pull struct {
	XMLName xml.Name `xml:"tev:Pull"`
	to      string
}

func (p pull) WSATo() string   { return p.to }
func (pull) WSAAction() string { return "urn:PullRequest" }

// The client of cams-agent logs in with a token, and reads replies and faults.
func TestClient(t *testing.T) {
	type model struct {
		XMLName xml.Name `xml:"tds:GetModelResponse"`
		Model   string   `xml:"tds:Model"`
	}
	d := &device{accounts: map[string]account{"admin": {"s3cr3t", soap.LevelAdministrator}}, offset: 3 * time.Hour}
	var asked soap.Request
	var token string
	handle := func(_ context.Context, r *soap.Request) (any, error) {
		asked, token = *r, soap.Text(r.Body, "Token")
		return model{Model: "a <b>"}, nil
	}
	server := httptest.NewServer(soap.NewHandler(d, false,
		soap.Service{Namespace: ns.Device, Operations: map[string]soap.Operation{
			"GetModel": {Access: soap.WriteSystem, Handle: handle}}},
		soap.Service{Namespace: ns.Event, Operations: map[string]soap.Operation{
			"Pull": {Access: soap.ReadMedia, Handle: handle, ReplyAction: "urn:PullResponse"}}},
	))
	defer server.Close()

	call := func(password string, offset time.Duration, request any) (string, error) {
		t.Helper()
		client, err := networking.NewClient(networking.ClientInfo{Xaddr: strings.TrimPrefix(server.URL, "http://")}, server.Client())
		if err != nil {
			t.Fatal(err)
		}
		client.AddEndpoint("soap_test", server.URL+"/onvif/any")
		client.SetAuth(networking.ClientAuth{Username: "admin", Password: password})
		client.SetClockOffset(offset)
		reply, err := client.CallMethod(t.Context(), request)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := reply.Body.Close(); err != nil {
				t.Error(err)
			}
		}()
		var envelope struct {
			Body struct {
				GetModelResponse struct{ Model string }
			}
		}
		err = networking.ReadAndParse(reply, &envelope, "GetModel")
		return envelope.Body.GetModelResponse.Model, err
	}

	if got, err := call("s3cr3t", d.offset, getModel{Token: "t"}); got != "a <b>" || err != nil {
		t.Errorf("GetModel gives %q, %v", got, err)
	}
	if asked.Path != "/onvif/any" || asked.To != "" || token != "t" {
		t.Errorf("asked %q of %q, to %q", token, asked.Path, asked.To)
	}
	to := server.URL + "/onvif/subscription/1?a=b&c"
	if got, err := call("s3cr3t", d.offset, pull{to: to}); got != "a <b>" || err != nil {
		t.Errorf("Pull gives %q, %v", got, err)
	}
	if asked.Path != "/onvif/subscription/1" || asked.To != to {
		t.Errorf("asked at %q, to %q", asked.Path, asked.To)
	}
	for name, err := range map[string]error{
		"the wrong password": errorOf(call("wrong", d.offset, getModel{})),
		"the wrong time":     errorOf(call("s3cr3t", 0, getModel{})),
	} {
		if !errors.Is(err, onvif.ErrNotAuthorized) {
			t.Errorf("%s gives %v", name, err)
		}
	}
	err := errorOf(call("s3cr3t", d.offset, getMissing{}))
	if !errors.Is(err, onvif.ErrSOAPFault) || !strings.Contains(err.Error(), "ter:ActionNotSupported") {
		t.Errorf("an operation not offered gives %v", err)
	}
}

func errorOf(_ string, err error) error { return err }
