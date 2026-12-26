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

package soap

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/beevik/etree"
)

// whiteSpace is that of XML 1.0, section 2.3.
const whiteSpace = " \t\r\n"

// Text is the text of the element at path below e, without the white space
// around it, and "" when there is no such element. The path is of local names, as
// in Configuration/Name: the prefixes are the client's to choose, and etree would
// compare them as they are written.
func Text(e *etree.Element, path string) string {
	found := e.FindElement(path)
	if found == nil {
		return ""
	}
	return textOf(found)
}

// Bool is the xs:boolean at path below e, a path as that of Text, and whether
// there is one. Its error is a *Fault.
func Bool(e *etree.Element, path string) (value, present bool, err error) {
	found := e.FindElement(path)
	if found == nil {
		return false, false, nil
	}
	value, ok := parseBool(found.Text())
	if !ok {
		return false, true, invalidArgs("%s is %.*q, want true or false", path, maxQuoted, found.Text())
	}
	return value, true, nil
}

// parseBool reads an xs:boolean, XML Schema part 2 section 3.2.2.
func parseBool(s string) (value, ok bool) {
	switch strings.Trim(s, whiteSpace) {
	case "true", "1":
		return true, true
	case "false", "0":
		return false, true
	default:
		return false, false
	}
}

// durationPattern is the form of an xs:duration, XML Schema part 2 section
// 3.2.6: the sign, the years, months, days, hours, minutes and seconds, and the
// fraction of a second. It lets through a P or a T with nothing after it.
var durationPattern = regexp.MustCompile(
	`^(-)?P(?:([0-9]+)Y)?(?:([0-9]+)M)?(?:([0-9]+)D)?(?:T(?:([0-9]+)H)?(?:([0-9]+)M)?(?:([0-9]+)(?:\.([0-9]+))?S)?)?$`)

// Duration reads an xs:duration. Years and months, whose length varies, are
// refused unless there are none of them, as in P0Y0M0DT0H1M0S. What is shorter
// than a nanosecond is cut. Its error is a *Fault.
func Duration(s string) (time.Duration, error) {
	parts := durationPattern.FindStringSubmatch(s)
	if parts == nil || strings.HasSuffix(s, "P") || strings.HasSuffix(s, "T") {
		return 0, invalidArgs("%.*q is not a duration, as PT1M30S", maxQuoted, s)
	}
	sign, years, months, fraction := parts[1], parts[2], parts[3], parts[8]
	if strings.Trim(years+months, "0") != "" {
		return 0, invalidArgs("the duration %.*q is in years or months: want days, hours, minutes and seconds", maxQuoted, s)
	}
	// Without a sign up to the end: the shortest time.Duration has no opposite.
	limit := uint64(math.MaxInt64)
	if sign != "" {
		limit++
	}
	total := uint64(0)
	for _, part := range []struct {
		digits string
		unit   time.Duration
	}{
		{parts[4], 24 * time.Hour},
		{parts[5], time.Hour},
		{parts[6], time.Minute},
		{parts[7], time.Second},
		{(fraction + "000000000")[:9], time.Nanosecond},
	} {
		if part.digits == "" {
			continue
		}
		n, err := strconv.ParseUint(part.digits, 10, 64)
		if err != nil || n > (limit-total)/uint64(part.unit) {
			return 0, invalidArgs("the duration %.*q is too long: want at most 292 years", maxQuoted, s)
		}
		total += n * uint64(part.unit)
	}
	if sign != "" {
		return -time.Duration(total), nil
	}
	return time.Duration(total), nil
}

// FormatDuration writes d as an xs:duration, which Duration reads as d again.
func FormatDuration(d time.Duration) string {
	sign, left := "", uint64(d)
	if d < 0 {
		sign, left = "-", -left
	}
	take := func(unit time.Duration) uint64 {
		n := left / uint64(unit)
		left %= uint64(unit)
		return n
	}
	var b strings.Builder
	b.WriteString(sign + "PT")
	if hours := take(time.Hour); hours > 0 {
		fmt.Fprintf(&b, "%dH", hours)
	}
	if minutes := take(time.Minute); minutes > 0 {
		fmt.Fprintf(&b, "%dM", minutes)
	}
	if left > 0 || d == 0 {
		seconds := take(time.Second)
		text := strings.TrimRight(fmt.Sprintf("%d.%09d", seconds, left), "0")
		b.WriteString(strings.TrimSuffix(text, ".") + "S")
	}
	return b.String()
}
