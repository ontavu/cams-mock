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

package servicetest_test

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/beevik/etree"
	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/config"
	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/service/servicetest"
	"github.com/ontavu/cams-mock/internal/soap"
	"github.com/ontavu/cams-mock/internal/uuid"
	"github.com/ontavu/onvif/v2/device"
	"github.com/ontavu/onvif/v2/event"
	"github.com/ontavu/onvif/v2/media"
	onvif "github.com/ontavu/onvif/v2/utils"
)

func TestCamera(t *testing.T) {
	cam := servicetest.Camera(t)
	if cam.Name() != "lab-1" || cam.Version() != "1.2.3" || cam.UUID() != uuid.V5(config.Namespace, "lab-1") {
		t.Errorf("the camera is %q, version %q, %s", cam.Name(), cam.Version(), cam.UUID())
	}
	if got := cam.ServiceURL("a"); got != "http://127.0.0.1:8081/onvif/a" {
		t.Errorf("a service is at %s", got)
	}
	if got := cam.StreamURL("a", false); got != "rtsp://127.0.0.1:8554/lab-1/a" {
		t.Errorf("a stream is at %s", got)
	}
	if got := cam.Clock(); got.Zone != "UTC0" {
		t.Errorf("the clock is %+v", got)
	}
	if got, want := cam.VideoModes(), []camera.VideoMode{
		{Codec: camera.H264, Profile: "Main", Width: 1280, Height: 720, FPS: 25, GOP: 25},
		{Codec: camera.H264, Profile: "Main", Width: 640, Height: 360, FPS: 25, GOP: 25},
		{Codec: camera.JPEG, Width: 640, Height: 360, FPS: 10, GOP: 1},
	}; !slices.Equal(got, want) {
		t.Errorf("the modes are %v, want %v", got, want)
	}
	if got, want := cam.Users(), []camera.User{
		{Name: "admin", Password: servicetest.Password, Level: camera.LevelAdministrator},
		{Name: "operator", Password: servicetest.Password, Level: camera.LevelOperator},
		{Name: "viewer", Password: servicetest.Password, Level: camera.LevelUser},
	}; !slices.Equal(got, want) {
		t.Errorf("the users are %v, want %v", got, want)
	}
	changed := servicetest.Camera(t,
		func(spec *camera.Spec) { spec.Name = "lab-2" },
		func(spec *camera.Spec) { spec.Name += "0"; spec.Users = nil })
	if changed.Name() != "lab-20" || len(changed.Users()) != 0 {
		t.Errorf("the camera is %q, with %v", changed.Name(), changed.Users())
	}
}

type hostname struct {
	XMLName     xml.Name `xml:"tds:GetHostnameResponse"`
	Information struct {
		FromDHCP bool   `xml:"tt:FromDHCP"`
		Name     string `xml:"tt:Name"`
	} `xml:"tds:HostnameInformation"`
}

type removed struct {
	XMLName xml.Name `xml:"trt:DeleteProfileResponse"`
}

type unsubscribed struct {
	XMLName xml.Name `xml:"wsnt:UnsubscribeResponse"`
}

// asked is what the services of a test were last asked.
type asked struct{ operation, path, to, text string }

// services answer GetHostname, for all the users but only for them, DeleteProfile, for an
// operator, and Unsubscribe, and tell of a request before they answer.
func services(tell func(asked)) []soap.Service {
	operation := func(access soap.Access, reply any, err error) soap.Operation {
		return soap.Operation{Access: access, Handle: func(_ context.Context, r *soap.Request) (any, error) {
			tell(asked{r.Body.Tag, r.Path, r.To, r.Body.Text()})
			return reply, err
		}}
	}
	var name hostname
	name.Information.Name = "lab & 1"
	return []soap.Service{
		{Namespace: ns.Device, Operations: map[string]soap.Operation{
			"GetHostname": operation(soap.ReadSystem, name, nil),
			"SetHostname": operation(soap.WriteSystem, nil, soap.Invalid("ter:InvalidHostname", "want a name")),
			"GetUsers": operation(soap.PreAuth, nil, &soap.Fault{Receiver: true, Subcodes: []string{"ter:Action"}, Reason: "no",
				Detail: unsubscribed{}}),
		}},
		{Namespace: ns.Media, Operations: map[string]soap.Operation{
			"DeleteProfile": operation(soap.Actuate, removed{}, nil),
		}},
		{Namespace: ns.WSNT, Operations: map[string]soap.Operation{
			"Unsubscribe": operation(soap.ReadMedia, unsubscribed{}, nil),
		}},
	}
}

