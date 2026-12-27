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

// Package servicetest calls the services of a camera the way clients do, for the tests
// of the packages beside it:
//
//	cam := servicetest.Camera(t)
//	server := servicetest.Serve(t, cam, media.New(cam, streams, check))
//	reply := server.Post(t, "viewer", "/onvif/media_service",
//		`<trt:GetProfile><trt:ProfileToken>none</trt:ProfileToken></trt:GetProfile>`)
//	role, subcodes := reply.Fault()
//
// All is in memory, with no port. In a bubble of testing/synctest it works as out of one,
// and an operation that waits, as PullMessages, does it by the clock of the bubble.
//
// Only tests import it, which ci/check.sh checks. As it needs the package device, the
// tests of that one are in the package device_test.
//
// A function that is given a t fails the test when it cannot do what it is for, and has
// to be called from the goroutine of the test. The calls of a Client may be in another,
// as one that waits while the test goes on.
package servicetest

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/beevik/etree"
	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/service/device"
	"github.com/ontavu/cams-mock/internal/soap"
	"github.com/ontavu/onvif/v2/networking"
)

// Password is that of every user of Camera, and the one that Post and Client log in
// with, whoever the user is.
const Password = "Pa55word-of-the-tests"

const soapType = "application/soap+xml"

// Camera makes a camera whose every value is known: lab-1, on the host 127.0.0.1 with
// the ports 8081 and 8554, the UUID that cams-mock gives that name, version 1.2.3, in
// UTC; with the video modes of a built-in clip, but for H.265, and no sound; and with
// three users, admin, operator and viewer, who are Administrator, Operator and User.
//
// Each change is made to the Spec, in their order, before the camera is.
//
// A camera whose Run is called in a bubble of testing/synctest has to be made in that
// bubble: what wakes its Run is otherwise of outside, the clock of the bubble never moves,
// and the test hangs without a word.
func Camera(t testing.TB, change ...func(*camera.Spec)) *camera.Camera {
	t.Helper()
	spec := camera.Spec{
		Name: "lab-1", Host: "127.0.0.1", HTTPPort: 8081, RTSPPort: 8554,
		UUID: "f81ada53-def8-5b53-9543-7d39c333e5eb",
		Modes: []camera.VideoMode{
			{Codec: camera.H264, Profile: "Main", Width: 1280, Height: 720, FPS: 25, GOP: 25},
			{Codec: camera.H264, Profile: "Main", Width: 640, Height: 360, FPS: 25, GOP: 25},
			{Codec: camera.JPEG, Width: 640, Height: 360, FPS: 10, GOP: 1},
		},
		Users: []camera.User{
			{Name: "admin", Password: Password, Level: camera.LevelAdministrator},
			{Name: "operator", Password: Password, Level: camera.LevelOperator},
			{Name: "viewer", Password: Password, Level: camera.LevelUser},
		},
		Zone:    time.UTC,
		Version: "1.2.3",
	}
	for _, f := range change {
		f(&spec)
	}
	cam, err := camera.New(spec)
	if err != nil {
		t.Fatalf("make the camera: %v", err)
	}
	return cam
}

// Server serves a camera.
type Server struct {
	URL string // http://camera.invalid, with no path: Post and Client alone can reach it

	cam    *camera.Camera
	client *http.Client
}

// Serve answers for a camera, with these services and its logins, until the test ends, as
// Listen does.
func Serve(t testing.TB, cam *camera.Camera, services ...soap.Service) *Server {
	t.Helper()
	client := Listen(t, soap.NewHandler(device.Guard(cam), false, services...))
	return &Server{URL: "http://" + address{}.String(), cam: cam, client: client}
}

