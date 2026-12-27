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

package camera_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/ontavu/cams-mock/internal/camera"
)

const (
	lyon  = "onvif://www.onvif.org/location/city/lyon"
	paris = "onvif://www.onvif.org/location/city/paris"
	urn   = "urn:uuid:0f0e0d0c-0b0a-4908-8706-3f12abcdef01"
)

var fixed = []string{
	"onvif://www.onvif.org/Profile/Streaming",
	"onvif://www.onvif.org/hardware/cams-mock",
	"onvif://www.onvif.org/name/lab-1",
	"onvif://www.onvif.org/type/video_encoder",
}

func TestScopes(t *testing.T) {
	c := newCamera(t)
	seen := watch(c)
	version := uint32(1)
	want := func(changed bool, configurable ...string) {
		t.Helper()
		var all []camera.Scope
		for _, uri := range fixed {
			all = append(all, camera.Scope{URI: uri, Fixed: true})
		}
		for _, uri := range configurable {
			all = append(all, camera.Scope{URI: uri})
		}
		if got := c.Scopes(); !slices.Equal(got, all) {
			t.Errorf("Scopes() = %v, want %v", got, all)
		}
		if changed {
			version++
			seen.want(t, scopesChanged)
		} else {
			seen.want(t)
		}
		if got := c.MetadataVersion(); got != version {
			t.Errorf("MetadataVersion() = %d, want %d", got, version)
		}
	}
	want(false)

	must(t, c.AddScopes([]string{paris, urn, paris}))
	want(true, paris, urn)
	must(t, c.AddScopes([]string{urn, fixed[2], paris})) // nothing new
	want(false, paris, urn)
	must(t, c.AddScopes([]string{fixed[0], urn, lyon}))
	want(true, paris, urn, lyon)

	// What a client read, it may send back whole.
	must(t, c.SetScopes(append(slices.Clone(fixed), paris, urn, lyon, lyon)))
	want(false, paris, urn, lyon)
	must(t, c.SetScopes([]string{lyon, paris, urn})) // the same set
	want(false, paris, urn, lyon)
	must(t, c.SetScopes([]string{lyon, urn, lyon, fixed[1]}))
	want(true, lyon, urn)
	must(t, c.SetScopes([]string{lyon, paris})) // as many, and another
	want(true, lyon, paris)
	must(t, c.AddScopes([]string{urn}))
	want(true, lyon, paris, urn)

	before := snapshot(t, c)
	for _, tc := range []struct {
		name string
		uris []string
		want error
		says string
	}{
		{"a fixed one", []string{lyon, fixed[3]}, camera.ErrFixedScope, fixed[3]},
		{"one that is not there", []string{lyon, "urn:other"}, camera.ErrNoScope, "urn:other"},
		{"one twice", []string{lyon, lyon}, camera.ErrNoScope, lyon},
	} {
		refused(t, c, before, c.RemoveScopes(tc.uris), tc.want, tc.says)
	}
	refused(t, c, before, c.AddScopes([]string{"urn:new", "not absolute"}), camera.ErrBadSetting)
	refused(t, c, before, c.SetScopes([]string{"urn:new", ""}), camera.ErrBadSetting)
	want(false, lyon, paris, urn)

	must(t, c.RemoveScopes([]string{urn, lyon}))
	want(true, paris)
	must(t, c.RemoveScopes(nil))
	must(t, c.AddScopes(nil))
	want(false, paris)
	must(t, c.SetScopes(nil))
	want(true)
}

func TestScopes_Limit(t *testing.T) {
	many := func(n int) []string {
		all := make([]string, n)
		for i := range all {
			all[i] = fmt.Sprintf("urn:%d", i)
		}
		return all
	}
	c := newCamera(t)
	before := snapshot(t, c)
	refused(t, c, before, c.SetScopes(many(33)), camera.ErrTooManyScopes, "32")
	refused(t, c, before, c.AddScopes(many(33)), camera.ErrTooManyScopes, "32")
	// Only those that are left count: not the fixed ones, nor one given twice.
	must(t, c.SetScopes(slices.Concat(fixed, many(32), many(32))))
	before = snapshot(t, c)
	refused(t, c, before, c.AddScopes([]string{"urn:33"}), camera.ErrTooManyScopes, "32")
	must(t, c.SetScopes([]string{lyon}))
	must(t, c.AddScopes(many(31)))
}

