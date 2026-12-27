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

package config_test

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ontavu/cams-mock/internal/media"
	"github.com/ontavu/cams-mock/internal/scene"
)

// document is what a user reads to write the configuration file.
const document = "../../docs/configuration.md"

// Every JSON example of the document is loaded as serve loads a file, so that the
// document cannot drift from what the program takes. What Load leaves to serve is
// looked at too: the policies, and the names that cameras take. The files of a clip
// are not there, and are not read.
func TestDocumentExamples(t *testing.T) {
	library, err := media.NewLibrary(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range examples(t, document) {
		t.Run(fmt.Sprintf("line %d", e.line), func(t *testing.T) {
			opts := options()
			opts.File = writeFile(t, e.text)
			cfg := load(t, opts)

			for name, raw := range cfg.Policies {
				if _, err := scene.Parse(name, raw, cfg.Zone); err != nil {
					t.Error(err)
				}
			}
			for _, c := range cfg.Cameras {
				if _, own := cfg.Policies[c.Events]; !own && !slices.Contains(scene.Builtins(), c.Events) {
					t.Errorf("camera %q: there is no event policy %q", c.Name, c.Events)
				}
				if _, own := cfg.Clips[c.Clip]; !own && !slices.Contains(library.Names(), c.Clip) {
					t.Errorf("camera %q: there is no clip %q", c.Name, c.Clip)
				}
			}
		})
	}
}

// example is a block of JSON in a Markdown document.
type example struct {
	line int // of the fence that opens it
	text string
}

// examples gives the JSON blocks of a Markdown document, one at least. A block that
// is neither json nor text is refused, so that no example escapes by its fence.
func examples(t *testing.T, path string) []example {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var all []example
	var language string
	var block []string
	opened := 0 // the line of the fence, 0 outside a block
	for i, line := range strings.Split(string(data), "\n") {
		after, fence := strings.CutPrefix(strings.TrimSpace(line), "```")
		switch {
		case fence && opened == 0:
			if after != "json" && after != "text" {
				t.Fatalf("%s:%d: a block of %q: want json, which is loaded here, or text", path, i+1, after)
			}
			language, opened, block = after, i+1, nil
		case fence:
			if language == "json" {
				all = append(all, example{line: opened, text: strings.Join(block, "\n")})
			}
			opened = 0
		case opened != 0:
			block = append(block, line)
		}
	}
	switch {
	case opened != 0:
		t.Fatalf("%s:%d: the block is not closed", path, opened)
	case len(all) == 0:
		t.Fatalf("%s: no block of json, want one example at least", path)
	}
	return all
}
