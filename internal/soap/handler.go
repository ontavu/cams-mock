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

package soap

import (
	"context"
	"crypto/rand"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/beevik/etree"
	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/cams-mock/internal/ns"
)

const (
	maxBody = 256 << 10 // bytes

	contentType = "application/soap+xml; charset=utf-8"

	// onvifNamespaces is how the namespaces of ONVIF start.
	onvifNamespaces = "http://www.onvif.org/"

	// faultAction is the wsa:Action of every fault, ONVIF Core section 9.9.
	faultAction = "http://www.w3.org/2005/08/addressing/soap/fault"
)

// Request is what an operation is asked.
type Request struct {
	// Body is the operation's own element. It is still in its document, where the
	// prefixes that its text may hold are bound.
	Body *etree.Element

	Path string // of the URL
	To   string // wsa:To, empty without one
}

// Operation is one operation of a service. NewHandler panics on one without an
// Access or a Handle.
type Operation struct {
	// Access is who may ask for it.
	Access Access

	// Handle gives the reply: a struct that names its element, and those inside,
	// with the prefixes of ns, as in `xml:"trt:Profiles"`. An error that is not, or
	// does not wrap, a *Fault is a failure of the camera: it goes to the log, and the
	// client is told of a failure and no more.
	Handle func(context.Context, *Request) (any, error)

	// ReplyAction is the wsa:Action of the reply, for the operations that have one,
	// ONVIF Core section 9.
	ReplyAction string
}

// Service is the operations of a namespace, by their name.
type Service struct {
	Namespace  string
	Operations map[string]Operation
}

// Device is what is needed of a camera.
type Device interface {
	// Account is a user of the camera, by name.
	Account(name string) (password string, level Level, ok bool)

	// At is what the camera's clock shows when the host's shows t.
	At(t time.Time) time.Time

	// Down is whether the camera is restarting, and answers nobody.
	Down() bool
}

// NewHandler answers the requests of a camera, on any path. With noAuth, which
// has to be asked for by name, no credential is looked at, and everybody may do
// everything.
//
// It panics, as http.ServeMux does for a pattern given twice, when two operations
// have the same namespace and name, be it in two services, when one has no Handle,
// and when the Access of one is none of the constants, as when it is left out: these
// are mistakes of the program, and not of its input.
func NewHandler(d Device, noAuth bool, services ...Service) http.Handler {
	return newHandler(d, noAuth, time.Now, rand.Text, services...)
}

// newHandler is given the clock of the host, and what draws a secret.
func newHandler(d Device, noAuth bool, now func() time.Time, draw func() string, services ...Service) http.Handler {
	h := &handler{
		device: d, noAuth: noAuth, operations: map[xml.Name]Operation{},
		now: now, key: []byte(draw()), decoy: draw(),
	}
	for _, service := range services {
		for local, operation := range service.Operations {
			name := xml.Name{Space: service.Namespace, Local: local}
			if problem := h.problem(name, operation); problem != "" {
				panic(fmt.Sprintf("soap: the operation %s in %s %s", name.Local, name.Space, problem))
			}
			h.operations[name] = operation
		}
	}
	return h
}

// problem says why an operation cannot be added to those there are, and "" when it
// can.
func (h *handler) problem(name xml.Name, o Operation) string {
	_, twice := h.operations[name]
	switch {
	case twice:
		return "is there twice"
	case o.Handle == nil:
		return "has no Handle"
	case !o.Access.known():
		return "has no Access of ONVIF Core section 5.12.2.3"
	default:
		return ""
	}
}

// handler has all its state to itself: the cameras of a process share nothing.
type handler struct {
	device     Device
	noAuth     bool
	operations map[xml.Name]Operation
	now        func() time.Time
	key        []byte // of the nonces of HTTP Digest
	decoy      string // stands for the password of an unknown user
	used       usedTokens
}

// exchange is a request being answered, and what the answer needs of it.
type exchange struct {
	w         http.ResponseWriter
	r         *http.Request
	operation string    // for the log
	header    addressed // of the reply
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	data, status, problem := h.receive(w, r)
	if status != http.StatusOK {
		utils.Logger.Debug().Int("status", status).Str("reason", problem).Msg("request refused")
		http.Error(w, problem, status)
		return
	}
	x := &exchange{w: w, r: r}
	defer func() {
		if v := recover(); v != nil {
			x.panicked(v)
		}
	}()
	content, err := h.serve(x, data)
	if err != nil {
		x.fail(err)
		return
	}
	if err := x.send(http.StatusOK, content); err != nil {
		x.fail(err)
	}
}

