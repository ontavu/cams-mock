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

package soap_test

import (
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/beevik/etree"
	"github.com/ontavu/cams-mock/internal/soap"
)

// element reads a fixture and gives its root.
func element(t testing.TB, text string) *etree.Element {
	t.Helper()
	doc := etree.NewDocument()
	if err := doc.ReadFromString(text); err != nil {
		t.Fatalf("read %s: %v", text, err)
	}
	return doc.Root()
}

// invalidArgs fails the test unless err is the fault of a value of the wrong
// type, table 5 of ONVIF Core section 5.11.2.2.
func invalidArgs(t testing.TB, err error) {
	t.Helper()
	var fault *soap.Fault
	if !errors.As(err, &fault) {
		t.Fatalf("error is %v, want a *Fault", err)
	}
	if fault.Receiver || !reflect.DeepEqual(fault.Subcodes, []string{"ter:InvalidArgs"}) {
		t.Errorf("fault is %v, want s:Sender ter:InvalidArgs", fault)
	}
}

func TestText(t *testing.T) {
	const request = `<a:Set xmlns:a="urn:a" xmlns:b="urn:b" xmlns="urn:c">
		<a:Configuration token="x">
			<b:Name>  front
				door	</b:Name>
			<Name>second</Name>
			<b:Lines>&#13;&#10; x &#13;</b:Lines>
			<b:Empty/>
			<b:Blank> </b:Blank>
			<b:Space>` + "\u00a0 x \u0085" + `</b:Space>
			<b:Escaped>a &lt; b &amp; c</b:Escaped>
			<b:Raw><![CDATA[ <x> ]]></b:Raw>
			<b:Split>ad<!-- not here -->min</b:Split>
		</a:Configuration>
	</a:Set>`
	for path, want := range map[string]string{
		"Configuration/Name":    "front\n\t\t\t\tdoor",
		"Configuration/Lines":   "x",
		"Configuration/Empty":   "",
		"Configuration/Blank":   "",
		"Configuration/Space":   "\u00a0 x \u0085", // white space, but not that of XML
		"Configuration/Escaped": "a < b & c",
		"Configuration/Raw":     "<x>",
		"Configuration/Split":   "admin",
		"Configuration/Absent":  "",
		"Name":                  "", // not a child of the root
		"Absent/Name":           "",
	} {
		t.Run(path, func(t *testing.T) {
			if got := soap.Text(element(t, request), path); got != want {
				t.Errorf("Text is %q, want %q", got, want)
			}
		})
	}
}

func TestBool(t *testing.T) {
	for text, want := range map[string]bool{"true": true, "1": true, "false": false, "0": false, "\n true\t": true} {
		value, present, err := soap.Bool(element(t, "<r><x:On xmlns:x='urn:x'>"+text+"</x:On></r>"), "On")
		if value != want || !present || err != nil {
			t.Errorf("%q gives %v, %v, %v, want %v", text, value, present, err, want)
		}
	}
	if value, present, err := soap.Bool(element(t, "<r/>"), "On"); value || present || err != nil {
		t.Errorf("an absent element gives %v, %v, %v", value, present, err)
	}
	for _, text := range []string{"", " ", "True", "TRUE", "yes", "2", "01", "true false", "\u00a0true", strings.Repeat("x", 9999)} {
		value, _, err := soap.Bool(element(t, "<r><On>"+text+"</On></r>"), "On")
		if value {
			t.Errorf("%.20q is true", text)
		}
		invalidArgs(t, err)
		if len(err.Error()) > 200 {
			t.Errorf("the error has %d bytes", len(err.Error()))
		}
	}
}

const day = 24 * time.Hour

