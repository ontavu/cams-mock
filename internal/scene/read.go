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
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// The fields of a policy are read one by one from their JSON, rather than by
// encoding/json into their types: its errors name the types of the program, and
// not what the user has to write.

// readObject reads an object into spec, a struct whose fields are all
// json.RawMessage, and which has every field there may be.
func readObject(raw json.RawMessage, spec any, fields string) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	err := d.Decode(spec)
	var notAnObject *json.UnmarshalTypeError
	switch {
	case errors.As(err, &notAnObject):
		return fmt.Errorf("%s: want an object with %s", show(raw), fields)
	case err != nil:
		return fmt.Errorf("%w: want an object with %s", err, fields)
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return errors.New("something follows its JSON value")
	}
	return nil
}

// item is an element of a list, with its place in it, from 1.
type item struct {
	place int
	raw   json.RawMessage
}

// readList leaves out the nulls, which have a place all the same. It tells whether
// raw is a list, and takes one that is not given as empty.
func readList(raw json.RawMessage) (items []item, ok bool) {
	if !given(raw) {
		return nil, true
	}
	var all []json.RawMessage
	if err := json.Unmarshal(raw, &all); err != nil {
		return nil, false
	}
	for i, raw := range all {
		if given(raw) {
			items = append(items, item{i + 1, raw})
		}
	}
	return items, true
}

// readText tells whether raw is a string.
func readText(raw json.RawMessage) (text string, ok bool) {
	err := json.Unmarshal(raw, &text)
	return text, err == nil
}

func readDuration(key string, raw json.RawMessage, least, most time.Duration) (time.Duration, error) {
	text, _ := readText(raw) // "" is no duration either
	d, err := time.ParseDuration(text)
	if err != nil || d < least || d > most || d%time.Millisecond != 0 {
		return 0, fmt.Errorf(`%s %s: want a duration as "3s", from %v to %v, in whole milliseconds`,
			key, show(raw), least, most)
	}
	return d, nil
}

// given tells whether a field is there, and not null.
func given(raw json.RawMessage) bool { return len(raw) > 0 && string(raw) != "null" }

// show is what an error quotes of a value: on one line, and not too long.
func show(raw json.RawMessage) string {
	return fmt.Sprintf("%.64s", strings.Join(strings.Fields(string(raw)), " "))
}