func TestScopes_URI(t *testing.T) {
	c := newCamera(t)
	for _, uri := range []string{
		"http://example.com/a%20b?c#d",
		"urn:a",
		"onvif://www.onvif.org/name/Entr%C3%A9e",
		"onvif://www.onvif.org/name/Entrée",
		"x:" + strings.Repeat("a", 254),
	} {
		if err := c.SetScopes([]string{uri}); err != nil {
			t.Errorf("SetScopes(%q) = %v", uri, err)
		}
	}
	before := snapshot(t, c)
	for _, uri := range []string{
		"",
		"lyon",
		"/location/lyon",
		"//www.onvif.org/location",
		"onvif://www.onvif.org/a b",
		"onvif://www.onvif.org/a ",
		" onvif://www.onvif.org/a",
		"onvif://www.onvif.org/a\nb",
		"onvif://www.onvif.org/a\x00",
		"onvif://www.onvif.org/a\u00a0b", // a no-break space
		"onvif://www.onvif.org/a\u2003b", // an em space
		"onvif://www.onvif.org/a\u0085b", // a line break past ASCII
		"onvif://www.onvif.org/a\u0081b", // a control character past ASCII
		"onvif://www.onvif.org/%zz",
		"onvif://www.onvif.org/\xff",
		"x:" + strings.Repeat("a", 255),
	} {
		refused(t, c, before, c.SetScopes([]string{uri}), camera.ErrBadSetting, "scope")
	}
}

// Who announces the camera is told when its mode changes, and finds the new one.
func TestSetDiscoverable(t *testing.T) {
	c := newCamera(t)
	var told []bool
	c.OnChange(func(change camera.Change) {
		if change != discoveryChanged {
			t.Errorf("told of %v", change)
		}
		told = append(told, c.Discoverable())
	})
	for _, on := range []bool{true, false, false, true, true, false} {
		c.SetDiscoverable(on)
		if got := c.Discoverable(); got != on {
			t.Errorf("Discoverable() = %v after SetDiscoverable(%v)", got, on)
		}
	}
	if want := []bool{false, true, false}; !slices.Equal(told, want) {
		t.Errorf("told of the modes %v, want %v: each that is another than before", told, want)
	}
	if got := c.MetadataVersion(); got != 1 {
		t.Errorf("MetadataVersion() = %d, want 1: the scopes are the same", got)
	}
}

// Whatever a client sends, the list of a ProbeMatch reads back as it was: the
// scopes separated by spaces.
func FuzzScope(f *testing.F) {
	for _, uri := range append(slices.Clone(fixed),
		lyon, urn, "", "a b:c", "x:\u2003", "x:%zz", "x:\x7f", "http://[::1]:80/é") {
		f.Add(uri)
	}
	c := newCamera(f)
	f.Fuzz(func(t *testing.T, uri string) {
		if err := c.SetScopes([]string{uri}); err != nil {
			return
		}
		var all []string
		for _, s := range c.Scopes() {
			all = append(all, s.URI)
		}
		if got := strings.Fields(strings.Join(all, " ")); !slices.Equal(got, all) {
			t.Fatalf("%q reads back as %q", all, got)
		}
		want := fixed
		if !slices.Contains(fixed, uri) {
			want = append(slices.Clone(fixed), uri)
		}
		if !slices.Equal(all, want) {
			t.Fatalf("Scopes() = %q, want %q", all, want)
		}
		if len(uri) > 256 || !utf8.ValidString(uri) || strings.ContainsFunc(uri, unicode.IsControl) {
			t.Fatalf("SetScopes(%q) was accepted", uri)
		}
	})
}
