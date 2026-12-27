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
	"net/http"
	"time"
)

// What the tests of the package see beside its API.
var (
	PasswordDigest     = passwordDigest
	DigestResponse     = digestResponse
	ParseAuthorization = parseParameters
)

// UsedTokens is what a handler remembers.
type UsedTokens struct{ usedTokens }

func (u *UsedTokens) Add(user, digest string, now time.Time) bool { return u.add(user, digest, now) }
func (u *UsedTokens) Len() int                                    { return len(u.queue) }

// NewHandlerAt is NewHandler with another clock and other secrets.
func NewHandlerAt(d Device, noAuth bool, now func() time.Time, draw func() string, services ...Service) http.Handler {
	return newHandler(NewLimits(), d, noAuth, now, draw, services...)
}