// Listen is a server in memory until the test ends, and gives the client that reaches it,
// whatever the address: for what a camera calls, as the consumer of its notifications.
//
// The Cleanup that ends it cuts the connections, and the context of a request that still
// waits is then done. So a call that a test waits for in a Cleanup of its own is let go
// only once that of Listen, or of Serve, has run: register yours before you call Listen,
// for the last one registered runs first.
//
// A server is for the bubble of testing/synctest that it is made in, or for outside of
// any. To call it from elsewhere, as when Serve is before synctest.Test and Post inside, is
// a fatal error of the Go runtime, which ends the tests of the whole package: "receive on
// synctest channel from outside bubble", or the like.
func Listen(t testing.TB, handler http.Handler) *http.Client {
	t.Helper()
	// Not that of the test, which is over before a Cleanup that still asks.
	ctx, cancel := context.WithCancel(context.Background())
	network := newListener()
	server := &httptest.Server{Listener: network, Config: &http.Server{
		Handler:     handler,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}}
	server.Start()
	t.Cleanup(func() {
		// server.Close waits for the requests that are being answered: PullMessages may take
		// a minute, which nobody waits for any more. They are told, for a handler that has
		// not read its request does not see that its connection is closed; then no other may
		// come in, or it would be waited for.
		cancel()
		if err := network.Close(); err != nil {
			t.Errorf("close the listener: %v", err)
		}
		server.CloseClientConnections()
		server.Close()
	})
	client := server.Client()
	client.Transport.(*http.Transport).DialContext = network.dial
	return client
}

// Client is the client of onvif/v2 for its Call_… functions on the device, media and
// event services, at the paths device_service, media_service and event_service. It logs
// in as user, with Password, or not at all for "".
//
// Whatever the host and the port of an address, it is the server that it calls: what
// the camera says of itself can be used as it is, as the address of a subscription.
//
// It goes by the camera's clock as it is now: once a test has set that clock, it needs
// another Client.
func (s *Server) Client(t testing.TB, user string) *networking.Client {
	t.Helper()
	client, err := networking.NewClient(networking.ClientInfo{Xaddr: strings.TrimPrefix(s.URL, "http://")}, s.client)
	if err != nil {
		t.Fatalf("make the client: %v", err)
	}
	for _, service := range []string{"device", "media", "event"} {
		client.AddEndpoint(service, s.cam.ServiceURL(service+"_service"))
	}
	client.SetAuth(networking.ClientAuth{Username: user, Password: Password})
	now := time.Now()
	client.SetClockOffset(s.cam.At(now).Sub(now))
	return client
}

// message is a request. Its prefixes are those of ns.
type message struct {
	XMLName    xml.Name   `xml:"s:Envelope"`
	Namespaces []xml.Attr `xml:",any,attr"`
	Token      *token     `xml:"s:Header>wsse:Security>wsse:UsernameToken"`
	Body       struct {
		Operation string `xml:",innerxml"`
	} `xml:"s:Body"`
}

// token is a login, WS-Security UsernameToken Profile 1.0 section 3.1.
type token struct {
	Username string `xml:"wsse:Username"`
	Password struct {
		Type   string `xml:"Type,attr"`
		Digest string `xml:",chardata"`
	} `xml:"wsse:Password"`
	Nonce   string `xml:"wsse:Nonce"`
	Created string `xml:"wsu:Created"`
}

func newToken(user string, now time.Time) *token {
	nonce := []byte(rand.Text())
	k := &token{Username: user, Nonce: base64.StdEncoding.EncodeToString(nonce), Created: now.UTC().Format(time.RFC3339Nano)}
	sum := sha1.Sum(slices.Concat(nonce, []byte(k.Created+Password)))
	k.Password.Type = "http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-username-token-profile-1.0#PasswordDigest"
	k.Password.Digest = base64.StdEncoding.EncodeToString(sum[:])
	return k
}