func TestPost(t *testing.T) {
	var last asked
	server := servicetest.Serve(t, servicetest.Camera(t), services(func(a asked) { last = a })...)

	reply := server.Post(t, "viewer", "/onvif/any?a=b", `<tds:GetHostname xmlns:q="urn:q">é &amp; <q:a/></tds:GetHostname>`)
	if want := (asked{operation: "GetHostname", path: "/onvif/any", text: "é & "}); last != want {
		t.Errorf("asked %+v, want %+v", last, want)
	}
	const want = `tds:GetHostnameResponse
  tds:HostnameInformation
    tt:FromDHCP "false"
    tt:Name "lab & 1"
`
	if got := reply.Tree(); got != want || reply.Status != http.StatusOK {
		t.Errorf("status %d, with\n%swant\n%s", reply.Status, got, want)
	}
	if !strings.HasPrefix(string(reply.Raw), "<?xml") || !strings.Contains(string(reply.Raw), "lab &amp; 1") {
		t.Errorf("the reply is %s", reply.Raw)
	}
	if root := reply.Body.Parent().Parent(); root.Tag != "Envelope" {
		t.Errorf("the Body is out of its envelope, in %s", root.Tag)
	}
	if role, subcodes := reply.Fault(); role != "" || subcodes != nil {
		t.Errorf("it is the fault %q, %q", role, subcodes)
	}
}

// Each user is of its level, and nobody is nobody.
func TestPostLogsIn(t *testing.T) {
	var last asked
	server := servicetest.Serve(t, servicetest.Camera(t), services(func(a asked) { last = a })...)
	for _, test := range []struct {
		user, operation string
		status          int
	}{
		{"viewer", "<tds:GetHostname/>", http.StatusOK},
		{"viewer", "<trt:DeleteProfile/>", http.StatusBadRequest},
		{"operator", "<trt:DeleteProfile/>", http.StatusOK},
		{"operator", "<tds:SetHostname/>", http.StatusBadRequest},
		{"nobody <&>", "<tds:GetHostname/>", http.StatusBadRequest},
		{"", "<tds:GetHostname/>", http.StatusUnauthorized},
		{"", "<tds:GetUsers/>", http.StatusInternalServerError},
	} {
		reply := server.Post(t, test.user, "/", test.operation)
		if reply.Status != test.status {
			t.Errorf("%s by %q gives %d, want %d: %s", test.operation, test.user, reply.Status, test.status, reply.Raw)
		}
		role, subcodes := reply.Fault()
		if refused := role == "Sender" && slices.Equal(subcodes, []string{"ter:NotAuthorized"}); refused != (test.status == http.StatusBadRequest) {
			t.Errorf("%s by %q gives %q, %q", test.operation, test.user, role, subcodes)
		}
		if test.status == http.StatusUnauthorized && (reply.Body != nil || reply.Tree() != "" || role != "" || len(reply.Raw) == 0) {
			t.Errorf("what is no SOAP is read as %+v", reply)
		}
	}
	server.Post(t, "admin", "/", "<tds:SetHostname/>")
	if last.operation != "SetHostname" {
		t.Errorf("the last that was asked is %+v", last)
	}
}

