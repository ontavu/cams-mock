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

package main

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/ontavu/cams-mock/internal/config"
	"github.com/ontavu/cams-mock/internal/events"
	"github.com/ontavu/cams-mock/internal/media"
	"github.com/ontavu/cams-mock/internal/soap"
	"github.com/ontavu/cams-mock/internal/stream"
	"github.com/ontavu/cams-mock/internal/web"
)

// document is what a user reads to write the configuration file.
const document = "../../docs/configuration.md"

// Every JSON example of the document is taken as serve takes a file, up to the ports, so
// that the document cannot drift from what the program takes. The files of a clip in an
// example are not there: built-in ones stand in for them, so no profile of the document
// is checked against the pictures of a user's file.
func TestDocumentExamples(t *testing.T) {
	data, err := os.ReadFile(document)
	if err != nil {
		t.Fatal(err)
	}
	all, err := examples(string(data))
	if err != nil {
		t.Fatalf("%s: %v", document, err)
	}
	for _, e := range all {
		t.Run(fmt.Sprintf("line %d", e.line), func(t *testing.T) {
			cfg := configure(t, e.text) // config.Load
			for name, paths := range cfg.Clips {
				cfg.Clips[name] = standIns(t, paths)
			}
			library, err := media.NewLibrary(cfg.Clips)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := policiesOf(cfg); err != nil {
				t.Fatal(err)
			}
			host, err := hostOf(cfg.Interface)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range cfg.Cameras {
				if _, err := newSource(cfg, c, host, library); err != nil {
					t.Error(err)
				}
			}
		})
	}
}

// The limits that the document tells of are those of the program: all of them, and no other.
func TestDocumentLimits(t *testing.T) {
	data, err := os.ReadFile(document)
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(data), "\n## Limits\n")
	section, _, _ = strings.Cut(section, "\n## ")
	got := map[string]int{}
	for _, row := range regexp.MustCompile(`(?m)^\| ([^|]+) \| (\d+) \|`).FindAllStringSubmatch(section, -1) {
		if got[row[1]], err = strconv.Atoi(row[2]); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]int{
		"cameras of a process":                    config.MaxCameras,
		"viewers of a camera":                     stream.MaxSessionsPerCamera,
		"viewers in all":                          stream.MaxSessions,
		"RTSP connections in all":                 stream.MaxConnections,
		"RTSP connections without a login":        stream.MaxNewcomers,
		"web connections to a camera":             web.MaxConnectionsPerServer,
		"web connections in all":                  web.MaxConnections,
		"subscriptions to the events of a camera": events.MaxSubscriptions,
		"events kept for a subscription":          events.MaxQueued,
		"KB in an ONVIF request":                  soap.MaxBody >> 10,
	}
	if !maps.Equal(got, want) {
		t.Errorf("%s has the limits %v, want %v", document, got, want)
	}
}

// standIns gives built-in files in place of those of a clip of an example: as many, and
// another one for each other path. An empty path stays, for serve refuses it.
func standIns(t *testing.T, paths []string) []string {
	t.Helper()
	// No two of one codec and size, which a clip may not have.
	left := []string{"bars-h264-720p.mp4", "bars-h264-360p.mp4", "bars-h265-360p.mp4", "bars-mjpeg-360p.mp4"}
	given := map[string]string{"": ""}
	files := make([]string, len(paths))
	for i, path := range paths {
		if _, ok := given[path]; !ok {
			if len(left) == 0 {
				t.Fatalf("a clip of the files %q: there are not so many built-in ones to stand in for them", paths)
			}
			given[path], left = filepath.Join(clips, left[0]), left[1:]
		}
		files[i] = given[path]
	}
	return files
}

// example is a block of JSON in a Markdown document.
type example struct {
	line int // of the fence that opens it
	text string
}

// examples gives the JSON blocks of a Markdown document, one at least. So that no example
// escapes, it refuses a block of anything else, a fence of ~~~, and a block of code by
// its indentation.
func examples(document string) ([]example, error) {
	var all []example
	var block []string
	var previous string // the line before, without the spaces around it
	opened := 0         // the line of the fence, 0 outside a block
	for i, line := range strings.Split(document, "\n") {
		trimmed := strings.TrimSpace(line)
		language, fence := strings.CutPrefix(trimmed, "```")
		switch {
		case fence && opened == 0:
			if language != "json" {
				return nil, fmt.Errorf("line %d: a block of %q: want json, which is tried here", i+1, language)
			}
			opened, block = i+1, nil
		case fence:
			all = append(all, example{line: opened, text: strings.Join(block, "\n")})
			opened = 0
		case opened != 0:
			block = append(block, line)
		case strings.HasPrefix(trimmed, "~~~"):
			return nil, fmt.Errorf("line %d: a fence of ~~~: want ```json", i+1)
		case trimmed != "" && indented(line) && (previous == "" || strings.HasPrefix(previous, "#") || strings.HasPrefix(previous, "```")):
			// Indented text goes on with the line before when there is one to go on with.
			// After a blank line, a heading or a block, Markdown takes it for code.
			return nil, fmt.Errorf("line %d: an indented line that starts a block: want ```json", i+1)
		}
		previous = trimmed
	}
	switch {
	case opened != 0:
		return nil, fmt.Errorf("line %d: the block is not closed", opened)
	case len(all) == 0:
		return nil, errors.New("no block of json, want one example at least")
	}
	return all, nil
}

// indented tells a line that starts with four spaces or more, or with a tab.
func indented(line string) bool {
	return strings.HasPrefix(line, "    ") || strings.HasPrefix(strings.TrimLeft(line, " "), "\t")
}

// What the reader of the document lets pass, and what it refuses.
func TestExamples(t *testing.T) {
	const good = "```json\n{}\n```\n"
	for name, tc := range map[string]struct {
		document string
		says     string // "" for a document that passes
	}{
		"one example":                    {document: good},
		"an item of a list that goes on": {document: good + "- a:\n  - b, which\n    goes on\n"},
		"an indented fence":              {document: "- a:\n\n    ```json\n    {}\n    ```\n"},
		"no example":                     {document: "# Title\n", says: "no block of json"},
		"a block of text":                {document: good + "```text\n{}\n```\n", says: `a block of "text"`},
		"a block of no language":         {document: good + "```\n{}\n```\n", says: `a block of ""`},
		"a fence of four":                {document: good + "````json\n{}\n````\n", says: "a block of \"`json\""},
		"not closed":                     {document: good + "```json\n{}\n", says: "line 4: the block is not closed"},
		"tildes":                         {document: good + "~~~json\n{}\n~~~\n", says: "line 4: a fence of ~~~"},
		"indented":                       {document: good + "\n    {}\n", says: "line 5: an indented line"},
		"indented by a tab":              {document: good + "\n\t{}\n", says: "line 5: an indented line"},
		"indented under a heading":       {document: good + "## A\n    {}\n", says: "line 5: an indented line"},
		"indented after a block":         {document: good + "    {}\n", says: "line 4: an indented line"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := examples(tc.document)
			switch {
			case tc.says == "":
				if err != nil {
					t.Fatal(err)
				}
			case err == nil || !strings.Contains(err.Error(), tc.says):
				t.Fatalf("got the error %v, want one that says %q", err, tc.says)
			}
		})
	}
}
