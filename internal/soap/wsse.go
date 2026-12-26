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
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base64"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/beevik/etree"
	"github.com/ontavu/cams-go-utils/utils"
)

const (
	// passwordDigestType is the only sort of password taken, WS-Security
	// UsernameToken Profile 1.0 section 3.1. A password without a Type is a text.
	passwordDigestType = "http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-username-token-profile-1.0#PasswordDigest"

	// maxSkew is how far the time of a token may be from the camera's.
	maxSkew = time.Minute

	// tokenMemory is how long a token that was used is remembered: from a minute
	// before its time to a minute after, it would be good again.
	tokenMemory = 2 * maxSkew

	maxUsedTokens = 4096
)

// checkToken judges a wsse:UsernameToken, ONVIF Core section 5.12.3. Nobody
// learns of the camera's clock, nor has a token remembered, without the password.
func (h *handler) checkToken(token *etree.Element) (identity, error) {
	user, nonce, created := Text(token, "Username"), Text(token, "Nonce"), Text(token, "Created")
	refuse := func(reason string) (identity, error) {
		return identity{}, denied(user, reason, notAuthorized())
	}
	if nonce == "" || created == "" {
		return refuse("the token has no Nonce, or no Created")
	}
	sent := token.FindElement("Password")
	if sent == nil || strings.Trim(sent.SelectAttrValue("Type", ""), whiteSpace) != passwordDigestType {
		return refuse("the token has no Password of the type PasswordDigest")
	}
	password, level, known := h.account(user)
	digest, err := passwordDigest(nonce, created, password)
	if err != nil {
		return refuse("the Nonce is not in base64")
	}
	right := subtle.ConstantTimeCompare([]byte(textOf(sent)), []byte(digest)) == 1
	if !right || !known {
		return refuse("the user or the password is wrong")
	}

	now := h.now()
	at, err := parseCreated(created)
	if err != nil {
		return refuse("the Created is not a date and time")
	}
	shown := h.device.At(now)
	if difference := at.Sub(shown); difference.Abs() > maxSkew {
		utils.Logger.Warn().Str("user", cut(user)).Time("camera", shown).Time("token", at).
			Stringer("difference", difference).
			Msg("login refused: the password is right, and the clock of the client over a minute from the camera's")
		return refuse("the token is not of the camera's time")
	}
	if !h.used.add(digest, now) {
		return refuse("the token was used already")
	}
	return identity{user, level}, nil
}

// passwordDigest is that of WS-Security UsernameToken Profile 1.0 section 3.1,
// from a nonce in base64.
func passwordDigest(nonce, created, password string) (string, error) {
	bytes, err := base64.StdEncoding.DecodeString(nonce)
	if err != nil {
		return "", err
	}
	sum := sha1.Sum([]byte(string(bytes) + created + password))
	return base64.StdEncoding.EncodeToString(sum[:]), nil
}

// parseCreated reads an xs:dateTime. Without a zone, it is UTC.
func parseCreated(s string) (time.Time, error) {
	// Go reads the fraction of a second that a layout does not have.
	if at, err := time.Parse(time.RFC3339, s); err == nil {
		return at, nil
	}
	return time.Parse("2006-01-02T15:04:05", s)
}

// usedTokens remembers the tokens that were used, by their digest: a hash of the
// nonce, the time and the password, which is short where a nonce can be as long as
// a request. A token written in another way, or for another user of the same
// password, has the same one.
type usedTokens struct {
	mu    sync.Mutex
	queue []usedToken // the oldest first
}

type usedToken struct {
	digest string
	at     time.Time
}

// add remembers a token used now, and is false when it was already.
func (u *usedTokens) add(digest string, now time.Time) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	for len(u.queue) > 0 && now.Sub(u.queue[0].at) > tokenMemory {
		u.queue = u.queue[1:]
	}
	if slices.ContainsFunc(u.queue, func(t usedToken) bool { return t.digest == digest }) {
		return false
	}
	// Only now: a token that is there already pushes none out, itself least of all.
	if len(u.queue) >= maxUsedTokens {
		u.queue = u.queue[1:]
	}
	u.queue = append(u.queue, usedToken{digest, now})
	return true
}