func TestClient(t *testing.T) {
	var last asked
	cam := servicetest.Camera(t)
	server := servicetest.Serve(t, cam, services(func(a asked) { last = a })...)
	ctx := t.Context()
	expect := func(operation, path, to string, err error) {
		t.Helper()
		if err != nil {
			t.Errorf("%s: %v", operation, err)
		}
		if want := (asked{operation: operation, path: path, to: to}); last != want {
			t.Errorf("asked %+v, want %+v", last, want)
		}
	}

	reply, err := device.Call_GetHostname(ctx, server.Client(t, "viewer"), device.GetHostname{})
	expect("GetHostname", "/onvif/device_service", "", err)
	if reply.HostnameInformation.Name != "lab & 1" {
		t.Errorf("the hostname is %+v", reply)
	}
	_, err = media.Call_DeleteProfile(ctx, server.Client(t, "operator"), media.DeleteProfile{})
	last.text = ""
	expect("DeleteProfile", "/onvif/media_service", "", err)

	// The camera's own address is that of the server, whatever its port.
	to := cam.ServiceURL("subscription/1")
	_, err = event.Call_Unsubscribe(ctx, server.Client(t, "viewer"), event.Unsubscribe{To: to})
	expect("Unsubscribe", "/onvif/subscription/1", to, err)
	_, err = event.Call_Subscribe(ctx, server.Client(t, "viewer"), event.Subscribe{})
	if !errors.Is(err, onvif.ErrSOAPFault) || !strings.Contains(err.Error(), "ter:ActionNotSupported") {
		t.Errorf("Subscribe, which the service has not, gives %v", err)
	}

	_, err = device.Call_GetHostname(ctx, server.Client(t, ""), device.GetHostname{})
	if !errors.Is(err, onvif.ErrNotAuthorized) || errors.Is(err, onvif.ErrSOAPFault) {
		t.Errorf("without a login, %v", err)
	}
	_, err = media.Call_DeleteProfile(ctx, server.Client(t, "viewer"), media.DeleteProfile{})
	if !errors.Is(err, onvif.ErrNotAuthorized) || !errors.Is(err, onvif.ErrSOAPFault) {
		t.Errorf("with too low a level, %v", err)
	}
}

// A login is of the time of the camera, wherever a test has moved it.
func TestClockIsTheCameras(t *testing.T) {
	cam := servicetest.Camera(t)
	server := servicetest.Serve(t, cam, services(func(asked) {})...)
	for _, offset := range []time.Duration{0, -30 * 24 * time.Hour, 5 * time.Hour} {
		if err := cam.SetClock(time.Now().Add(offset), camera.Clock{Zone: "CET-1"}); err != nil {
			t.Fatal(err)
		}
		if reply := server.Post(t, "viewer", "/", "<tds:GetHostname/>"); reply.Status != http.StatusOK {
			t.Errorf("Post, %v from the host: %s", offset, reply.Raw)
		}
		if _, err := device.Call_GetHostname(t.Context(), server.Client(t, "viewer"), device.GetHostname{}); err != nil {
			t.Errorf("Client, %v from the host: %v", offset, err)
		}
	}
}

// reply is one made by hand, of the first element in the root of a document.
func reply(t testing.TB, document string) *servicetest.Reply {
	t.Helper()
	doc := etree.NewDocument()
	doc.ReadSettings.PreserveDuplicateAttrs = true
	if err := doc.ReadFromString(document); err != nil {
		t.Fatalf("%v: %s", err, document)
	}
	return &servicetest.Reply{Body: doc.Root().ChildElements()[0]}
}

