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

// Package service answers a camera's ONVIF requests, SOAP over HTTP: those of
// the device service and of the media service.
//
// The operations are those a client needs to know the camera and its streams.
// Every other one is answered ter:ActionNotSupported, GetStreamUri included for
// as long as the mock streams nothing.
package service

import (
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"time"

	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/cams-mock/internal/camera"
	"github.com/ontavu/cams-mock/internal/soap"
)

const (
	// DevicePath is where the device service is, and what discovery advertises.
	DevicePath = "/onvif/device_service"
	mediaPath  = "/onvif/media_service"

	// maxRequestBytes bounds a request. The longest a client sends here is an
	// envelope with its security header, some two kilobytes.
	maxRequestBytes = 64 << 10

	contentType = "application/soap+xml"
)

// request is what an operation is given.
type request struct {
	args *soap.Element
	// base is the scheme and the authority the client reached the camera at.
	base string
}

// operation answers a request with the content of the reply's body.
type operation struct {
	// open is whether it is asked without credentials: the access class PRE_AUTH
	// of ONVIF Core section 5.12.2.3.
	open   bool
	answer func(*server, request) (any, error)
}

type server struct {
	camera camera.Camera
	// credentials are nil for a camera anybody may ask anything.
	credentials *soap.Credentials
	now         func() time.Time
}

// New serves a camera. Nil credentials leave it open to anybody. The camera's
// clock is now.
func New(cam camera.Camera, credentials *soap.Credentials, now func() time.Time) http.Handler {
	s := &server{camera: cam, credentials: credentials, now: now}
	mux := http.NewServeMux()
	// A method that is not POST is answered 405 by the mux: ONVIF Core section
	// 5.11.2.4, Table 6.
	mux.Handle("POST "+DevicePath, s.handler(namespaceDevice, deviceOperations))
	mux.Handle("POST "+mediaPath, s.handler(namespaceMedia, mediaOperations))
	return mux
}

func (s *server) handler(namespace string, operations map[string]operation) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || kind != contentType {
			http.Error(w, http.StatusText(http.StatusUnsupportedMediaType), http.StatusUnsupportedMediaType)
			return
		}
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
		if err != nil || len(data) == 0 {
			// No SOAP message was received, so none is answered: section 5.11.2.4.
			status := http.StatusBadRequest
			if tooLarge := (*http.MaxBytesError)(nil); errors.As(err, &tooLarge) {
				status = http.StatusRequestEntityTooLarge
			}
			http.Error(w, http.StatusText(status), status)
			return
		}

		status := http.StatusOK
		reply, err := s.reply(namespace, operations, data, baseOf(r))
		if err != nil {
			utils.Logger.Debug().Err(err).Str("from", r.RemoteAddr).Msg("request refused")
			fault := soap.FaultOf(err)
			status = fault.Status()
			if reply, err = fault.Marshal(); err != nil {
				utils.Logger.Error().Err(err).Msg("fault")
				http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
				return
			}
		}
		w.Header().Set("Content-Type", contentType+"; charset=utf-8")
		w.WriteHeader(status)
		if _, err := w.Write(reply); err != nil {
			utils.Logger.Debug().Err(err).Str("to", r.RemoteAddr).Msg("reply not sent")
		}
	})
}

// reply is the answer to one message. Who asks is checked before what is asked
// is looked at, so that an operation the mock does not have says so only to who
// may know it.
func (s *server) reply(namespace string, operations map[string]operation, data []byte, base string) ([]byte, error) {
	message, err := soap.Parse(data)
	if err != nil {
		return nil, err
	}
	asked, err := message.Operation()
	if err != nil {
		return nil, err
	}

	op, known := operations[asked.XMLName.Local]
	known = known && asked.XMLName.Space == namespace
	if s.credentials != nil && !(known && op.open) {
		if err := s.credentials.Check(message.Header, s.now()); err != nil {
			return nil, err
		}
	}
	switch {
	case asked.XMLName.Space != namespace:
		return nil, fmt.Errorf("%w: %q is not of this service", soap.UnknownAction, asked.XMLName.Local)
	case !known:
		return nil, fmt.Errorf("%w: %q", soap.ActionNotSupported, asked.XMLName.Local)
	}

	utils.Logger.Debug().Str("operation", asked.XMLName.Local).Msg("request")
	body, err := op.answer(s, request{args: asked, base: base})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", asked.XMLName.Local, err)
	}
	return soap.Marshal(namespaces, nil, body)
}

// baseOf is where the camera was reached, by the address its side of the
// connection has rather than by the Host header, which is the client's to
// write.
func baseOf(r *http.Request) string {
	if addr, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
		return "http://" + addr.String()
	}
	return "http://" + r.Host
}