// Post sends one request, and gives what comes back, be it a fault or an error of HTTP.
//
// It logs in as user, with Password at the time of the camera's clock, or not at all for
// "". A user that the camera has not, or has with another password, is one like another:
// the camera refuses it. The path is that of the URL, as "/onvif/media_service", and may
// have a query. The operation is the one element of the Body, in XML, where the prefixes
// of ns are declared, and no other: "<tds:GetHostname/>". A Cleanup may call it too.
//
// A reply that says to be SOAP, and is not one envelope with one element in its Body,
// fails the test.
//
// When SERVICETEST_DIR is set, to an absolute path, the reply is written there too, for a
// tool that knows the schemas: the n-th of a test is in <test>-<n>.xml, or .txt when it is
// not SOAP. A file that is there stays as it is, and the number is the next.
func (s *Server) Post(t testing.TB, user, path, operation string) *Reply {
	t.Helper()
	m := message{Namespaces: ns.Declarations()}
	m.Body.Operation = operation
	if user != "" {
		m.Token = newToken(user, s.cam.At(time.Now()))
	}
	text, err := xml.Marshal(m)
	if err != nil {
		t.Fatalf("write %s: %v", operation, err)
	}
	// In a Cleanup, the context of the test is over.
	ctx := context.WithoutCancel(t.Context())
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL+path, bytes.NewReader(text))
	if err != nil {
		t.Fatalf("post to %s: %v", path, err)
	}
	request.Header.Set("Content-Type", soapType+"; charset=utf-8")
	response, err := s.client.Do(request)
	if err != nil {
		t.Fatalf("post %s: %v", operation, err)
	}
	defer func() {
		if err := response.Body.Close(); err != nil {
			t.Errorf("post %s: %v", operation, err)
		}
	}()
	reply := &Reply{Status: response.StatusCode}
	if reply.Raw, err = io.ReadAll(response.Body); err != nil {
		t.Fatalf("read the reply to %s: %v", operation, err)
	}
	if !strings.HasPrefix(response.Header.Get("Content-Type"), soapType) {
		keep(t, reply.Raw, ".txt")
		return reply
	}
	keep(t, reply.Raw, ".xml")
	if reply.Body, err = readBody(reply.Raw); err != nil {
		t.Fatalf("the reply to %s: %v: %s", operation, err, reply.Raw)
	}
	return reply
}

// keep writes a reply in the directory of SERVICETEST_DIR, if there is one.
func keep(t testing.TB, raw []byte, extension string) {
	t.Helper()
	directory := os.Getenv("SERVICETEST_DIR")
	if directory == "" {
		return
	}
	name := strings.ReplaceAll(t.Name(), "/", "_") // of a subtest
	for n := 1; ; n++ {
		path := filepath.Join(directory, fmt.Sprintf("%s-%d%s", name, n, extension))
		// Two packages may have a test of the same name, and run at once.
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			t.Fatalf("keep the reply: %v", err)
		}
		_, err = file.Write(raw)
		if err := errors.Join(err, file.Close()); err != nil {
			t.Fatalf("keep the reply: %v", err)
		}
		return
	}
}

// readBody gives the one element of the Body of an envelope.
func readBody(document []byte) (*etree.Element, error) {
	doc := etree.NewDocument()
	doc.ReadSettings.ValidateInput = true
	doc.ReadSettings.PreserveDuplicateAttrs = true // for Tree to show them
	if err := doc.ReadFromBytes(document); err != nil {
		return nil, err
	}
	envelope := doc.Root()
	parts := envelope.ChildElements()
	if len(parts) > 0 && nameOf(parts[0]) == "s:Header" {
		parts = parts[1:]
	}
	if nameOf(envelope) != "s:Envelope" || len(parts) != 1 || nameOf(parts[0]) != "s:Body" {
		return nil, errors.New("want an Envelope of SOAP 1.2, with a Header or not, then a Body")
	}
	inside := parts[0].ChildElements()
	if len(inside) != 1 {
		return nil, fmt.Errorf("want one element in the Body, not %d", len(inside))
	}
	return inside[0], nil
}

// Reply is an answer. A test may make one itself, with a Body alone, to use its methods
// on an element that came another way.
type Reply struct {
	Status int    // of HTTP
	Raw    []byte // as it came

	// Body is the one element of s:Body. It is in its document, where Body.Parent().Parent()
	// is the envelope. It is nil when the reply is not SOAP: that of a login that is asked
	// for, with status 401, is a text.
	Body *etree.Element
}

// Tree is Body as a text for a test to compare whole: a line for each element, two
// spaces further in for each it is inside, with its name, its attributes sorted by their
// name, then by their value, then its text.
//
//	trt:GetProfileResponse
//	  trt:Profile fixed="true" token="main"
//	    tt:Name "main"
//
// Every line ends, the last one too. Without a Body there is none. The tree of the
// Header, which has the wsa:Action, is that of a Reply made with it:
//
//	(&servicetest.Reply{Body: reply.Body.FindElement("../../Header")}).Tree()
//
// A name has the prefix that ns gives its namespace, whatever the one on the wire. A
// name in another namespace, or in none, has it in full, as {urn:x}Name and {}Name; an
// attribute without a prefix is in none by rule, and is written bare. A prefix that is
// not declared is said to be so.
//
// The values are quoted as Go does, with what is in them as it came, white space
// included. The text of an element is all that it has outside the elements in it, be it in
// pieces; white space alone between elements is no text. Comments are left out.
//
// The declarations of prefixes are attributes too, as xmlns:tns1="…", of the element
// that they are on, but not that of the default namespace, which the names show already.
// A prefix in a text or in a value is only a part of it: when it is declared above Body, as
// on the envelope, or nowhere, nothing shows what it stands for.
func (r *Reply) Tree() string {
	var b strings.Builder
	if r.Body != nil {
		writeTree(&b, r.Body, "")
	}
	return b.String()
}

