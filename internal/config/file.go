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
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode"
)

// maxFileSize bounds the configuration file, which names clips and holds none.
const maxFileSize = 1 << 20

// fileContent is the JSON file of --config.
type fileContent struct {
	Clips    map[string][]string        `json:"clips"`
	Policies map[string]json.RawMessage `json:"policies"`
	Cameras  []cameraSpec               `json:"cameras"`
}

// readFile reads the file at path: one JSON object, with no field unknown and
// no key twice in any object of it.
func readFile(path string) (content fileContent, err error) {
	f, err := os.Open(path)
	if err != nil {
		return content, fmt.Errorf("%w: %w", ErrBadFile, err)
	}
	defer func() {
		if cerr := f.Close(); cerr != nil {
			err = errors.Join(err, fmt.Errorf("%w: close: %w", ErrBadFile, cerr))
		}
	}()

	// One byte more than allowed, to tell a file too large from one just full.
	data, err := io.ReadAll(io.LimitReader(f, maxFileSize+1))
	if err != nil {
		return content, fmt.Errorf("%w: read: %w", ErrBadFile, err)
	}
	if len(data) > maxFileSize {
		return content, fmt.Errorf("%w: it is over %d bytes", ErrBadFile, maxFileSize)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&content); err != nil {
		return content, fmt.Errorf("%w: %w", ErrBadFile, err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return content, fmt.Errorf("%w: something follows its JSON value", ErrBadFile)
	}
	// Decode accepts null for a struct, and leaves it as it was.
	if string(bytes.TrimSpace(data)) == "null" {
		return content, fmt.Errorf("%w: it holds null, want one JSON object", ErrBadFile)
	}
	tokens := json.NewDecoder(bytes.NewReader(data))
	tokens.UseNumber() // a policy may hold a number that no float64 does
	if err := checkKeys(tokens); err != nil {
		return content, fmt.Errorf("%w: %w", ErrBadFile, err)
	}
	return content, nil
}

// checkKeys reads the next value of d, and refuses an object in it that holds a
// key twice: encoding/json merges the second value into the first, so that one
// camera takes what was written for another. It matches a field in any letter
// case, so keys that differ in case only are one key. d reads what Decode has
// accepted, which bounds the depth of the recursion.
func checkKeys(d *json.Decoder) error {
	token, err := d.Token()
	if err != nil {
		return fmt.Errorf("read a token: %w", err)
	}
	open, ok := token.(json.Delim)
	if !ok {
		return nil // neither an object nor an array
	}
	seen := map[string]bool{}
	for d.More() {
		if open == '{' {
			token, err := d.Token()
			if err != nil {
				return fmt.Errorf("read a key: %w", err)
			}
			key, _ := token.(string) // what a key of valid JSON is
			folded := strings.Map(foldRune, key)
			if seen[folded] {
				return fmt.Errorf("the key %q is given twice in one object, letter case aside", key)
			}
			seen[folded] = true
		}
		if err := checkKeys(d); err != nil {
			return err
		}
	}
	if _, err := d.Token(); err != nil { // the closing } or ]
		return fmt.Errorf("read a token: %w", err)
	}
	return nil
}

// foldRune gives one rune for all those that strings.EqualFold holds equal,
// which is how encoding/json matches a key to a field.
func foldRune(r rune) rune {
	for {
		next := unicode.SimpleFold(r)
		if next <= r {
			return next
		}
		r = next
	}
}
