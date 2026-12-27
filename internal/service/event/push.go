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

package event

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/beevik/etree"
	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/cams-mock/internal/events"
	"github.com/ontavu/cams-mock/internal/ns"
	"github.com/ontavu/cams-mock/internal/soap"
	"github.com/ontavu/cams-mock/internal/uuid"
)

// maxAnswer is how much is read of what a consumer answers: enough for the connection to
// serve again after a usual one, and for one without end to cost nothing.
const maxAnswer = 64 << 10

// errNoAnswer is all that the broker is told of a call that fails. It logs that, at a level
// where nothing of the address of a consumer goes, and the errors of net and of net/http may
// name it: what log leaves of them, with its host at most, is logged here, at debug.
const errNoAnswer = utils.ConstError("the consumer does not answer")

func (s *service) subscribe(_ context.Context, r *soap.Request) (any, error) {
	address, err := s.consumer(r.Body)
	if err != nil {
		return nil, err
	}
	reply, err := s.grant(r.Body, func(f *events.Filter, life time.Duration) (*events.Subscription, error) {
		return s.broker.Push(f, life, func(ctx context.Context, all []*events.Event) error {
			return s.deliver(ctx, address, all)
		})
	})
	return struct {
		XMLName     xml.Name `xml:"wsnt:SubscribeResponse"`
		Address     string   `xml:"wsnt:SubscriptionReference>wsa:Address"`
		Current     string   `xml:"wsnt:CurrentTime"`
		Termination string   `xml:"wsnt:TerminationTime"`
	}(reply), err
}

// consumer reads the address that a Subscribe has its notifications sent to. The fault does
// not repeat it, for it may have a password in it.
func (s *service) consumer(body *etree.Element) (string, error) {
	const failed = "wsnt:SubscribeCreationFailedFault"
	reference := body.FindElement("ConsumerReference")
	if reference == nil {
		return "", s.fault(failed, "there is no ConsumerReference")
	}
	// WS-Addressing has them sent back in the Header of each notification. An empty one is as
	// none, for some clients always send it.
	if parameters := reference.FindElement("ReferenceParameters"); parameters != nil && len(parameters.ChildElements()) > 0 {
		return "", s.fault(failed, "the ReferenceParameters of a consumer are not supported")
	}
	text := soap.Text(reference, "Address")
	address, err := url.Parse(text)
	// The last two are those that WS-Addressing 1.0 Core section 2.1 keeps for itself: they
	// are the address of nothing that could be called.
	if len(text) > maxAddress || err != nil || address.Scheme != "http" && address.Scheme != "https" ||
		address.Hostname() == "" || address.User != nil || text == ns.WSA+"/anonymous" || text == ns.WSA+"/none" {
		return "", s.fault(failed, fmt.Sprintf("the address of the consumer: want a whole URL of http or https, "+
			"without a user, in %d bytes at most, and none that WS-Addressing keeps for itself", maxAddress))
	}
	return strings.Clone(text), nil
}

// deliver sends events to a consumer in one Notify, WS-BN section 3.2. Any status of 2xx is
// a success, and those that are not delivered are gone: the log has how many.
func (s *service) deliver(ctx context.Context, address string, all []*events.Event) error {
	document, err := soap.WriteMessage(
		soap.Addressing{Action: notifyAction, MessageID: uuid.V4().URN(), To: address},
		struct {
			XMLName  xml.Name `xml:"wsnt:Notify"`
			Messages []any
		}{Messages: messages(all)})
	if err != nil {
		return fmt.Errorf("write the notification: %w", err)
	}
	status, err := s.post(ctx, address, document)
	if err != nil {
		s.log(address, err, len(all))
		return errNoAnswer
	}
	if status/100 != 2 { // a redirect too, which is not followed
		err := fmt.Errorf("the consumer answers with status %d", status)
		s.log(address, err, len(all))
		return err
	}
	return nil
}

// post gives the status of the answer.
func (s *service) post(ctx context.Context, address string, document []byte) (int, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(document))
	if err != nil {
		return 0, err
	}
	request.Header.Set("Content-Type", `application/soap+xml; charset=utf-8; action="`+notifyAction+`"`)
	response, err := s.client.Do(request)
	if err != nil {
		return 0, err
	}
	// Nothing in the body is of use, and to fail to read it changes nothing to the status.
	// That of a 101 is the connection itself: the end of ctx would not end a read of it.
	if response.StatusCode != http.StatusSwitchingProtocols {
		_, err = io.Copy(io.Discard, io.LimitReader(response.Body, maxAnswer))
	}
	if err := errors.Join(err, response.Body.Close()); err != nil {
		s.log(address, err, 0)
	}
	return response.StatusCode, nil
}

// log tells what is wrong with a consumer, and how many events are lost by it. It does so at
// debug, and of the address it has where it leads alone: a path, as that of a webhook, or a
// query may be a secret.
func (s *service) log(address string, err error, lost int) {
	var whole *url.Error // which repeats the address
	if errors.As(err, &whole) {
		err = whole.Err
	}
	// Others quote what may be of the address too, as net/http does the Location of a
	// redirect that cannot be read: what is quoted, and what follows, is left out.
	text, _, _ := strings.Cut(fmt.Sprint(err), `"`)
	utils.Logger.Debug().Str("camera", s.cam.Name()).Str("consumer", origin(address)).Int("lost", lost).
		Str("error", fmt.Sprintf("%.256s", text)).Msg("a call to a consumer went wrong")
}

// origin is the scheme and the host, with its port, of an address that consumer has taken.
func origin(address string) string {
	u, err := url.Parse(address)
	if err != nil { // cannot be: consumer has read it
		return "an address that cannot be read"
	}
	return u.Scheme + "://" + u.Host
}
