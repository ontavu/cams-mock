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

package config

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ontavu/cams-mock/internal/uuid"
)

const (
	defaultClip   = "bars"
	defaultEvents = "quiet"
)

// A name is a segment of a path and a token, so it holds nothing to escape.
var namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

const nameRule = "want 1 to 63 characters among the letters, digits, '.', '_' and '-' of ASCII, " +
	"the first a letter or a digit"

// cameraSpec is a camera, or count alike, as a flag or the file gives it. A nil
// field was not given, which merging and checking tell from an empty one.
type cameraSpec struct {
	Name     string    `json:"name"`
	UUID     *string   `json:"uuid"`
	Clip     *string   `json:"clip"`
	Events   *string   `json:"events"`
	Audio    *string   `json:"audio"`
	Count    *int      `json:"count"`
	Profiles []Profile `json:"profiles"`
}

// parseFlag reads the value of one --camera, `NAME[,key=value...]`.
func parseFlag(value string) (cameraSpec, error) {
	items := strings.Split(value, ",")
	if slices.Contains(items, "") {
		return cameraSpec{}, fmt.Errorf("%w: an empty item, want NAME[,key=value...]", ErrBadCamera)
	}
	spec := cameraSpec{Name: items[0]}
	seen := map[string]bool{}
	for _, item := range items[1:] {
		key, val, found := strings.Cut(item, "=")
		if !found {
			return cameraSpec{}, fmt.Errorf("%w: %q: want key=value", ErrBadCamera, item)
		}
		if seen[key] {
			return cameraSpec{}, fmt.Errorf("%w: the key %q is given twice", ErrBadCamera, key)
		}
		seen[key] = true
		switch key {
		case "uuid":
			spec.UUID = &val
		case "clip":
			spec.Clip = &val
		case "events":
			spec.Events = &val
		case "audio":
			spec.Audio = &val
		case "count":
			n, err := strconv.Atoi(val)
			if err != nil {
				return cameraSpec{}, fmt.Errorf("%w: count %q: want 1 to %d",
					ErrBadCamera, val, MaxCameras)
			}
			spec.Count = &n
		default:
			return cameraSpec{}, fmt.Errorf(
				"%w: unknown key %q, the keys are uuid, clip, events, audio and count",
				ErrBadCamera, key)
		}
	}
	return spec, nil
}

// expand checks spec and returns the cameras it stands for, one spec each, with
// no count and the UUID in its canonical form.
func (spec cameraSpec) expand() ([]cameraSpec, error) {
	for _, f := range []struct {
		key   string
		value *string
	}{{"uuid", spec.UUID}, {"clip", spec.Clip}, {"events", spec.Events}, {"audio", spec.Audio}} {
		if f.value != nil && *f.value == "" {
			return nil, fmt.Errorf("%w: %s is empty", ErrBadCamera, f.key)
		}
	}
	if spec.UUID != nil {
		id, err := uuid.Parse(*spec.UUID)
		if err != nil {
			return nil, fmt.Errorf("%w: uuid: %w", ErrBadCamera, err)
		}
		canonical := string(id)
		spec.UUID = &canonical
	}
	if spec.Audio != nil && !slices.Contains([]string{"pcmu", "pcma", "aac"}, *spec.Audio) {
		return nil, fmt.Errorf("%w: audio %q: want pcmu, pcma or aac", ErrBadCamera, *spec.Audio)
	}
	if err := checkProfiles(spec.Profiles); err != nil {
		return nil, err
	}

	names := []string{spec.Name}
	if n := spec.Count; n != nil {
		switch {
		case spec.UUID != nil:
			return nil, fmt.Errorf("%w: count and uuid: cameras cannot share a UUID", ErrBadCamera)
		case *n < 1:
			return nil, fmt.Errorf("%w: count %d: want 1 to %d", ErrBadCamera, *n, MaxCameras)
		case *n > MaxCameras:
			// Before anything is made of it: a count costs no memory.
			return nil, tooMany()
		}
		names = make([]string, *n)
		for i := range names {
			names[i] = spec.Name + "-" + strconv.Itoa(i+1)
		}
		spec.Count = nil
	}

	cameras := make([]cameraSpec, len(names))
	for i, name := range names {
		if !namePattern.MatchString(name) {
			return nil, fmt.Errorf("%w %q: %s", ErrBadName, name, nameRule)
		}
		cameras[i] = spec
		cameras[i].Name = name
	}
	return cameras, nil
}