// Every mistake that there can be in a reply shows in its tree.
func TestTree(t *testing.T) {
	const x = `<x xmlns="urn:default" xmlns:tt="http://www.onvif.org/ver10/schema" xmlns:zz="http://www.onvif.org/ver10/schema"
		xmlns:trt="http://www.onvif.org/ver10/device/wsdl" xmlns:o="urn:other">`
	for name, test := range map[string]struct{ inside, want string }{
		"another prefix":                   {`<zz:A/>`, "tt:A\n"},
		"our prefix for another namespace": {`<trt:A/>`, "tds:A\n"},
		"a namespace that is not ours":     {`<o:A/>`, "{urn:other}A\n"},
		"a namespace almost ours": {`<a:A xmlns:a="http://www.onvif.org/ver10/schema/"/>`,
			`{http://www.onvif.org/ver10/schema/}A xmlns:a="http://www.onvif.org/ver10/schema/"` + "\n"},
		"the default namespace":        {`<A/>`, "{urn:default}A\n"},
		"no namespace":                 {`<A xmlns=""/>`, "{}A\n"},
		"a prefix that is bound again": {`<zz:A><zz:B xmlns:zz="urn:z"/></zz:A>`, "tt:A\n  {urn:z}B xmlns:zz=\"urn:z\"\n"},
		"a prefix that is not declared": {`<no:A no:b="c"/>`,
			"{undeclared prefix no}A {undeclared prefix no}b=\"c\"\n"},
		"depth and order": {`<tt:A><tt:C/><tt:B><tt:D/></tt:B><tt:C/></tt:A>`, "tt:A\n  tt:C\n  tt:B\n    tt:D\n  tt:C\n"},
		"attributes, sorted, each in its namespace": {
			`<tt:A z="1" xml:lang="en" b-c="2" b="2" zz:b="3" o:b="4" a=" &quot;&#10;"/>`,
			`tt:A a=" \"\n" b="2" b-c="2" tt:b="3" xml:lang="en" z="1" {urn:other}b="4"` + "\n"},
		"an attribute twice, sorted by the values": {`<tt:A b="2" b="1" b="1" zz:b="2" tt:b="1"/>`,
			`tt:A b="1" b="1" b="2" tt:b="1" tt:b="2"` + "\n"},
		"the prefixes that a text may use, and not the default": {
			`<tt:A xmlns:tns1="urn:not topics" xmlns="urn:x">tns1:a</tt:A>`, `tt:A xmlns:tns1="urn:not topics" "tns1:a"` + "\n"},
		"text as it is":          {"<tt:A> é\n\t\"</tt:A>", `tt:A " é\n\t\""` + "\n"},
		"text of white space":    {"<tt:A> </tt:A>", `tt:A " "` + "\n"},
		"text in pieces":         {"<tt:A>a<!-- b --><![CDATA[<c>]]></tt:A>", `tt:A "a<c>"` + "\n"},
		"text between elements":  {"<tt:A> <tt:B/> a<tt:B/>b </tt:A>", `tt:A "  ab "` + "\n  tt:B\n  tt:B\n"},
		"space between elements": {"<tt:A>\n <tt:B/>\t<tt:B/> </tt:A>", "tt:A\n  tt:B\n  tt:B\n"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := reply(t, x+test.inside+"</x>").Tree(); got != test.want {
				t.Errorf("the tree is\n%swant\n%s", got, test.want)
			}
		})
	}
	if got := new(servicetest.Reply).Tree(); got != "" {
		t.Errorf("the tree of nothing is %q", got)
	}
	for _, declaration := range ns.Declarations() {
		prefix := strings.TrimPrefix(declaration.Name.Local, "xmlns:")
		if got := reply(t, `<x xmlns:zz="`+declaration.Value+`"><zz:A/></x>`).Tree(); got != prefix+":A\n" {
			t.Errorf("an element of %s is %q", declaration.Value, got)
		}
	}
}

