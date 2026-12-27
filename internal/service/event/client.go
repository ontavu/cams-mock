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
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"time"

	"github.com/ontavu/cams-mock/internal/events"
)

// What a consumer may cost, wherever a subscriber says that it is and whatever it answers;
// how much of the body is read is maxAnswer.
const (
	// maxAnswerHeader is for all that comes before the body of an answer.
	maxAnswerHeader = 16 << 10

	// openTimeout is for a connection to be there, its handshake of TLS included.
	openTimeout = 5 * time.Second

	// idleTimeout is how long a connection waits for the next Notify.
	idleTimeout = 30 * time.Second
)

// NewClient is the client for the consumers of all the cameras, of which there are so many,
// to be given to New: one at least, for a bound of zero is none to net/http. It goes to them
// straight, whatever proxy the environment has, and speaks HTTP/1.1 alone.
//
// A connection that waits has goroutines: whoever makes the client calls its
// CloseIdleConnections at the end.
func NewClient(cameras int) *http.Client {
	return newClient(cameras, new(net.Dialer).DialContext, new(tls.Dialer).DialContext)
}

type dial = func(ctx context.Context, network, address string) (net.Conn, error)

func newClient(cameras int, plain, secure dial) *http.Client {
	// The connections that wait, of all consumers and of one, which may have every
	// subscription: as many as the subscriptions there may be, and so as the calls at once.
	// Over that, net/http closes one, be it one whose answer is there and not yet given, and
	// the call fails; and under it for one consumer, its calls open connections again and again.
	maxIdle := cameras * events.MaxSubscriptions
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	return &http.Client{Transport: transport{&http.Transport{
		DialContext:            forCall(plain),
		DialTLSContext:         forCall(secure),
		MaxResponseHeaderBytes: maxAnswerHeader,
		MaxIdleConns:           maxIdle,
		MaxIdleConnsPerHost:    maxIdle,
		IdleConnTimeout:        idleTimeout,
		Protocols:              protocols,
		// maxAnswer counts what is read once decompressed, which may be nothing for ever.
		DisableCompression: true,
	}}}
}

// transport is an http.Transport that stops opening a connection when the call that it is
// for is over. The one of net/http goes on, for the calls to come: whoever subscribes a silent
// consumer and unsubscribes it, again and again, would leave thousands of them.
type transport struct{ *http.Transport }

// callKey is the key of the context of a call, which net/http has the values of, and not the
// end, in the one that it opens a connection with.
type callKey struct{}

func (t transport) RoundTrip(r *http.Request) (*http.Response, error) {
	return t.Transport.RoundTrip(r.WithContext(context.WithValue(r.Context(), callKey{}, r.Context())))
}

func forCall(open dial) dial {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(ctx.Value(callKey{}).(context.Context), openTimeout)
		defer cancel()
		return open(ctx, network, address)
	}
}
