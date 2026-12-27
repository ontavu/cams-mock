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
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/beevik/etree"
	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/cams-mock/internal/ns"
)

// MaxBody is the most that a request may be, in bytes.
const MaxBody = 256 << 10

const (
	contentType = "application/soap+xml; charset=utf-8"

	// onvifNamespaces is how the namespaces of ONVIF start.
	onvifNamespaces = "http://www.onvif.org/"

	// faultAction is the wsa:Action of every fault, ONVIF Core section 9.9.
	faultAction = "http://www.w3.org/2005/08/addressing/soap/fault"
)

// tooMany is what a client is told whose large body has no place.
const tooMany = "too many large requests at once"

// Request is what an operation is asked. To, and a text of Body, may have 250 KB each, or
// be a small part of a text that long, which is kept with it: what is to last is bounded
// first, then cloned.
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
	// client is told of a failure and no more. The reply may be in a Then.
	Handle func(context.Context, *Request) (any, error)

	// Waits is for an operation that may wait for long, as PullMessages. Few requests of
	// a process are handled at once, see Limits, and one that waits would keep the others
	// out: its Handle is called without a place among them. In return it lets go of the
	// request before it waits: by then it has read all that it needs, bounded then cloned
	// the strings that it keeps, and nothing that it uses later, a closure included, leads
	// to the Request, to its Body or to an element of it. Go then frees the megabytes that
	// they may take, for nothing else here keeps them. Its reply is made without a place
	// too, so nothing here bounds how many are made at once.
	Waits bool

	// ReplyAction is the wsa:Action of the reply, for the operations that have one,
	// ONVIF Core section 9.
	ReplyAction string
}

// Then is what a Handle may return, by value, in place of a reply: Do is called once
// Reply is sent. It is for what has to come after the answer, as a reboot, ONVIF Core
// section 8.3.13.
type Then struct {
	Reply any // as a Handle returns it

	// Do is called in the goroutine of the request once Reply was written and flushed, and
	// also when that failed: a client that left has asked for it all the same. It is not
	// called when a fault is sent instead: Reply cannot be written as XML, or Handle gives
	// an error beside it. A nil is a mistake of the program: a failure, and nothing done.
	//
	// The reply is then given to the system, and not read by the client: a Do that breaks
	// connections may lose it. And the request is not over: a Do that waits for the requests
	// of the server to end, as http.Server.Shutdown does, waits for itself. A client that
	// does not read its reply holds Do back by as long as its writing may take, up to the
	// writeTimeout of 10 s.
	//
	// It does not use the context of Handle, which ends when the client leaves, as many do
	// once they have their reply. It may last: the request has no place of Limits any more.
	// A panic in it goes to the log.
	Do func()
}

// Service is the operations of a namespace, by their name, and where they are.
type Service struct {
	Namespace  string
	Operations map[string]Operation

	// Paths are those of the URLs that the service is at, compared as they are. The first is
	// the one that a client is told when it asks elsewhere. One that ends with a slash is for
	// all that is below it. A Service without any is on every path.
	Paths []string
}

// at tells whether the service is on a path.
func (s Service) at(path string) bool {
	return len(s.Paths) == 0 || slices.ContainsFunc(s.Paths, func(p string) bool {
		return path == p || strings.HasSuffix(p, "/") && strings.HasPrefix(path, p)
	})
}

// Device is what is needed of a camera.
type Device interface {
	// Name is that of the camera, for the log.
	Name() string

	// Account is a user of the camera, by name.
	Account(name string) (password string, level Level, ok bool)

	// At is what the camera's clock shows when the host's shows t.
	At(t time.Time) time.Time

	// Down is whether the camera is restarting, and answers nobody.
	Down() bool
}

// NewHandler answers the requests of a camera, each operation on the paths of its service
// alone. With noAuth, which has to be asked for by name, no credential is looked at, and
// everybody may do everything. It has limits of its own: the cameras of a process share
// theirs, by the NewHandler of Limits.
//
// It panics, as http.ServeMux does for a pattern given twice, when two operations
// have the same namespace and name, be it in two services, when one has no Handle,
// and when the Access of one is none of the constants, as when it is left out: these
// are mistakes of the program, and not of its input.
func NewHandler(d Device, noAuth bool, services ...Service) http.Handler {
	return NewLimits().NewHandler(d, noAuth, services...)
}