func TestFault(t *testing.T) {
	const envelope = `<a:Body xmlns:a="http://www.w3.org/2003/05/soap-envelope" xmlns:b="http://www.onvif.org/ver10/error" xmlns:s="urn:s">`
	code := func(value, inside string) string {
		return "<a:Value>" + value + "</a:Value>" + inside
	}
	sub := func(inside string) string { return "<a:Subcode>" + inside + "</a:Subcode>" }
	fault := func(inside string) string {
		return "<a:Fault><a:Code>" + inside + "</a:Code><a:Reason/></a:Fault>"
	}
	for name, test := range map[string]struct {
		body     string
		role     string
		subcodes []string
	}{
		"none":            {"<b:Fault><a:Code>" + code("a:Sender", "") + "</a:Code></b:Fault>", "", nil},
		"a role alone":    {fault(code("a:Receiver", "")), "Receiver", nil},
		"two subcodes":    {fault(code("a:Sender", sub(code("b:InvalidArgVal", sub(code("b:NoProfile", "")))))), "Sender", []string{"ter:InvalidArgVal", "ter:NoProfile"}},
		"another version": {fault(code("a:VersionMismatch", "")), "VersionMismatch", nil},
		"codes of the wrong namespaces": {fault(code("s:Sender", sub(code("s:NoProfile", sub(code("ter:NoProfile", sub(code("NoProfile", "")))))))),
			"{urn:s}Sender", []string{"{urn:s}NoProfile", "{undeclared prefix ter}NoProfile", "{}NoProfile"}},
		"a code without a Value":  {fault(sub("")), "{}", []string{"{}"}},
		"a Fault without a Code":  {"<a:Fault/>", "{}", nil},
		"a Value of no namespace": {fault("<Value>a:Sender</Value>"), "{}", nil},
	} {
		t.Run(name, func(t *testing.T) {
			role, subcodes := reply(t, envelope+test.body+"</a:Body>").Fault()
			if role != test.role || !slices.Equal(subcodes, test.subcodes) {
				t.Errorf("the fault is %q, %q, want %q, %q", role, subcodes, test.role, test.subcodes)
			}
		})
	}
	if role, subcodes := new(servicetest.Reply).Fault(); role != "" || subcodes != nil {
		t.Errorf("the fault of nothing is %q, %q", role, subcodes)
	}
}

func TestFaultOnTheWire(t *testing.T) {
	server := servicetest.Serve(t, servicetest.Camera(t), services(func(asked) {})...)
	reply := server.Post(t, "admin", "/", "<tds:SetHostname/>")
	if role, subcodes := reply.Fault(); reply.Status != http.StatusBadRequest || role != "Sender" ||
		!slices.Equal(subcodes, []string{"ter:InvalidArgVal", "ter:InvalidHostname"}) {
		t.Errorf("the fault is %d, %q, %q", reply.Status, role, subcodes)
	}
	const want = `s:Fault
  s:Code
    s:Value "s:Receiver"
    s:Subcode
      s:Value "ter:Action"
  s:Reason
    s:Text xml:lang="en" "no"
  s:Detail
    wsnt:UnsubscribeResponse
`
	if got := server.Post(t, "", "/", "<tds:GetUsers/>").Tree(); got != want {
		t.Errorf("the tree is\n%swant\n%s", got, want)
	}
}

// A reply may have a Header before its Body, which is read as it is told in Tree.
func TestHeader(t *testing.T) {
	const action = "http://docs.oasis-open.org/wsn/bw-2/SubscriptionManager/UnsubscribeResponse"
	unsubscribe := func(reply string) soap.Operation {
		return soap.Operation{Access: soap.PreAuth, ReplyAction: reply, Handle: func(context.Context, *soap.Request) (any, error) {
			return unsubscribed{}, nil
		}}
	}
	server := servicetest.Serve(t, servicetest.Camera(t),
		soap.Service{Namespace: ns.WSNT, Operations: map[string]soap.Operation{"Unsubscribe": unsubscribe(action)}},
		soap.Service{Namespace: ns.Event, Operations: map[string]soap.Operation{"Unsubscribe": unsubscribe("")}})
	for operation, want := range map[string]string{
		"<wsnt:Unsubscribe/>": "s:Header\n  wsa:Action \"" + action + "\"\n",
		"<tev:Unsubscribe/>":  "",
	} {
		reply := server.Post(t, "", "/", operation)
		if got := reply.Tree(); got != "wsnt:UnsubscribeResponse\n" {
			t.Errorf("%s: the tree is %q", operation, got)
		}
		if got := (&servicetest.Reply{Body: reply.Body.FindElement("../../Header")}).Tree(); got != want {
			t.Errorf("%s: the tree of the Header is %q, want %q", operation, got, want)
		}
	}
}

