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

package camera

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strconv"

	"github.com/ontavu/cams-go-utils/utils"
)

// What a change of the profiles is refused with.
const (
	ErrNoProfile       = utils.ConstError("no such profile")
	ErrNoConfig        = utils.ConstError("no such configuration")
	ErrProfileExists   = utils.ConstError("the profile exists already")
	ErrFixedProfile    = utils.ConstError("a fixed profile cannot be deleted")
	ErrTooManyProfiles = utils.ConstError("too many profiles")
)

// MaxProfiles is the most media profiles a camera has.
const MaxProfiles = 16

// The tokens that every camera uses.
const (
	videoSource = "video"
	audioSource = "audio"

	videoSourceConfig = "video-source"
	audioSourceConfig = "audio-source"
	videoEncoder      = "video-encoder-" // and a number from 1
	audioEncoder      = "audio-encoder"
	metadataConfig    = "metadata"

	createdProfile = "profile-" // and a number from 1

	mainProfile, subProfile, jpegProfile = "main", "sub", "mjpeg"
)

// A token is a segment of a stream's address, so it holds nothing to escape.
var tokenPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Slot is the place of one configuration in a profile, and so the kind of the
// configurations that go there.
type Slot int

// The slots of a profile.
const (
	SlotVideoSource Slot = iota
	SlotVideoEncoder
	SlotAudioSource
	SlotAudioEncoder
	SlotMetadata
)

// ProfileSpec is a profile that a camera has at the start.
type ProfileSpec struct {
	Name string // its token too
	Mode VideoMode
}

// Profile is a media profile: a set of configurations, each named by its token,
// or empty.
type Profile struct {
	Token, Name string
	Fixed       bool // it cannot be deleted

	VideoSource, VideoEncoder, AudioSource, AudioEncoder, Metadata string
}

// Plays tells what is in the stream of a profile: the pictures of a source that has its
// encoder, and beside them the sound of one that has its own. A profile without pictures has
// no stream, though ONVIF Media section 5.15.1 would have one of sound alone.
func (p Profile) Plays() (pictures, sound bool) {
	pictures = p.VideoSource != "" && p.VideoEncoder != ""
	return pictures, pictures && p.AudioSource != "" && p.AudioEncoder != ""
}

// SourceConfig is how the pictures or the sound of a source are taken: whole.
type SourceConfig struct {
	Token, Name   string
	Source        string // the token of the physical source
	Width, Height int    // of the pictures; zero for sound
}

// initialProfiles are the profiles a camera has at the start: those given, or
// main and sub, the two largest of H.264 and H.265. There is always one in JPEG
// when the clip has any, since Profile S makes it mandatory (section 7.9).
func initialProfiles(given []ProfileSpec, modes []VideoMode) ([]ProfileSpec, error) {
	profiles := slices.Clone(given)
	sorted := largestFirst(modes)
	if len(given) == 0 {
		video := slices.DeleteFunc(slices.Clone(sorted), isJPEG)
		for i, name := range []string{mainProfile, subProfile} {
			if i < len(video) {
				profiles = append(profiles, ProfileSpec{Name: name, Mode: video[i]})
			}
		}
	}
	seen := map[string]bool{}
	hasJPEG := false
	for _, p := range profiles {
		switch {
		case !tokenPattern.MatchString(p.Name):
			return nil, badToken(p.Name)
		case seen[p.Name]:
			return nil, fmt.Errorf("%w: %s is given twice", ErrProfileExists, quote(p.Name))
		case !slices.Contains(modes, p.Mode):
			return nil, fmt.Errorf("profile %s: %w", quote(p.Name), noMode(p.Mode))
		}
		seen[p.Name] = true
		hasJPEG = hasJPEG || isJPEG(p.Mode)
	}
	if i := slices.IndexFunc(sorted, isJPEG); i >= 0 && !hasJPEG {
		if seen[jpegProfile] {
			return nil, fmt.Errorf("%w: %s is the name of the JPEG profile, which is added when none is given: "+
				"rename yours, or make it JPEG", ErrProfileExists, quote(jpegProfile))
		}
		profiles = append(profiles, ProfileSpec{Name: jpegProfile, Mode: sorted[i]})
	}
	if len(profiles) > MaxProfiles {
		return nil, tooManyProfiles()
	}
	return profiles, nil
}

func isJPEG(m VideoMode) bool { return m.Codec == JPEG }

// largestFirst orders modes by their pixels, and at one size H.264 before H.265
// and both before JPEG.
func largestFirst(modes []VideoMode) []VideoMode {
	rank := []Codec{H264, H265, JPEG}
	return slices.SortedStableFunc(slices.Values(modes), func(a, b VideoMode) int {
		return cmp.Or(
			cmp.Compare(b.Width*b.Height, a.Width*a.Height),
			cmp.Compare(slices.Index(rank, a.Codec), slices.Index(rank, b.Codec)),
		)
	})
}

