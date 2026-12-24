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

// Package uuid makes and reads the UUIDs of RFC 9562.
package uuid

import (
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/ontavu/cams-go-utils/utils"
)

// UUID is a UUID in its canonical form, RFC 9562 section 4: 32 hexadecimal
// digits in lower case, in groups of 8, 4, 4, 4 and 12 joined by hyphens.
type UUID string

// ErrInvalid is what Parse refuses a string with.
const ErrInvalid = utils.ConstError("not a UUID")

const (
	urnPrefix = "urn:uuid:" // RFC 9562 section 4
	textLen   = 36
	// quotedLen bounds what an error quotes of a refused string.
	quotedLen = 64
)

// V5 is the version 5 UUID of name in namespace, RFC 9562 section 5.5: the same
// for the same two. It panics when namespace is not a UUID, which a constant of
// the program always is.
func V5(namespace UUID, name string) UUID {
	space, err := hex.DecodeString(strings.ReplaceAll(string(namespace), "-", ""))
	if err != nil || len(space) != 16 {
		panic(fmt.Sprintf("uuid: %.*q is no namespace", quotedLen, namespace))
	}
	sum := sha1.Sum(append(space, name...))
	return format([16]byte(sum[:16]), 5)
}

// V4 is a random UUID, RFC 9562 section 5.4.
func V4() UUID {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand documents that it never returns one.
		panic(fmt.Sprintf("uuid: read random bytes: %v", err))
	}
	return format(b, 4)
}

// Parse reads a UUID, in either case, bare or as a URN.
func Parse(s string) (UUID, error) {
	text := s
	if len(text) >= len(urnPrefix) && strings.EqualFold(text[:len(urnPrefix)], urnPrefix) {
		text = text[len(urnPrefix):]
	}
	if !wellFormed(text) {
		return "", fmt.Errorf("%.*q: %w", quotedLen, s, ErrInvalid)
	}
	return UUID(strings.ToLower(text)), nil
}

// URN is u as a URN, RFC 9562 section 4.
func (u UUID) URN() string { return urnPrefix + string(u) }

func wellFormed(s string) bool {
	if len(s) != textLen {
		return false
	}
	for i := range textLen {
		switch c := s[i]; i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !strings.ContainsRune("0123456789abcdefABCDEF", rune(c)) {
				return false
			}
		}
	}
	return true
}

// format writes b with the version given and the variant of RFC 9562 section
// 4.1.
func format(b [16]byte, version byte) UUID {
	b[6] = b[6]&0x0f | version<<4
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return UUID(h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:])
}