// newHandler is given the clock of the host, and what draws a secret.
func newHandler(l *Limits, d Device, noAuth bool, now func() time.Time, draw func() string, services ...Service) http.Handler {
	h := &handler{
		limits: l, device: d, noAuth: noAuth, services: services, operations: map[xml.Name]offered{},
		now: now, key: []byte(draw()), decoy: draw(),
	}
	for _, service := range services {
		for local, operation := range service.Operations {
			name := xml.Name{Space: service.Namespace, Local: local}
			if problem := h.problem(name, operation); problem != "" {
				panic(fmt.Sprintf("soap: the operation %s in %s %s", name.Local, name.Space, problem))
			}
			h.operations[name] = offered{operation, service}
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

// offered is an operation, and the service that it is of.
type offered struct {
	Operation
	service Service
}

// handler has all its state to itself: the cameras of a process share their limits
// alone.
type handler struct {
	limits     *Limits
	device     Device
	noAuth     bool
	services   []Service
	operations map[xml.Name]offered
	now        func() time.Time
	key        []byte // of the nonces of HTTP Digest
	decoy      string // stands for the password of an unknown user
	used       usedTokens
}

// exchange is a request being answered, and what the answer needs of it.
type exchange struct {
	w          http.ResponseWriter
	r          *http.Request
	camera     string     // its name, for the log
	operation  string     // for the log
	header     Addressing // of the reply
	body, tree place      // among those of the limits
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	x := &exchange{w: w, r: r, camera: h.device.Name(), body: place{of: h.limits.bodies}, tree: place{of: h.limits.trees}}
	defer x.giveBack()
	defer func() {
		if v := recover(); v != nil {
			x.panicked(v)
			x.sendFailure()
		}
	}()
	data, status, problem := h.receive(x)
	if status != http.StatusOK {
		if problem != tooMany { // which is counted
			utils.Logger.Debug().Str("camera", x.camera).Int("status", status).Str("reason", problem).Msg("request refused")
		}
		// Otherwise net/http reads the rest of the body before it answers, for as long as the
		// client takes to send it, and the time to write goes by.
		w.Header().Set("Connection", "close")
		x.refuse(status, problem)
		return
	}
	content, err := h.serve(x, data)
	then, more := content.(Then)
	if more {
		content = then.Reply
	}
	if err == nil && more && then.Do == nil {
		err = errors.New("the operation gives a Then without a Do")
	}
	if err == nil {
		err = x.send(http.StatusOK, content)
	}
	if err != nil {
		x.fail(err)
		return
	}
	if more {
		x.after(then.Do)
	}
}

// receive reads what is posted, and waits for its turn. Until there is a message, what
// is wrong is said by HTTP alone, ONVIF Core section 5.11.2.4.
func (h *handler) receive(x *exchange) (data []byte, status int, problem string) {
	const restarting = "the camera is restarting"
	if h.device.Down() {
		return nil, http.StatusServiceUnavailable, restarting
	}
	r := x.r
	if !slices.ContainsFunc(h.services, func(s Service) bool { return s.at(r.URL.Path) }) {
		return nil, http.StatusNotFound, fmt.Sprintf("there is no service at %.*q", maxQuoted, r.URL.Path)
	}
	if r.Method != http.MethodPost {
		x.w.Header().Set("Allow", http.MethodPost)
		return nil, http.StatusMethodNotAllowed, "want POST"
	}
	media, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
	media = strings.TrimSpace(media)
	if !strings.EqualFold(media, "application/soap+xml") && !strings.EqualFold(media, "text/xml") {
		return nil, http.StatusUnsupportedMediaType, "want application/soap+xml"
	}
	data, err := x.read()
	var tooLarge *http.MaxBytesError
	switch {
	case errors.Is(err, errNoPlace):
		h.limits.refused.add(time.Now())
		x.w.Header().Set("Retry-After", "1")
		return nil, http.StatusServiceUnavailable, tooMany
	case errors.As(err, &tooLarge):
		return nil, http.StatusRequestEntityTooLarge, fmt.Sprintf("want at most %d bytes", MaxBody)
	case err != nil:
		return nil, http.StatusBadRequest, "the request does not come to its end"
	case len(data) == 0 && (h.noAuth || r.Header.Get("Authorization") != ""):
		return nil, http.StatusBadRequest, "there is no message"
	}
	if !x.tree.wait(r.Context()) {
		return nil, http.StatusServiceUnavailable, "the request ended before its turn"
	}
	if h.device.Down() { // since then
		return nil, http.StatusServiceUnavailable, restarting
	}
	return data, http.StatusOK, ""
}

// errNoPlace is a large body when there are too many already.
const errNoPlace = utils.ConstError(tooMany)

// read gives the body, which has to have a place for more than freeBody.
func (x *exchange) read() ([]byte, error) {
	length := x.r.ContentLength // -1 when it is not said
	if length > MaxBody {
		return nil, &http.MaxBytesError{Limit: MaxBody}
	}
	if length > freeBody && !x.body.take() {
		return nil, errNoPlace
	}
	x.limitWriting() // of the 100 Continue that net/http sends at the first read
	var data bytes.Buffer
	// All of it at once when the client says how much: to grow leaves the memory of twice
	// as much to be freed.
	data.Grow(bytes.MinRead + int(max(length, 0)))
	body := http.MaxBytesReader(x.w, x.r.Body, MaxBody)
	if length <= freeBody {
		// One more, to know whether there is more.
		if _, err := data.ReadFrom(io.LimitReader(body, freeBody+1)); err != nil || data.Len() <= freeBody {
			return data.Bytes(), err
		}
		if !x.body.take() {
			return nil, errNoPlace
		}
	}
	_, err := data.ReadFrom(body)
	return data.Bytes(), err
}

// serve gives the content of the reply. An operation that is not offered is said to be so
// to anybody: it has no access class. So is one that is at another address, which GetServices
// tells to anybody too.
//
// Nothing of the message is used once Handle is called, which may wait for minutes: what
// no variable leads to is freed.
func (h *handler) serve(x *exchange, data []byte) (any, error) {
	if len(data) == 0 {
		// libcurl, set for HTTP Digest, asks for the challenge that way before it posts
		// a thing.
		return nil, fmt.Errorf("no message: %w", h.challenge(false))
	}
	m, err := readMessage(data)
	x.body.giveBack()
	x.header.RelatesTo = m.id
	if err != nil {
		h.remember(m.security)
		return nil, err
	}
	name := nameOf(m.body)
	x.operation = cut(name.Local)
	operation, ok := h.operations[name]
	if !ok || !operation.service.at(x.r.URL.Path) {
		h.remember(m.security)
		if name.Space == ns.Event || name.Space == ns.WSNT { // every fault of theirs, ONVIF Core section 9.9
			x.header.Action = faultAction
		}
		detail := x.operation
		switch {
		case ok:
			detail += " is at " + operation.service.Paths[0]
		case strings.HasPrefix(name.Space, onvifNamespaces) || name.Space == ns.WSNT:
			return nil, NotSupported(x.operation)
		}
		return nil, generic(false, "ter:UnknownAction", "Unknown Action", detail)
	}
	x.header.Action = operation.ReplyAction
	if err := h.authorize(x.r, m.security, operation.Access); err != nil {
		return nil, err
	}
	if operation.Waits {
		x.tree.giveBack()
	}
	return operation.Handle(x.r.Context(), &Request{Body: m.body, Path: x.r.URL.Path, To: m.to})
}

// giveBack gives back the places that the request still holds.
func (x *exchange) giveBack() {
	x.body.giveBack()
	x.tree.giveBack()
}

// limitWriting gives the client writeTimeout, from now, to take what is written: without
// it, one that never reads holds the goroutine and the connection for ever. What net/http
// writes once the handler is over is within it too; then it takes the deadline away, for the
// next request. One that has passed, while a body came or an operation waited, is replaced
// by the next, as net.Conn allows: this is so for HTTP/1 alone, see Limits.
func (x *exchange) limitWriting() {
	err := http.NewResponseController(x.w).SetWriteDeadline(time.Now().Add(writeTimeout))
	if err != nil && !errors.Is(err, http.ErrNotSupported) { // which a recorder gives
		// The connection is broken, as the writing will find.
		utils.Logger.Debug().Str("camera", x.camera).Str("operation", x.operation).Err(err).Msg("no deadline to write")
	}
}

// refuse answers by HTTP alone.
func (x *exchange) refuse(status int, text string) {
	x.giveBack() // the client may be slow to read
	x.limitWriting()
	http.Error(x.w, text, status)
}

// send writes a reply, or gives an error and has sent nothing.
func (x *exchange) send(status int, content any) error {
	document, err := WriteMessage(x.header, content)
	if err != nil {
		return err
	}
	x.giveBack() // the client may be slow to read
	x.limitWriting()
	x.w.Header().Set("Content-Type", contentType)
	x.w.Header().Set("Content-Length", strconv.Itoa(len(document)))
	x.w.WriteHeader(status)
	if _, err := x.w.Write(document); err != nil {
		// Too late to say so to a client that is gone.
		utils.Logger.Debug().Str("camera", x.camera).Str("operation", x.operation).Err(err).Msg("reply not sent")
	}
	return nil
}

// after does what comes after the reply. A panic in it goes to the log alone: the client
// was answered.
func (x *exchange) after(do func()) {
	defer func() {
		if v := recover(); v != nil {
			x.panicked(v)
		}
	}()
	// Without it, net/http sends the reply when the handler returns. The deadline is that of
	// send. It may pass while do is at work: the reply had its length, so nothing is left to
	// write after this.
	if err := http.NewResponseController(x.w).Flush(); err != nil {
		// Too late to say so to a client that is gone, and some writers have no Flush.
		utils.Logger.Debug().Str("camera", x.camera).Str("operation", x.operation).Err(err).Msg("reply not flushed")
	}
	do()
}

// fail answers with what err wraps, a fault or a challenge, or else with a fault
// that says nothing of what went wrong, which is for the log.
func (x *exchange) fail(err error) {
	var fault *Fault
	var login challenge
	switch {
	case errors.As(err, &login):
		utils.Logger.Debug().Str("camera", x.camera).Str("operation", x.operation).Err(err).Msg("request refused")
		x.w.Header().Set("WWW-Authenticate", string(login))
		x.refuse(http.StatusUnauthorized, "Unauthorized")
		return
	case errors.As(err, &fault):
		utils.Logger.Debug().Str("camera", x.camera).Str("operation", x.operation).Err(err).Msg("request refused")
	case x.r.Context().Err() != nil:
		utils.Logger.Debug().Str("camera", x.camera).Str("operation", x.operation).Err(err).Msg("the client is gone")
		fault = failure()
	default:
		utils.Logger.Error().Str("camera", x.camera).Str("operation", x.operation).Err(err).Msg("operation failed")
		fault = failure()
	}
	if err := x.sendFault(fault); err != nil {
		utils.Logger.Error().Str("camera", x.camera).Str("operation", x.operation).Err(err).Msg("fault not sent")
		x.sendFailure()
	}
}

// panicked logs a panic, but not what it was given, in which there may be a part of the
// request, unless it is an error of the Go runtime.
func (x *exchange) panicked(v any) {
	text := fmt.Sprintf("%T", v)
	if err, ok := v.(runtime.Error); ok {
		text = err.Error()
	}
	utils.Logger.Error().Str("camera", x.camera).Str("operation", x.operation).Str("panic", text).Bytes("stack", debug.Stack()).
		Msg("operation panicked")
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
		utils.Logger.Error().Str("camera", x.camera).Str("operation", x.operation).Err(err).Msg("fault not sent")
	}
}

// failure is the fault of what went wrong on our side.
func failure() *Fault {
	return &Fault{Receiver: true, Subcodes: []string{"ter:Action"}, Reason: "Action Failed"}
}
