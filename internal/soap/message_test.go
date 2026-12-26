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
	"encoding/xml"
	"errors"
	"net/http"
	"strings"
	"testing"
)

const env = `xmlns:s="http://www.w3.org/2003/05/soap-envelope"`

func TestParse(t *testing.T) {
	for _, tc := range []struct {
		title, message string
		want           *Fault // nil when it is read
	}{
		{"a body and no header", `<s:Envelope ` + env + `><s:Body><a/></s:Body></s:Envelope>`, nil},
		{"a header nobody has to understand",
			`<s:Envelope ` + env + `><s:Header><x xmlns="urn:x"/></s:Header><s:Body><a/></s:Body></s:Envelope>`, nil},
		{"security that has to be understood",
			`<s:Envelope ` + env + `><s:Header><w:Security s:mustUnderstand="1" xmlns:w="` + namespaceSecurity +
				`"/></s:Header><s:Body><a/></s:Body></s:Envelope>`, nil},
		{"nothing", "", faultWellFormed},
		{"no XML", "hello", faultWellFormed},
		{"an element left open", `<s:Envelope ` + env + `><s:Body>`, faultWellFormed},
		{"an entity of its own", `<!DOCTYPE a [<!ENTITY b "c">]><s:Envelope ` + env + `><s:Body>&b;</s:Body></s:Envelope>`,
			faultWellFormed},
		{"depth without end", strings.Repeat("<a>", 20_000), faultWellFormed},
		{"SOAP 1.1", `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body/></s:Envelope>`,
			faultVersionMismatch},
		{"another root", `<html/>`, faultVersionMismatch},
		{"no body", `<s:Envelope ` + env + `/>`, faultTag},
		{"a header that has to be understood and is not",
			`<s:Envelope ` + env + `><s:Header><x xmlns="urn:x" s:mustUnderstand="true"/></s:Header><s:Body><a/></s:Body></s:Envelope>`,
			faultMustUnderstand},
	} {
		t.Run(tc.title, func(t *testing.T) {
			_, err := Parse([]byte(tc.message))
			if tc.want == nil {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("%v, want %v", err, tc.want)
			}
		})
	}
}

func TestOperationOfAnEmptyBody(t *testing.T) {
	m, err := Parse([]byte(`<s:Envelope ` + env + `><s:Body/></s:Envelope>`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Operation(); !errors.Is(err, faultTag) {
		t.Fatalf("%v, want %v", err, faultTag)
	}
}

// A fault says its codes and its reason, one subcode within the other, and
// travels under the status SOAP gives it.
func TestFault(t *testing.T) {
	for _, tc := range []struct {
		fault    *Fault
		status   int
		subcodes []string
	}{
		{faultNotAuthorized, http.StatusBadRequest, []string{"ter:NotAuthorized"}},
		{NoProfile, http.StatusBadRequest, []string{"ter:InvalidArgVal", "ter:NoProfile"}},
		{ActionNotSupported, http.StatusInternalServerError, []string{"ter:ActionNotSupported"}},
		{faultVersionMismatch, http.StatusInternalServerError, nil},
	} {
		t.Run(tc.fault.Error(), func(t *testing.T) {
			if got := tc.fault.Status(); got != tc.status {
				t.Errorf("status %d, want %d", got, tc.status)
			}
			data, err := tc.fault.Marshal()
			if err != nil {
				t.Fatal(err)
			}
			m, err := Parse(data)
			if err != nil {
				t.Fatalf("%v in %s", err, data)
			}
			fault, err := m.Operation()
			if err != nil {
				t.Fatal(err)
			}
			if want := (xml.Name{Space: namespaceEnvelope, Local: "Fault"}); fault.XMLName != want {
				t.Fatalf("a body of %v", fault.XMLName)
			}
			// The prefixes of the codes are declared, and are what they should be.
			scope := m.Envelope.Scope(nil)
			if scope["env"] != namespaceEnvelope || scope["ter"] != namespaceError {
				t.Errorf("prefixes %v", scope)
			}
			code := fault.Child(namespaceEnvelope, "Code")
			if got := code.Child(namespaceEnvelope, "Value").Value(); got != tc.fault.code {
				t.Errorf("code %q", got)
			}
			for _, want := range tc.subcodes {
				code = code.Child(namespaceEnvelope, "Subcode")
				if got := code.Child(namespaceEnvelope, "Value").Value(); got != want {
					t.Errorf("subcode %q, want %q", got, want)
				}
			}
			if code.Child(namespaceEnvelope, "Subcode") != nil {
				t.Error("a subcode too many")
			}
			if got := fault.Child(namespaceEnvelope, "Reason").Child(namespaceEnvelope, "Text").Value(); got == "" {
				t.Error("no reason")
			}
		})
	}
}

// What went wrong inside is for the log, and never for whoever asked.
func TestFaultOfAnErrorWithNone(t *testing.T) {
	if got := FaultOf(errors.New("disk full")); got != faultAction {
		t.Fatalf("%v", got)
	}
}

// Whatever a camera or a client is named, it stays text.
func TestMarshalEscapes(t *testing.T) {
	const hostile = `</env:Body><a b="c">&`
	data, err := Marshal(nil, nil, struct {
		XMLName xml.Name `xml:"name"`
		Text    string   `xml:",chardata"`
	}{Text: hostile})
	if err != nil {
		t.Fatal(err)
	}
	m, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	op, err := m.Operation()
	if err != nil {
		t.Fatal(err)
	}
	if op.Value() != hostile || len(op.Children) != 0 {
		t.Fatalf("read back as %q, with %d children", op.Value(), len(op.Children))
	}
}

func FuzzParse(f *testing.F) {
	f.Add([]byte(`<s:Envelope ` + env + `><s:Header/><s:Body><a xmlns="urn:a"><b c="d">e</b></a></s:Body></s:Envelope>`))
	f.Add([]byte(`<?xml version="1.0" encoding="latin1"?><a/>`))
	f.Add([]byte("\xff\xfe<"))
	f.Fuzz(func(t *testing.T, data []byte) {
		m, err := Parse(data)
		if err != nil {
			if fault := FaultOf(err); fault == faultAction {
				t.Fatalf("%v names no fault", err)
			}
			return
		}
		if _, err := m.Operation(); err != nil && !errors.Is(err, faultTag) {
			t.Fatalf("%v, of a message that was read", err)
		}
		if (Credentials{Username: "admin", Password: "secret"}).Check(m.Header, testNow) == nil {
			t.Fatal("credentials nobody gave were accepted")
		}
	})
}