// setMedia makes the profiles of the Spec, and the configurations they use: one
// encoder for each of them, and one of each other kind for them all.
func (s *state) setMedia(spec Spec) {
	_, largest := spec.videoSource()
	s.videoSources = []SourceConfig{{Token: videoSourceConfig, Name: videoSourceConfig, Source: videoSource,
		Width: largest.Width, Height: largest.Height}}
	s.metadata = []Metadata{{Token: metadataConfig, Name: metadataConfig, Analytics: true,
		SessionTimeout: initialTimeout}}
	every := Profile{Fixed: true, VideoSource: videoSourceConfig, Metadata: metadataConfig}
	if spec.Audio.Codec != "" {
		s.audioSources = []SourceConfig{{Token: audioSourceConfig, Name: audioSourceConfig, Source: audioSource}}
		s.audioEncoders = []AudioEncoder{{Token: audioEncoder, Name: audioEncoder, Mode: spec.Audio,
			SessionTimeout: initialTimeout}}
		every.AudioSource, every.AudioEncoder = audioSourceConfig, audioEncoder
	}
	for i, p := range spec.Profiles {
		encoder := newVideoEncoder(videoEncoder+strconv.Itoa(i+1), p.Mode)
		s.videoEncoders = append(s.videoEncoders, encoder)
		profile := every
		profile.Token, profile.Name, profile.VideoEncoder = p.Name, p.Name, encoder.Token
		s.profiles = append(s.profiles, profile)
	}
}

func (spec Spec) videoSource() (token string, largest VideoMode) {
	return videoSource, largestFirst(spec.Modes)[0]
}

// VideoSource is the one physical source of pictures, and the largest mode it
// is seen in.
func (c *Camera) VideoSource() (token string, largest VideoMode) { return c.spec.videoSource() }

// AudioSource is the one physical source of sound, if there is any.
func (c *Camera) AudioSource() (token string, ok bool) {
	if c.spec.Audio.Codec == "" {
		return "", false
	}
	return audioSource, true
}

// Profiles are the media profiles, those of the start first.
func (c *Camera) Profiles() []Profile {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.state.profiles)
}

// Profile gives a profile by its token.
func (c *Camera) Profile(token string) (Profile, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	i, err := c.state.findProfile(token)
	if err != nil {
		return Profile{}, err
	}
	return c.state.profiles[i], nil
}

// CreateProfile adds an empty profile, under the token asked for, or under the
// first one free when it is empty.
func (c *Camera) CreateProfile(name, token string) (Profile, error) {
	var created Profile
	err := c.update(func(s *state) ([]Change, error) {
		if err := checkLabel(name); err != nil {
			return nil, err
		}
		for i := 1; token == ""; i++ {
			free := createdProfile + strconv.Itoa(i)
			if _, err := s.findProfile(free); err != nil {
				token = free
			}
		}
		if !tokenPattern.MatchString(token) {
			return nil, badToken(token)
		}
		if _, err := s.findProfile(token); err == nil {
			return nil, fmt.Errorf("%w: %s", ErrProfileExists, quote(token))
		}
		if len(s.profiles) >= MaxProfiles {
			return nil, tooManyProfiles()
		}
		created = Profile{Token: token, Name: name}
		s.profiles = append(s.profiles, created)
		return nil, nil
	})
	return created, err
}

// DeleteProfile deletes a profile that was created.
func (c *Camera) DeleteProfile(token string) error {
	return c.update(func(s *state) ([]Change, error) {
		i, err := s.findProfile(token)
		if err != nil {
			return nil, err
		}
		if s.profiles[i].Fixed {
			return nil, fmt.Errorf("%w: %s", ErrFixedProfile, quote(token))
		}
		s.profiles = slices.Delete(s.profiles, i, i+1)
		return []Change{{ProfileChanged, token}}, nil
	})
}

// Attach puts a configuration into a slot of a profile, in place of the one
// that was there. The slots are filled in any order.
func (c *Camera) Attach(profile string, slot Slot, config string) error {
	return c.update(func(s *state) ([]Change, error) {
		held, err := s.findSlot(profile, slot)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(s.tokens(slot), config) {
			return nil, noConfig(config)
		}
		return hold(profile, held, config), nil
	})
}

// Detach empties a slot of a profile.
func (c *Camera) Detach(profile string, slot Slot) error {
	return c.update(func(s *state) ([]Change, error) {
		held, err := s.findSlot(profile, slot)
		if err != nil {
			return nil, err
		}
		return hold(profile, held, ""), nil
	})
}

