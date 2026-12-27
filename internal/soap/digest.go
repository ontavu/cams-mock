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
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ontavu/cams-go-utils/utils"
)

const (
	realm = "cams-mock"

	// nonceLife is how long a client may use a nonce of ours.
	nonceLife = 5 * time.Minute

	// maxAuthorization is how long, in bytes, the header of a login may be. net/http
	// lets through 1 MB, unless it is told otherwise.
	maxAuthorization = 4096
)

// challenge is the error of a request that has to log in by HTTP Digest: a 401
// with this WWW-Authenticate, RFC 2617 section 3.2.1.
type challenge string

func (challenge) Error() string { return "asked for HTTP Digest" }

// challenge asks for a login. With stale, the password was right and the nonce
// too old: the client then tries again without asking its user.
func (h *handler) challenge(stale bool) challenge {
	text := fmt.Sprintf(`Digest realm="%s", qop="auth", algorithm=MD5, nonce="%s"`, realm, h.nonce(h.now()))
	if stale {
		text += ", stale=true"
	}
	return challenge(text)
}

// nonce holds its time and the proof that it is ours, so that none is stored.
func (h *handler) nonce(at time.Time) string {
	b := binary.BigEndian.AppendUint64(nil, uint64(at.UnixNano()))
	mac := hmac.New(sha256.New, h.key)
	mac.Write(b) // which never fails, says hash.Hash
	return hex.EncodeToString(mac.Sum(b))
}

// fresh tells whether a nonce is one of ours, and not too old. One of the future
// is neither: the host's clock was set back.
func (h *handler) fresh(nonce string, now time.Time) bool {
	b, err := hex.DecodeString(nonce)
	if err != nil || len(b) < 8 {
		return false
	}
	at := time.Unix(0, int64(binary.BigEndian.Uint64(b)))
	age := now.Sub(at)
	return hmac.Equal([]byte(nonce), []byte(h.nonce(at))) && age >= 0 && age <= nonceLife
}

// digestCredential gives the parameters of an Authorization by HTTP Digest, and
// whether it is one.
func digestCredential(authorization string) (parameters string, ok bool) {
	scheme, parameters, _ := strings.Cut(authorization, " ")
	return parameters, strings.EqualFold(scheme, "Digest")
}

// checkDigest judges a login by HTTP Digest, RFC 2617 section 3.2.2.
func (h *handler) checkDigest(r *http.Request, parameters string) (identity, error) {
	if len(r.Header.Get("Authorization")) > maxAuthorization {
		return identity{}, denied("", fmt.Sprintf("the header is over %d bytes", maxAuthorization), h.challenge(false))
	}
	p, err := parseParameters(parameters)
	if err != nil {
		return identity{}, denied("", err.Error(), h.challenge(false))
	}
	user := p["username"]
	if problem := digestProblem(p, r.RequestURI); problem != "" {
		return identity{}, denied(user, problem, h.challenge(false))
	}
	password, level, known := h.account(user)
	right := subtle.ConstantTimeCompare([]byte(p["response"]), []byte(digestResponse(p, r.Method, password))) == 1
	if !right || !known {
		return identity{}, denied(user, "the user or the password is wrong", h.challenge(false))
	}
	if !h.fresh(p["nonce"], h.now()) {
		return identity{}, denied(user, "the nonce is too old, or not ours", h.challenge(true))
	}
	return identity{user, level}, nil
}

// digestProblem says what makes a login impossible to accept, whatever its
// password, and "" for nothing.
func digestProblem(p map[string]string, target string) string {
	qop, algorithm := p["qop"], p["algorithm"]
	switch {
	case p["realm"] != realm:
		return "the realm is not ours"
	case algorithm != "" && !strings.EqualFold(algorithm, "MD5"):
		return "the algorithm is not MD5"
	case qop != "" && qop != "auth": // without it, the client is of the time of RFC 2069
		return "the qop is not auth"
	case qop != "" && (p["nc"] == "" || p["cnonce"] == ""):
		return "there is a qop, and no nc or no cnonce"
	case !sameTarget(p["uri"], target):
		return "the uri is not that of the request"
	default:
		return ""
	}
}

// sameTarget compares the path and the query of two request targets, each alone
// or in a whole address, RFC 2617 section 3.2.2.5.
func sameTarget(a, b string) bool {
	x, err := url.ParseRequestURI(a)
	if err != nil {
		return false
	}
	y, err := url.ParseRequestURI(b)
	return err == nil && x.RequestURI() == y.RequestURI()
}

// digestResponse is the request-digest of RFC 2617 section 3.2.2.1.
func digestResponse(p map[string]string, method, password string) string {
	secret := md5Hex(p["username"], p["realm"], password)
	target := md5Hex(method, p["uri"])
	if p["qop"] == "" {
		return md5Hex(secret, p["nonce"], target)
	}
	return md5Hex(secret, p["nonce"], p["nc"], p["cnonce"], p["qop"], target)
}

func md5Hex(parts ...string) string {
	sum := md5.Sum([]byte(strings.Join(parts, ":")))
	return hex.EncodeToString(sum[:])
}

// errBadHeader is an Authorization that is not of its form.
const errBadHeader = utils.ConstError("the header is not of the form of RFC 2617")

// parseParameters reads name=value, name="value", … as RFC 2617 section 1.2 has
// them. The names are given in lower case, and none may come twice.
func parseParameters(s string) (map[string]string, error) {
	const space = " \t"
	parameters := map[string]string{}
	for {
		s = strings.TrimLeft(s, space+",")
		if s == "" {
			return parameters, nil
		}
		name, rest, _ := strings.Cut(s, "=")
		name = strings.ToLower(strings.Trim(name, space))
		if _, twice := parameters[name]; twice || name == "" || strings.ContainsAny(name, space+`,"`) {
			return nil, errBadHeader
		}
		rest = strings.TrimLeft(rest, space)
		var value string
		if quoted, ok := strings.CutPrefix(rest, `"`); ok {
			if value, rest, ok = unquote(quoted); !ok {
				return nil, errBadHeader
			}
		} else {
			end := strings.IndexAny(rest, space+",")
			if end < 0 {
				end = len(rest)
			}
			value, rest = rest[:end], rest[end:]
			if value == "" || strings.Contains(value, `"`) {
				return nil, errBadHeader
			}
		}
		parameters[name] = value
		s = strings.TrimLeft(rest, space)
		if s != "" && s[0] != ',' {
			return nil, errBadHeader
		}
	}
}

// unquote reads a quoted-string of RFC 2616 section 2.2, from after its first
// quote, and gives what follows it.
func unquote(s string) (value, rest string, ok bool) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			return b.String(), s[i+1:], true
		case '\\':
			if i++; i == len(s) {
				return "", "", false
			}
		}
		b.WriteByte(s[i])
	}
	return "", "", false
}