func TestDuration(t *testing.T) {
	for text, want := range map[string]time.Duration{
		"PT0S":                                   0,
		"-PT0S":                                  0,
		"P0D":                                    0,
		"PT1S":                                   time.Second,
		"PT60S":                                  time.Minute,
		"PT1M":                                   time.Minute,
		"PT1H":                                   time.Hour,
		"P1D":                                    day,
		"P1DT2H3M4.5S":                           day + 2*time.Hour + 3*time.Minute + 4500*time.Millisecond,
		"-P1DT1S":                                -day - time.Second,
		"P0Y0M0DT0H1M0S":                         time.Minute, // as some clients write a minute
		"P00Y000MT1S":                            time.Second,
		"PT0.000000001S":                         1,
		"PT1.9999999999S":                        1999999999, // cut, not rounded
		"PT0.1S":                                 100 * time.Millisecond,
		"PT0000000000000000000000000000001S":     time.Second,
		"PT2562047H47M16.854775807S":             math.MaxInt64,
		"P106751DT23H47M16.854775807S":           math.MaxInt64,
		"-P106751DT23H47M16.854775808S":          math.MinInt64,
		"PT0." + strings.Repeat("0", 500) + "9S": 0,
	} {
		got, err := soap.Duration(text)
		if err != nil || got != want {
			t.Errorf("%.60q gives %v, %v, want %v", text, got, err, want)
		}
	}
}

func TestDuration_Refused(t *testing.T) {
	for _, text := range []string{
		"", "P", "PT", "-P", "-PT", "P1DT", "1S", "T1S", "PT1", "P1S", "P1H", "PT1D", "PT1S1M", "PT1M1M",
		"PT.5S", "PT1.S", "PT1.5M", "PT-1S", "+PT1S", "--PT1S", "pt1s", " PT1S", "PT1S\n", "PT1 S", "PT1,5S", "PT١S", "P1W",
		"P1Y", "P1M", "P0Y1M", "P1Y0M0D", "P0000001Y",
		// Beyond a time.Duration, each in its own way.
		"PT2562047H47M16.854775808S", "-P106751DT23H47M16.854775809S", "P106752D", "PT9223372037S",
		"PT2562047H48M", "PT18446744073709551615S", "PT18446744073709551616S", "PT5124095H34M33.709551616S",
		strings.Repeat("x", 9999), "PT" + strings.Repeat("9", 9999) + "S", "P" + strings.Repeat("9", 9999) + "Y",
	} {
		got, err := soap.Duration(text)
		if err == nil {
			t.Errorf("%.60q gives %v, want an error", text, got)
			continue
		}
		invalidArgs(t, err)
		if len(err.Error()) > 300 {
			t.Errorf("the error for %.20q has %d bytes", text, len(err.Error()))
		}
	}
}

func TestFormatDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0:                                      "PT0S",
		time.Second:                            "PT1S",
		time.Minute:                            "PT1M",
		time.Hour:                              "PT1H",
		day:                                    "PT24H",
		time.Hour + time.Second:                "PT1H1S",
		90*time.Minute + 1500*time.Millisecond: "PT1H30M1.5S",
		1:                                      "PT0.000000001S",
		-time.Minute:                           "-PT1M",
		-1:                                     "-PT0.000000001S",
		math.MaxInt64:                          "PT2562047H47M16.854775807S",
		math.MinInt64:                          "-PT2562047H47M16.854775808S",
	} {
		got := soap.FormatDuration(d)
		if got != want {
			t.Errorf("%v is written %s, want %s", d, got, want)
		}
		if back, err := soap.Duration(got); err != nil || back != d {
			t.Errorf("%s is read back as %v, %v, want %v", got, back, err, d)
		}
	}
}

// FuzzDuration: what is accepted is written, and read back as the same.
func FuzzDuration(f *testing.F) {
	for _, seed := range []string{
		"", "P", "PT", "P1DT", "PT60S", "-P1DT2H3M4.5S", "P0Y0M0DT0H1M0S", "P1Y", "PT0.0000000001S",
		"PT2562047H47M16.854775807S", "-PT2562047H47M16.854775808S", "PT18446744073709551616S",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, text string) {
		d, err := soap.Duration(text)
		if err != nil {
			if d != 0 {
				t.Errorf("%q gives %v beside the error %v", text, d, err)
			}
			return
		}
		written := soap.FormatDuration(d)
		if back, err := soap.Duration(written); err != nil || back != d {
			t.Errorf("%q is %v, written %s, read back as %v, %v", text, d, written, back, err)
		}
	})
}
