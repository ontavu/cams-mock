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

package media_test

import "testing"

// A profile is created, filled, played, emptied and deleted.
func TestProfile(t *testing.T) {
	l := start(t, withAAC)
	const name = "tt:Name \"a\"\n"
	get := element("GetProfile", "ProfileToken", "profile-1")
	has := func(blocks ...string) {
		t.Helper()
		l.answers(t, get, nest("trt:GetProfileResponse", nest(`trt:Profile fixed="false" token="profile-1"`, append([]string{name}, blocks...)...)))
	}
	for _, request := range []string{element("CreateProfile", "Name", "a"), element("CreateProfile", "Name", "a", "Token", "")} {
		l.answers(t, request, nest("trt:CreateProfileResponse", nest(`trt:Profile fixed="false" token="profile-1"`, name)))
		l.accepts(t, element("DeleteProfile", "ProfileToken", "profile-1"))
		l.refuses(t, get, noProfile)
	}
	l.accepts(t, element("DeleteProfile", "ProfileToken", "mine"))
	l.answers(t, element("CreateProfile", "Name", "a"), nest("trt:CreateProfileResponse", nest(`trt:Profile fixed="false" token="profile-1"`, name)))

	add := func(kind, token string) {
		t.Helper()
		l.accepts(t, element("Add"+kind+"Configuration", "ProfileToken", "profile-1", "ConfigurationToken", token))
	}
	remove := func(kind string) {
		t.Helper()
		l.accepts(t, element("Remove"+kind+"Configuration", "ProfileToken", "profile-1"))
	}
	// The one more that uses each is this one.
	source := "tt:VideoSourceConfiguration" + put(t, videoSource, `UseCount "3"`, `UseCount "4"`)
	sound := "tt:AudioSourceConfiguration" + put(t, audioSource, `UseCount "3"`, `UseCount "4"`)
	encoder := "tt:VideoEncoderConfiguration" + put(t, subEncoder, `UseCount "1"`, `UseCount "2"`)
	soundEncoder := "tt:AudioEncoderConfiguration" + put(t, audioEncoder, `UseCount "3"`, `UseCount "4"`)
	objects := "tt:MetadataConfiguration" + put(t, metadata, `UseCount "3"`, `UseCount "4"`)
	add("Metadata", "metadata")
	has(objects)
	add("AudioEncoder", "audio-encoder")
	add("VideoEncoder", "video-encoder-1")
	add("VideoEncoder", "video-encoder-2") // in the place of the first
	has(encoder, soundEncoder, objects)
	add("AudioSource", "audio-source")
	add("VideoSource", "video-source")
	has(source, sound, encoder, soundEncoder, objects)

	remove("VideoSource")
	has(sound, encoder, soundEncoder, objects)
	remove("AudioEncoder")
	has(sound, encoder, objects)
	remove("VideoEncoder")
	has(sound, objects)
	remove("AudioSource")
	has(objects)
	remove("Metadata")
	has()
	// What no profile holds is used by none.
	l.accepts(t, element("RemoveVideoEncoderConfiguration", "ProfileToken", "main"))
	l.answers(t, element("GetVideoEncoderConfiguration", "ConfigurationToken", "video-encoder-1"),
		nest("trt:GetVideoEncoderConfigurationResponse", "trt:Configuration"+put(t, mainEncoder, `UseCount "1"`, `UseCount "0"`)))

	// What is not there is removed without a word, and nobody is told: Media 5.2.13.
	l.changes = nil
	for _, kind := range []string{"VideoSource", "VideoEncoder", "AudioSource", "AudioEncoder", "Metadata"} {
		remove(kind)
	}
	if len(l.changes) > 0 {
		t.Errorf("nothing is removed, and the changes are %v", l.changes)
	}
}

// The options are the same for all: any configuration goes into any profile.
func TestOptions(t *testing.T) {
	l := start(t, withAAC)
	all := exchanges()
	for kind, tokens := range map[string][]string{
		"VideoSource": {"video-source"}, "VideoEncoder": {"video-encoder-1", "video-encoder-2", "video-encoder-3"},
		"AudioSource": {"audio-source"}, "AudioEncoder": {"audio-encoder"}, "Metadata": {"metadata"},
	} {
		name := "Get" + kind + "ConfigurationOptions"
		l.answers(t, "<trt:"+name+"/>", all[name].tree)
		l.answers(t, element(name, "ProfileToken", "mine"), all[name].tree)
		// A token that is empty is none: some clients send all that the schema has.
		l.answers(t, element(name, "ConfigurationToken", "", "ProfileToken", " "), all[name].tree)
		l.answers(t, element(name, "ConfigurationToken", " ", "ProfileToken", "mine"), all[name].tree)
		for _, token := range tokens {
			l.answers(t, element(name, "ConfigurationToken", token), all[name].tree)
			l.answers(t, element(name, "ConfigurationToken", token, "ProfileToken", "mjpeg"), all[name].tree)
		}
	}
}
