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

// Package camera is the camera the mock pretends to be: who it is and what it
// offers. It knows nothing of the protocols that say so.
package camera

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"

	"github.com/ontavu/cams-go-utils/utils"
)

// ErrNotValid is wrapped by whatever refuses a camera's description.
const ErrNotValid = utils.ConstError("not valid")

// Camera is one camera. New makes a valid one.
type Camera struct {
	// UUID names the camera for good, in lower case and with no prefix.
	UUID string
	// Name is what its owner would call it. It is safe in a URI as it is.
	Name string

	Manufacturer string
	Model        string
	Firmware     string
	Serial       string
	Hardware     string

	// Profiles are the streams it offers, the largest first.
	Profiles []Profile
}

// Profile is one stream of a camera, always H.264.
type Profile struct {
	Token string
	Name  string

	Width, Height int
	FrameRate     int // per second
	GOP           int // frames from one key frame to the next
	Bitrate       int // kbit/s
}

var (
	namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
	uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
)

// New is the camera of that name, with a main stream and a substream as most
// cameras have. An empty uuid is made from the name, so that the same
// configuration is the same camera at every start.
func New(name, uuid string) (Camera, error) {
	if !namePattern.MatchString(name) {
		return Camera{}, fmt.Errorf("name %q %w: 1 to 63 of A-Z a-z 0-9 . _ -, the first a letter or a digit",
			name, ErrNotValid)
	}
	if uuid == "" {
		uuid = uuidOf(name)
	}
	if !uuidPattern.MatchString(uuid) {
		return Camera{}, fmt.Errorf("uuid %q %w: a UUID in lower case, with no prefix", uuid, ErrNotValid)
	}
	return Camera{
		UUID:         uuid,
		Name:         name,
		Manufacturer: "Cams",
		Model:        "cams-mock",
		Firmware:     "0.0.0",
		Serial:       name,
		Hardware:     "virtual",
		Profiles: []Profile{
			{Token: "main", Name: "main", Width: 1920, Height: 1080, FrameRate: 25, GOP: 50, Bitrate: 4000},
			{Token: "sub", Name: "sub", Width: 640, Height: 360, FrameRate: 10, GOP: 10, Bitrate: 400},
		},
	}, nil
}

// EndpointReference is the camera's identifier as ONVIF writes one: ONVIF Core
// section 7.3.1, a URN:UUID.
func (c Camera) EndpointReference() string { return "urn:uuid:" + c.UUID }

// Scopes are what the camera says of itself to whoever looks for one: ONVIF
// Core section 7.3.2.2.1, at least a profile, a hardware and a name.
func (c Camera) Scopes() []string {
	return []string{
		"onvif://www.onvif.org/Profile/Streaming",
		"onvif://www.onvif.org/hardware/" + c.Hardware,
		"onvif://www.onvif.org/name/" + c.Name,
	}
}

// Profile is the stream of that token.
func (c Camera) Profile(token string) (Profile, bool) {
	for _, p := range c.Profiles {
		if p.Token == token {
			return p, true
		}
	}
	return Profile{}, false
}

// uuidOf makes a UUID from a name: version 8 over SHA-256, as RFC 9562
// appendix B.2 does, rather than version 5, which is SHA-1.
func uuidOf(name string) string {
	sum := sha256.Sum256([]byte("github.com/ontavu/cams-mock/" + name))
	sum[6] = sum[6]&0x0f | 0x80
	sum[8] = sum[8]&0x3f | 0x80
	h := hex.EncodeToString(sum[:16])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}
