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
	"cmp"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/beevik/etree"
	"github.com/ontavu/cams-go-utils/utils"
	"github.com/ontavu/cams-mock/internal/ns"
)

const (
	// passwordDigestType is the only sort of password taken, WS-Security
	// UsernameToken Profile 1.0 section 3.1. A password without a Type is a text.
	passwordDigestType = "http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-username-token-profile-1.0#PasswordDigest"

	// maxSkew is how far the time of a token may be from the camera's, before or after.
	// ONVIF Core has no figure for it. WS-Security UsernameToken Profile 1.0 section 3.1
	// recommends five minutes, as a minimum.
	maxSkew = 5 * time.Minute

	// tokenMemory is how long a token that was used is remembered: from five minutes
	// before its time to five minutes after, it would be good again. A camera's clock that an
	// Administrator sets back makes a forgotten token good again: to remember all has no bound.
	tokenMemory = 2 * maxSkew

	// maxUsedTokens is for a camera, and bounds the memory that they take. Past some 7
	// logins by a token in a second, all through the ten minutes of tokenMemory, the oldest
	// token of the busiest account is forgotten, and can be used again while its time is good.
	maxUsedTokens = 4096
)

// findToken gives the wsse:UsernameToken of a request, a child of its
// wsse:Security, and nil without one. It is an error to have two of either: what is
// checked would then be in doubt.
func findToken(security []*etree.Element) (*etree.Element, error) {
	switch len(security) {
	case 0:
		return nil, nil
	case 1:
		return onlyChild(security[0], xml.Name{Space: ns.WSSE, Local: "UsernameToken"})
	default:
		return nil, errors.New("there is more than one Security")
	}
}

// checkToken judges a wsse:UsernameToken, ONVIF Core section 5.12.3, and remembers a
// right one. Nobody learns of the camera's clock, nor has a token remembered, without the
// password. With quiet, the log is not told of a clock that is wrong.
func (h *handler) checkToken(token *etree.Element, quiet bool) (identity, error) {
	var twice error
	part := func(space, local string) *etree.Element {
		found, err := onlyChild(token, xml.Name{Space: space, Local: local})
		twice = cmp.Or(twice, err)
		return found
	}
	username, sent := part(ns.WSSE, "Username"), part(ns.WSSE, "Password")
	nonce, created := textOf(part(ns.WSSE, "Nonce")), textOf(part(ns.WSU, "Created"))
	// The name is an xs:string, the AttributedString of WS-Security, whose white space
	// counts: it is taken as it is written.
	var user string
	if username != nil {
		user = username.Text()
	}
	refuse := func(reason string) (identity, error) {
		return identity{}, denied(user, reason, notAuthorized())
	}
	if twice != nil {
		return refuse(twice.Error())
	}
	if nonce == "" || created == "" {
		return refuse("the token has no wsse:Nonce, or no wsu:Created")
	}
	if sent == nil || passwordType(sent) != passwordDigestType {
		return refuse("the token has no wsse:Password of the type PasswordDigest")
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
		if !quiet {
			utils.Logger.Warn().Str("camera", h.device.Name()).Str("user", cut(user)).Time("clock", shown).Time("token", at).
				Stringer("difference", difference).
				Msg("login refused: the password is right, and the clock of the client over five minutes from the camera's")
		}
		return refuse("the token is not of the camera's time")
	}
	if !h.used.add(user, digest, now) {
		return refuse("the token was used already")
	}
	return identity{user, level}, nil
}

// passwordType is the attribute Type of a wsse:Password, which has no prefix:
// SelectAttrValue would take one of any.
func passwordType(password *etree.Element) string {
	for i := range password.Attr {
		if a := &password.Attr[i]; a.Space == "" && a.Key == "Type" {
			return strings.Trim(a.Value, whiteSpace)
		}
	}
	return ""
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
	user   string // whose it is, for forgetOne
	digest string
	at     time.Time
}

// add remembers a token that a user has used now, and is false when it was already.
func (u *usedTokens) add(user, digest string, now time.Time) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	for len(u.queue) > 0 && now.Sub(u.queue[0].at) > tokenMemory {
		u.queue = u.queue[1:]
	}
	if slices.ContainsFunc(u.queue, func(t usedToken) bool { return t.digest == digest }) {
		return false
	}
	u.queue = append(u.queue, usedToken{user, digest, now})
	if len(u.queue) > maxUsedTokens {
		u.forgetOne()
	}
	return true
}

// forgetOne makes room: it forgets the oldest token of the user who has the most, so
// that a client pushes out its own. A token that is forgotten before its time is good
// again, and for another operation, since its digest does not cover the body. If the
// oldest of all went, any account could so make use of an administrator's token that
// it overheard, with some thousands of logins of its own.
func (u *usedTokens) forgetOne() {
	most, count := 0, map[string]int{}
	for _, t := range u.queue {
		count[t.user]++
		most = max(most, count[t.user])
	}
	i := slices.IndexFunc(u.queue, func(t usedToken) bool { return count[t.user] == most })
	u.queue = slices.Delete(u.queue, i, i+1)
}