// receive reads what is posted. Until there is a message, what is wrong is said by
// HTTP alone, ONVIF Core section 5.11.2.4.
func (h *handler) receive(w http.ResponseWriter, r *http.Request) (data []byte, status int, problem string) {
	if h.device.Down() {
		return nil, http.StatusServiceUnavailable, "the camera is restarting"
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		return nil, http.StatusMethodNotAllowed, "want POST"
	}
	media, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
	media = strings.TrimSpace(media)
	if !strings.EqualFold(media, "application/soap+xml") && !strings.EqualFold(media, "text/xml") {
		return nil, http.StatusUnsupportedMediaType, "want application/soap+xml"
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		return nil, http.StatusRequestEntityTooLarge, fmt.Sprintf("want at most %d bytes", maxBody)
	case err != nil:
		return nil, http.StatusBadRequest, "the request does not come to its end"
	case len(data) == 0 && (h.noAuth || r.Header.Get("Authorization") != ""):
		return nil, http.StatusBadRequest, "there is no message"
	}
	return data, http.StatusOK, ""
}

// serve gives the content of the reply. An operation that is not offered is said
// to be so to anybody: it has no access class.
func (h *handler) serve(x *exchange, data []byte) (any, error) {
	if len(data) == 0 {
		// libcurl, set for HTTP Digest, asks for the challenge that way before it posts
		// a thing.
		return nil, fmt.Errorf("no message: %w", h.challenge(false))
	}
	m, err := readMessage(data)
	x.header.RelatesTo = m.id
	if err != nil {
		return nil, err
	}
	name := nameOf(m.body)
	x.operation = cut(name.Local)
	operation, ok := h.operations[name]
	switch {
	case ok:
	case strings.HasPrefix(name.Space, onvifNamespaces), name.Space == ns.WSNT:
		return nil, NotSupported(x.operation)
	default:
		return nil, generic(false, "ter:UnknownAction", "Unknown Action", x.operation)
	}
	x.header.Action = operation.ReplyAction
	if err := h.authorize(x.r, m.security, operation.Access); err != nil {
		return nil, err
	}
	return operation.Handle(x.r.Context(), &Request{Body: m.body, Path: x.r.URL.Path, To: m.to})
}

// send writes a reply, or gives an error and has sent nothing.
func (x *exchange) send(status int, content any) error {
	document, err := writeMessage(x.header, content)
	if err != nil {
		return err
	}
	x.w.Header().Set("Content-Type", contentType)
	x.w.Header().Set("Content-Length", strconv.Itoa(len(document)))
	x.w.WriteHeader(status)
	if _, err := x.w.Write(document); err != nil {
		// Too late to say so to a client that is gone.
		utils.Logger.Debug().Str("operation", x.operation).Err(err).Msg("reply not sent")
	}
	return nil
}

// fail answers with what err wraps, a fault or a challenge, or else with a fault
// that says nothing of what went wrong, which is for the log.
func (x *exchange) fail(err error) {
	var fault *Fault
	var login challenge
	switch {
	case errors.As(err, &login):
		utils.Logger.Debug().Str("operation", x.operation).Err(err).Msg("request refused")
		x.w.Header().Set("WWW-Authenticate", string(login))
		http.Error(x.w, "Unauthorized", http.StatusUnauthorized)
		return
	case errors.As(err, &fault):
		utils.Logger.Debug().Str("operation", x.operation).Err(err).Msg("request refused")
	case x.r.Context().Err() != nil:
		utils.Logger.Debug().Str("operation", x.operation).Err(err).Msg("the client is gone")
		fault = failure()
	default:
		utils.Logger.Error().Str("operation", x.operation).Err(err).Msg("operation failed")
		fault = failure()
	}
	if err := x.sendFault(fault); err != nil {
		utils.Logger.Error().Str("operation", x.operation).Err(err).Msg("fault not sent")
		x.sendFailure()
	}
}

// panicked answers after a panic. The log has not what the panic was given, in
// which there may be a part of the request, but for an error of the Go runtime.
func (x *exchange) panicked(v any) {
	text := fmt.Sprintf("%T", v)
	if err, ok := v.(runtime.Error); ok {
		text = err.Error()
	}
	utils.Logger.Error().Str("operation", x.operation).Str("panic", text).Bytes("stack", debug.Stack()).
		Msg("operation panicked")
	x.sendFailure()
}

func (x *exchange) sendFault(f *Fault) error {
	content, err := f.wire()
	if err != nil {
		return err
	}
	if x.header.Action != "" {
		x.header.Action = faultAction
	}
	return x.send(f.status(), content)
}

// sendFailure sends the fault that says nothing.
func (x *exchange) sendFailure() {
	if err := x.sendFault(failure()); err != nil {
		utils.Logger.Error().Str("operation", x.operation).Err(err).Msg("fault not sent")
	}
}

// failure is the fault of what went wrong on our side.
func failure() *Fault {
	return &Fault{Receiver: true, Subcodes: []string{"ter:Action"}, Reason: "Action Failed"}
}
