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

package ns_test

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"slices"
	"testing"

	"github.com/ontavu/cams-mock/internal/ns"
)

// The table of the package, as a client has to read it.
var table = []struct {
	prefix, namespace, constant string
}{
	{"s", "http://www.w3.org/2003/05/soap-envelope", ns.SOAP},
	{"tt", "http://www.onvif.org/ver10/schema", ns.Schema},
	{"tds", "http://www.onvif.org/ver10/device/wsdl", ns.Device},
	{"trt", "http://www.onvif.org/ver10/media/wsdl", ns.Media},
	{"tev", "http://www.onvif.org/ver10/events/wsdl", ns.Event},
	{"tns1", "http://www.onvif.org/ver10/topics", ns.Topics},
	{"ter", "http://www.onvif.org/ver10/error", ns.Error},
	{"wsnt", "http://docs.oasis-open.org/wsn/b-2", ns.WSNT},
	{"wstop", "http://docs.oasis-open.org/wsn/t-1", ns.WSTop},
	{"wsrf-r", "http://docs.oasis-open.org/wsrf/r-2", ns.WSRF},
	{"wsrf-bf", "http://docs.oasis-open.org/wsrf/bf-2", ns.WSBF},
	{"wsa", "http://www.w3.org/2005/08/addressing", ns.WSA},
	{"wsse", "http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-secext-1.0.xsd", ns.WSSE},
	{"wsu", "http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-utility-1.0.xsd", ns.WSU},
	{"xs", "http://www.w3.org/2001/XMLSchema", ns.XSD},
}

func TestConstants(t *testing.T) {
	for _, line := range table {
		t.Run(line.prefix, func(t *testing.T) {
			if line.constant != line.namespace {
				t.Errorf("constant is %q, want %q", line.constant, line.namespace)
			}
		})
	}
}

func TestDeclarationsFollowTheTable(t *testing.T) {
	var want []xml.Attr
	for _, line := range table {
		want = append(want, xml.Attr{Name: xml.Name{Local: "xmlns:" + line.prefix}, Value: line.namespace})
	}
	if got := ns.Declarations(); !slices.Equal(got, want) {
		t.Errorf("Declarations() = %v, want %v", got, want)
	}
}

// A reply marshalled with the declarations at its root and prefixed names below
// has to be read back with every name in its namespace.
func TestDeclarationsBindPrefixedNames(t *testing.T) {
	type child struct {
		XMLName xml.Name
	}
	root := struct {
		XMLName  xml.Name   `xml:"s:Envelope"`
		Attrs    []xml.Attr `xml:",any,attr"`
		Children []child
	}{Attrs: ns.Declarations()}
	for _, line := range table {
		root.Children = append(root.Children, child{xml.Name{Local: line.prefix + ":" + line.prefix}})
	}

	out, err := xml.Marshal(root)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	// The namespace of each child, by its local name, which is its prefix.
	got := map[string]string{}
	decoder := xml.NewDecoder(bytes.NewReader(out))
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("parse %s: %v", out, err)
		}
		if start, ok := token.(xml.StartElement); ok && start.Name.Local != "Envelope" {
			got[start.Name.Local] = start.Name.Space
		}
	}

	for _, line := range table {
		t.Run(line.prefix, func(t *testing.T) {
			if got[line.prefix] != line.namespace {
				t.Errorf("child is in %q, want %q, in %s", got[line.prefix], line.namespace, out)
			}
		})
	}
}

func TestDeclarationsAreUnique(t *testing.T) {
	names, namespaces := map[string]bool{}, map[string]bool{}
	for _, attr := range ns.Declarations() {
		if names[attr.Name.Local] {
			t.Errorf("%s is declared twice", attr.Name.Local)
		}
		if namespaces[attr.Value] {
			t.Errorf("%s has two prefixes", attr.Value)
		}
		names[attr.Name.Local], namespaces[attr.Value] = true, true
	}
}

func TestDeclarationsBelongToTheCaller(t *testing.T) {
	first := ns.Declarations()
	want := slices.Clone(first)
	for i := range first {
		first[i] = xml.Attr{}
	}
	if got := ns.Declarations(); !slices.Equal(got, want) {
		t.Errorf("Declarations() after a write = %v, want %v", got, want)
	}
}
