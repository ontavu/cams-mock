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
	"crypto/sha1" // what the UsernameToken profile digests with
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"time"
)

const passwordDigest = "http://docs.oasis-open.org/wss/2004/01/" +
	"oasis-200401-wss-username-token-profile-1.0#PasswordDigest"

// maxTokenAge is how far from the camera's clock a token may have been made,
// either way: the five minutes the UsernameToken profile 1.0 recommends, section
// 3.1. It is what a client whose clock is wrong runs into.
const maxTokenAge = 5 * time.Minute

// Credentials are the account a camera is reached with.
type Credentials struct {
	Username string
	Password string
}

// Check returns nil when the header of a message carries the credentials, and
// otherwise an error that wraps the fault to answer: ONVIF Core section 5.12.1,
// for a device that takes a UsernameToken and no HTTP digest. The error says why
// and is for the log; the fault does not.
//
// A nonce is not remembered, so a request that is replayed within maxTokenAge is
// answered again. It changes nothing: the mock has nothing to change yet, and
// what it says of itself is made up.
func (c Credentials) Check(header *Element, now time.Time) error {
	token := header.Child(namespaceSecurity, "Security").Child(namespaceSecurity, "UsernameToken")
	if token == nil {
		return fmt.Errorf("%w: no UsernameToken", faultNotAuthorized)
	}
	password := token.Child(namespaceSecurity, "Password")
	if password == nil || password.Attr("", "Type") != passwordDigest {
		return fmt.Errorf("%w: no password digest", faultNotAuthorized)
	}

	// ONVIF Core section 5.12.3: a token with no nonce or no creation time shall
	// be refused.
	nonce, err := base64.StdEncoding.DecodeString(token.Child(namespaceSecurity, "Nonce").Value())
	if err != nil || len(nonce) == 0 {
		return fmt.Errorf("%w: no nonce", faultNotAuthorized)
	}
	stamp := token.Child(namespaceUtility, "Created").Value()
	created, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		return fmt.Errorf("%w: no creation time", faultNotAuthorized)
	}
	if age := now.Sub(created); age.Abs() > maxTokenAge {
		return fmt.Errorf("%w: a token made %s from the camera's time", faultNotAuthorized, age.Round(time.Second))
	}

	given, err := base64.StdEncoding.DecodeString(password.Value())
	if err != nil {
		return fmt.Errorf("%w: the password digest is not base64", faultNotAuthorized)
	}
	h := sha1.New() // UsernameToken profile 1.0 section 3.1
	h.Write(nonce)
	h.Write([]byte(stamp))
	h.Write([]byte(c.Password))
	sameUser := subtle.ConstantTimeCompare([]byte(token.Child(namespaceSecurity, "Username").Value()), []byte(c.Username))
	samePassword := subtle.ConstantTimeCompare(given, h.Sum(nil))
	if sameUser&samePassword != 1 {
		return fmt.Errorf("%w: another user or another password", faultNotAuthorized)
	}
	return nil
}
