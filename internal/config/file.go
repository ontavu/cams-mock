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
)

// maxFileSize bounds the configuration file, which names clips and holds none.
const maxFileSize = 1 << 20

// fileContent is the JSON file of --config.
type fileContent struct {
	Clips    map[string][]string        `json:"clips"`
	Policies map[string]json.RawMessage `json:"policies"`
	Cameras  []cameraSpec               `json:"cameras"`
}

// readFile reads the file at path: one JSON object, with no field unknown.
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
	return content, nil
}