func writeTree(b *strings.Builder, e *etree.Element, indent string) {
	b.WriteString(indent + nameOf(e))
	var attributes [][]string // each a name and a value
	for _, a := range e.Attr {
		if a.Space == "" && a.Key == "xmlns" {
			continue
		}
		name := a.Key
		if a.Space != "" {
			name = spell(e, a.Space, a.Key)
		}
		attributes = append(attributes, []string{name, a.Value})
	}
	slices.SortFunc(attributes, slices.Compare)
	for _, a := range attributes {
		fmt.Fprintf(b, " %s=%q", a[0], a[1])
	}
	children := e.ChildElements()
	if text := textOf(e); text != "" && (len(children) == 0 || strings.Trim(text, " \t\r\n") != "") {
		fmt.Fprintf(b, " %q", text)
	}
	b.WriteString("\n")
	for _, child := range children {
		writeTree(b, child, indent+"  ")
	}
}

// Fault reads Body as a SOAP fault, SOAP 1.2 part 1 section 5.4: its role, "Sender" or
// "Receiver", and its subcodes, from the general to the particular, as
// "ter:InvalidArgVal", "ter:NoProfile". The prefixes are those of ns for the namespaces
// that the codes are in, and what is wrong with a code is written as Tree does.
//
// The role is "" when Body is no fault, and so it is without a Body: look at Status too.
func (r *Reply) Fault() (role string, subcodes []string) {
	if r.Body == nil || nameOf(r.Body) != "s:Fault" {
		return "", nil
	}
	code := child(r.Body, "s:Code")
	role = strings.TrimPrefix(valueOf(code), "s:")
	for code = child(code, "s:Subcode"); code != nil; code = child(code, "s:Subcode") {
		subcodes = append(subcodes, valueOf(code))
	}
	return role, subcodes
}

// valueOf is the s:Value of a code, which is a qualified name.
func valueOf(code *etree.Element) string {
	value := child(code, "s:Value")
	prefix, local, prefixed := strings.Cut(textOf(value), ":")
	if !prefixed {
		prefix, local = "", prefix
	}
	return spell(value, prefix, local)
}

// child is the first child of that name, as nameOf gives it; nil for none.
func child(e *etree.Element, name string) *etree.Element {
	if e == nil {
		return nil
	}
	for _, c := range e.ChildElements() {
		if nameOf(c) == name {
			return c
		}
	}
	return nil
}

// textOf is all the text of e outside the elements in it: etree's own Text stops at the
// first of them.
func textOf(e *etree.Element) string {
	if e == nil {
		return ""
	}
	var b strings.Builder
	for _, token := range e.Child {
		if text, ok := token.(*etree.CharData); ok {
			b.WriteString(text.Data)
		}
	}
	return b.String()
}

func nameOf(e *etree.Element) string { return spell(e, e.Space, e.Tag) }

// spell writes a name that is in e, as Tree has it.
func spell(e *etree.Element, prefix, local string) string {
	switch prefix {
	case "xml", "xmlns": // which need no declaration, Namespaces in XML section 3
		return prefix + ":" + local
	}
	namespace := namespaceOf(e, prefix)
	if namespace == "" && prefix != "" {
		return "{undeclared prefix " + prefix + "}" + local
	}
	for _, declaration := range ns.Declarations() {
		if declaration.Value == namespace {
			return strings.TrimPrefix(declaration.Name.Local, "xmlns:") + ":" + local
		}
	}
	return "{" + namespace + "}" + local
}

// namespaceOf is what a prefix stands for in e, or the default namespace for "".
func namespaceOf(e *etree.Element, prefix string) string {
	for ; e != nil; e = e.Parent() {
		for _, a := range e.Attr {
			if a.Space == "xmlns" && a.Key == prefix || prefix == "" && a.Space == "" && a.Key == "xmlns" {
				return a.Value
			}
		}
	}
	return ""
}