// checkProfiles checks the profiles of one camera. nil is none given.
func checkProfiles(profiles []Profile) error {
	if profiles != nil && len(profiles) == 0 {
		return fmt.Errorf("%w: profiles is empty", ErrBadCamera)
	}
	seen := map[string]bool{}
	for _, p := range profiles {
		if !namePattern.MatchString(p.Name) {
			return fmt.Errorf("profile: %w %q: %s", ErrBadName, p.Name, nameRule)
		}
		switch {
		case seen[p.Name]:
			return fmt.Errorf("profile %q: %w: the name is given twice", p.Name, ErrBadCamera)
		case !slices.Contains([]string{"h264", "h265", "jpeg"}, p.Codec):
			return fmt.Errorf("profile %q: %w: codec %q: want h264, h265 or jpeg",
				p.Name, ErrBadCamera, p.Codec)
		case p.Width <= 0:
			return fmt.Errorf("profile %q: %w: width %d: want more than 0",
				p.Name, ErrBadCamera, p.Width)
		case p.Height <= 0:
			return fmt.Errorf("profile %q: %w: height %d: want more than 0",
				p.Name, ErrBadCamera, p.Height)
		}
		seen[p.Name] = true
	}
	return nil
}

// cameraSet holds the cameras of one source, or of both once merged, in order.
type cameraSet struct {
	cameras []cameraSpec
	index   map[string]int // by name
}

// add expands spec into the set, where each name is new.
func (s *cameraSet) add(spec cameraSpec) error {
	cameras, err := spec.expand()
	if err != nil {
		return err
	}
	for _, c := range cameras {
		if _, ok := s.index[c.Name]; ok {
			return fmt.Errorf("%w: %q", ErrDuplicateName, c.Name)
		}
		s.put(c)
	}
	// Merging only adds cameras, so one source over the limit is enough to say
	// so, and many groups cost no memory.
	if len(s.cameras) > MaxCameras {
		return tooMany()
	}
	return nil
}

func (s *cameraSet) put(c cameraSpec) {
	if s.index == nil {
		s.index = map[string]int{}
	}
	s.index[c.Name] = len(s.cameras)
	s.cameras = append(s.cameras, c)
}

// merge gives the camera of c's name the fields c has, or adds c.
func (s *cameraSet) merge(c cameraSpec) {
	i, ok := s.index[c.Name]
	if !ok {
		s.put(c)
		return
	}
	have := &s.cameras[i]
	for _, f := range []struct{ to, from **string }{
		{&have.UUID, &c.UUID}, {&have.Clip, &c.Clip},
		{&have.Events, &c.Events}, {&have.Audio, &c.Audio},
	} {
		if *f.from != nil {
			*f.to = *f.from
		}
	}
	// A flag has no profiles: those of the file stay.
}

func tooMany() error {
	return fmt.Errorf("%w: one process plays %d, start a second process for the others",
		ErrTooManyCameras, MaxCameras)
}

// buildCameras merges the flags' cameras into the file's, and gives each its
// UUID and its ONVIF port.
func buildCameras(opts Options, fromFile []cameraSpec) ([]Camera, error) {
	var merged, flags cameraSet
	for i, spec := range fromFile {
		if err := merged.add(spec); err != nil {
			return nil, fmt.Errorf("--config %q: camera %d, %q: %w", opts.File, i+1, spec.Name, err)
		}
	}
	for _, value := range opts.Cameras {
		spec, err := parseFlag(value)
		if err == nil {
			err = flags.add(spec)
		}
		if err != nil {
			return nil, fmt.Errorf("--camera %q: %w", value, err)
		}
	}
	for _, c := range flags.cameras {
		merged.merge(c)
	}

	switch n := len(merged.cameras); {
	case n == 0:
		return nil, ErrNoCamera
	case n > MaxCameras:
		return nil, tooMany()
	}
	cameras := make([]Camera, len(merged.cameras))
	byUUID := map[uuid.UUID]string{}
	for i, spec := range merged.cameras {
		c := Camera{
			Name:     spec.Name,
			UUID:     uuid.V5(Namespace, spec.Name),
			Clip:     defaultClip,
			Events:   defaultEvents,
			HTTPPort: opts.HTTPPort + i,
			Profiles: slices.Clone(spec.Profiles),
		}
		if spec.UUID != nil {
			c.UUID = uuid.UUID(*spec.UUID)
		}
		if spec.Clip != nil {
			c.Clip = *spec.Clip
		}
		if spec.Events != nil {
			c.Events = *spec.Events
		}
		if spec.Audio != nil {
			c.Audio = *spec.Audio
		}
		if other, ok := byUUID[c.UUID]; ok {
			return nil, fmt.Errorf("%w: %q and %q have %s", ErrDuplicateUUID, other, c.Name, c.UUID)
		}
		byUUID[c.UUID] = c.Name
		cameras[i] = c
	}
	return cameras, nil
}
