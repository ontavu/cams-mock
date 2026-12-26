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
package scene

import (
	_ "embed" // for the policies
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"
)

// builtinFile has the policies built in, written as in the configuration file, for
// a user to copy one and change it.
//
//go:embed builtin.json
var builtinFile []byte

// builtins reads the policies built in. It panics on a mistake in builtin.json,
// which is ours and which no user can make: a test reads every one of them.
func builtins() map[string]json.RawMessage {
	var file struct {
		Policies map[string]json.RawMessage `json:"policies"`
	}
	if err := json.Unmarshal(builtinFile, &file); err != nil {
		panic(fmt.Sprintf("builtin.json: %v", err))
	}
	return file.Policies
}

// Builtins gives the names of the policies built in, sorted.
func Builtins() []string { return slices.Sorted(maps.Keys(builtins())) }

// Builtin gives a policy built in, if there is one of that name. Its hours are
// those of zone, UTC if nil.
func Builtin(name string, zone *time.Location) (*Policy, bool) {
	raw, ok := builtins()[name]
	if !ok {
		return nil, false
	}
	p, err := parse(name, raw, zone)
	if err != nil {
		panic(fmt.Sprintf("builtin.json: %v", err)) // as in builtins
	}
	return p, true
}