// An attribute that is there twice is no XML, which the reader of Go lets through: it
// has to show.
func TestPostShowsAnAttributeTwice(t *testing.T) {
	type twice struct {
		XMLName xml.Name `xml:"trt:DeleteProfileResponse"`
		A       string   `xml:"a,attr"`
		More    xml.Attr `xml:",any,attr"`
	}
	t.Setenv("SERVICETEST_DIR", "") // not among those to be checked with a schema
	server := servicetest.Serve(t, servicetest.Camera(t), soap.Service{Namespace: ns.Media, Operations: map[string]soap.Operation{
		"DeleteProfile": {Access: soap.PreAuth, Handle: func(context.Context, *soap.Request) (any, error) {
			return twice{A: "1", More: xml.Attr{Name: xml.Name{Local: "a"}, Value: "2"}}, nil
		}},
	}})
	if got, want := server.Post(t, "", "/", "<trt:DeleteProfile/>").Tree(), `trt:DeleteProfileResponse a="1" a="2"`+"\n"; got != want {
		t.Errorf("the tree is %q, want %q", got, want)
	}
}

// failing is a test that fails without the one that it is in.
type failing struct {
	testing.TB
	said string
}

func (f *failing) Fatalf(format string, args ...any) {
	f.said = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

// A reply that is no SOAP message of one element fails the test there and then.
func TestPostRefusesABadReply(t *testing.T) {
	t.Setenv("SERVICETEST_DIR", "") // not among those to be checked with a schema
	type two struct {
		XMLName xml.Name `xml:"tds:GetHostnameResponse"`
	}
	for name, content := range map[string]any{
		"two elements":   []two{{}, {}},
		"a wrong name":   struct{ XMLName xml.Name }{xml.Name{Local: "tds:Get Hostname"}},
		"no end of name": struct{ XMLName xml.Name }{xml.Name{Local: "tds:Get<"}},
	} {
		t.Run(name, func(t *testing.T) {
			server := servicetest.Serve(t, servicetest.Camera(t), soap.Service{Namespace: ns.Device, Operations: map[string]soap.Operation{
				"GetHostname": {Access: soap.PreAuth, Handle: func(context.Context, *soap.Request) (any, error) { return content, nil }},
			}})
			f := &failing{TB: t}
			done := make(chan struct{})
			go func() {
				defer close(done)
				server.Post(f, "", "/", "<tds:GetHostname/>")
			}()
			<-done
			if !strings.Contains(f.said, "GetHostname") {
				t.Errorf("the test fails with %q, want the reply", f.said)
			}
		})
	}
}

// The replies are there to be checked with a tool of outside, none in the place of
// another, be it of another run.
func TestPostKeepsTheReplies(t *testing.T) {
	server := servicetest.Serve(t, servicetest.Camera(t), services(func(asked) {})...)
	directory := t.TempDir()
	t.Setenv("SERVICETEST_DIR", directory)
	want := map[string]string{}
	t.Run("of a/test", func(t *testing.T) {
		for i, operation := range []string{"<tds:GetHostname/>", "<tds:SetHostname/>", "<tds:GetHostname/>"} {
			reply := server.Post(t, "admin", "/", operation)
			want[fmt.Sprintf("TestPostKeepsTheReplies_of_a_test-%d.xml", i+1)] = string(reply.Raw)
		}
		want["TestPostKeepsTheReplies_of_a_test-1.txt"] = string(server.Post(t, "", "/", "<tds:GetHostname/>").Raw)
	})
	want["TestPostKeepsTheReplies-1.xml"] = string(server.Post(t, "admin", "/", "<tds:GetHostname/>").Raw)

	got := map[string]string{}
	files, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		text, err := os.ReadFile(filepath.Join(directory, file.Name()))
		if err != nil {
			t.Fatal(err)
		}
		got[file.Name()] = string(text)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the files are %q, want %q", got, want)
	}
}
