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

package stream

import (
	"bytes"
	"fmt"
	"net"
	"net/http"

	"github.com/ontavu/cams-go-utils/utils"
)

// Tunnel answers the requests that open a tunnel of RTSP through HTTP, and leaves all others
// to next. ONVIF Media section 5.15.1 wants it on the port of the web service, for a client
// behind a firewall to need that port alone.
//
// The library knows the tunnel, on a connection that it accepts, so it is given this one as
// if it had come to the port of RTSP. Whose it is, in turn:
//
//   - The web's, until Hijack: it counts there, under the deadlines of the web. Hijack gives
//     back its place there, and lifts them.
//   - The handler's, for a moment, in which it waits for nothing, and holds no lock: that of
//     the web is free again, and that of the listener not taken yet.
//   - The listener's, from take on, where it holds a place as any other: a viewer has two,
//     one for each half of its tunnel. The library closes it, or Close of the listener does
//     when the server ends, and that gives the place back. A connection that gets no place
//     is closed at once, as is one that comes before Start or after Close, or that is not of
//     TCP.
//
// The path and the login say what is played, not the port: the halves of a tunnel may come by
// those of two cameras.
func (s *Server) Tunnel(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !opensTunnel(r) {
			next.ServeHTTP(w, r)
			return
		}
		socket, buffer, err := http.NewResponseController(w).Hijack()
		if err != nil {
			// Only a server of HTTP/1 hands its connection over: that of HTTP/2 cannot, nor
			// a ResponseWriter that hides its Hijacker.
			utils.Logger.Debug().Err(err).Msg("RTSP through HTTP is not possible here")
			http.Error(w, "this server opens no tunnel", http.StatusInternalServerError)
			return
		}
		// The socket itself, for its write buffer to be bounded, and for nothing of the web to
		// stay in between. The web has no TLS, which this would take off.
		if c, ok := socket.(interface{ NetConn() net.Conn }); ok {
			socket = c.NetConn()
		}
		// What net/http has read ahead, the byte that it reads in the background included. Peek
		// has no error for what is buffered.
		ahead, err := buffer.Reader.Peek(buffer.Reader.Buffered())
		_, tcp := socket.RemoteAddr().(*net.TCPAddr) // the library panics on another address
		if err != nil || !tcp || !s.started.Load() {
			drop(socket)
			return
		}
		s.listener.hand(socket, append(head(r), ahead...))
	})
}

// head is the start of a request, up to its body, as the library has to read it again: with
// the headers that it looks at, and no other. Header.Write leaves no end of a line in a
// value.
func head(r *http.Request) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "%s %s %s\r\n", r.Method, r.RequestURI, r.Proto)
	kept := http.Header{}
	for _, name := range []string{"X-Sessioncookie", "Accept", "Content-Type", "Content-Length"} {
		if value := r.Header.Get(name); value != "" {
			kept.Set(name, value)
		}
	}
	kept.Write(&b) // a bytes.Buffer takes all
	b.WriteString("\r\n")
	return b.Bytes()
}