// hold writes config into a slot of a profile. When it is there already nothing
// has changed, and no viewer is to be cut: the operation "has no effect", as the
// WSDL of the media service says of its Remove operations.
func hold(profile string, held *string, config string) []Change {
	if *held == config {
		return nil
	}
	*held = config
	return []Change{{ProfileChanged, profile}}
}

// UseCount is the number of profiles that hold a configuration.
func (c *Camera) UseCount(slot Slot, config string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.state.usedBy(slot, config))
}

// usedBy gives the tokens of the profiles that hold a configuration.
func (s *state) usedBy(slot Slot, config string) []string {
	var all []string
	for i := range s.profiles {
		if held := s.profiles[i].slot(slot); held != nil && *held == config && config != "" {
			all = append(all, s.profiles[i].Token)
		}
	}
	return all
}

// slot is the place of a slot in p, nil when there is no such slot.
func (p *Profile) slot(slot Slot) *string {
	switch slot {
	case SlotVideoSource:
		return &p.VideoSource
	case SlotVideoEncoder:
		return &p.VideoEncoder
	case SlotAudioSource:
		return &p.AudioSource
	case SlotAudioEncoder:
		return &p.AudioEncoder
	case SlotMetadata:
		return &p.Metadata
	}
	return nil
}

func (s *state) findSlot(profile string, slot Slot) (*string, error) {
	i, err := s.findProfile(profile)
	if err != nil {
		return nil, err
	}
	held := s.profiles[i].slot(slot)
	if held == nil {
		return nil, noSlot(slot)
	}
	return held, nil
}

func (s *state) findProfile(token string) (int, error) {
	i := slices.IndexFunc(s.profiles, func(p Profile) bool { return p.Token == token })
	if i < 0 {
		return 0, fmt.Errorf("%w: %s", ErrNoProfile, quote(token))
	}
	return i, nil
}

// tokens are those of the configurations that go into a slot.
func (s *state) tokens(slot Slot) []string {
	switch slot {
	case SlotVideoSource:
		return tokensOf(s.videoSources)
	case SlotVideoEncoder:
		return tokensOf(s.videoEncoders)
	case SlotAudioSource:
		return tokensOf(s.audioSources)
	case SlotAudioEncoder:
		return tokensOf(s.audioEncoders)
	case SlotMetadata:
		return tokensOf(s.metadata)
	}
	return nil
}

// config is a configuration of any kind.
type config interface{ token() string }

func (s SourceConfig) token() string { return s.Token }
func (v VideoEncoder) token() string { return v.Token }
func (a AudioEncoder) token() string { return a.Token }
func (m Metadata) token() string     { return m.Token }

func tokensOf[T config](all []T) []string {
	var tokens []string
	for _, c := range all {
		tokens = append(tokens, c.token())
	}
	return tokens
}

// find gives the configuration of that token, in its place.
func find[T config](all []T, token string) (*T, error) {
	i := slices.Index(tokensOf(all), token)
	if i < 0 {
		return nil, noConfig(token)
	}
	return &all[i], nil
}

// sources are the source configurations of a slot, nil for another slot.
func (s *state) sources(slot Slot) []SourceConfig {
	switch slot {
	case SlotVideoSource:
		return s.videoSources
	case SlotAudioSource:
		return s.audioSources
	}
	return nil
}

// SourceConfigs are the configurations of the video source or of the audio
// source, by the slot they go into.
func (c *Camera) SourceConfigs(slot Slot) []SourceConfig {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.state.sources(slot))
}

// SetSourceConfig renames a source configuration. All else in config has to be
// as it is: the pictures of a clip cannot be cropped.
func (c *Camera) SetSourceConfig(slot Slot, config SourceConfig) error {
	return c.update(func(s *state) ([]Change, error) {
		if slot != SlotVideoSource && slot != SlotAudioSource {
			return nil, noSlot(slot)
		}
		have, err := find(s.sources(slot), config.Token)
		if err != nil {
			return nil, err
		}
		if err := checkLabel(config.Name); err != nil {
			return nil, err
		}
		renamed := *have
		renamed.Name = config.Name
		if config != renamed {
			return nil, fmt.Errorf("%w: source configuration %s: only its name can change", ErrBadSetting, quote(config.Token))
		}
		*have = renamed
		return nil, nil
	})
}

func badToken(token string) error {
	return fmt.Errorf("%w: profile %s: want 1 to 64 characters among the letters, digits, '.', '_' and '-' of ASCII, "+
		"the first a letter or a digit", ErrBadSetting, quote(token))
}

func tooManyProfiles() error {
	return fmt.Errorf("%w: want at most %d", ErrTooManyProfiles, MaxProfiles)
}

func noConfig(token string) error { return fmt.Errorf("%w: %s", ErrNoConfig, quote(token)) }

func noSlot(slot Slot) error { return fmt.Errorf("%w: no slot %d for it", ErrBadSetting, slot) }
