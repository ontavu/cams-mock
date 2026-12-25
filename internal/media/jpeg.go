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
package media

import (
	"bytes"
	"encoding/binary"
	"fmt"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/jpeg"
)

// maxJPEGSide is the longest side that the header of RTP/JPEG can tell, on a
// byte that counts blocks of 8 pixels: RFC 2435 sections 3.1.5 and 3.1.6.
const maxJPEGSide = 2040

// Markers of ITU-T T.81 table B.1 that mediacommon does not name.
const (
	markerAPP0 = 0xE0
	markerAPP1 = 0xE1
	markerAPP2 = 0xE2
	markerSOF2 = 0xC2 // the frame of a progressive JPEG
)

// huffmanTables are the tables of a JPEG by class and number, as the first byte
// of each gives them: ITU-T T.81 section B.2.4.2.
type huffmanTables map[byte]string

// jpegHeader is what the segments of a JPEG say before its scan.
type jpegHeader struct {
	width, height int
	huffman       huffmanTables // those it defines
}

// readJPEG reads the segments of a JPEG, up to its scan. It refuses what RTP
// has no place for (RFC 2435 section 4.1), and what would mislead the packer of
// gortsplib, which indexes the segments without checking them, and takes the
// length of one that it does not know for a marker.
func readJPEG(frame []byte) (jpegHeader, error) {
	header := jpegHeader{huffman: huffmanTables{}}
	if len(frame) > jpeg.MaxImageSize {
		return header, fmt.Errorf("%w: a JPEG of %d bytes, want at most %d", ErrBadStream, len(frame), jpeg.MaxImageSize)
	}
	rest, ok := bytes.CutPrefix(frame, []byte{0xFF, jpeg.MarkerStartOfImage})
	if !ok {
		return header, fmt.Errorf("%w: it does not start as a JPEG", ErrBadStream)
	}
	for len(rest) >= 4 {
		if rest[0] != 0xFF {
			return header, fmt.Errorf("%w: a JPEG with no marker where one is due", ErrBadStream)
		}
		marker, size := rest[1], int(binary.BigEndian.Uint16(rest[2:]))
		if size < 2 || size > len(rest)-2 {
			return header, fmt.Errorf("%w: a JPEG whose segment 0xFF%02X has a length of %d, with %d bytes left",
				ErrBadStream, marker, size, len(rest)-2)
		}
		body := rest[4 : 2+size]
		rest = rest[2+size:]

		switch marker {
		case markerAPP0, markerAPP1, markerAPP2, jpeg.MarkerComment:
		case jpeg.MarkerDefineQuantizationTable, jpeg.MarkerDefineRestartInterval:
			// The packer checks these two.
		case jpeg.MarkerDefineHuffmanTable:
			if err := header.huffman.read(body); err != nil {
				return header, err
			}
		case jpeg.MarkerStartOfFrame1:
			var sof jpeg.StartOfFrame1
			if err := sof.Unmarshal(body); err != nil {
				return header, fmt.Errorf("%w: a JPEG whose SOF0 RTP has no place for (%w): "+
					"encode it in 4:2:0, as ffmpeg does with -pix_fmt yuvj420p", ErrBadStream, err)
			}
			if !isJPEGSide(sof.Width) || !isJPEGSide(sof.Height) {
				return header, fmt.Errorf("%w: %dx%d, want sides of at most %d, each a multiple of 8",
					ErrJPEGSize, sof.Width, sof.Height, maxJPEGSide)
			}
			header.width, header.height = sof.Width, sof.Height
		case jpeg.MarkerStartOfScan:
			return header, header.checkScan(body, rest)
		case markerSOF2:
			return header, fmt.Errorf("%w: a progressive JPEG, want a baseline one", ErrBadStream)
		default:
			return header, fmt.Errorf("%w: a JPEG with a segment 0xFF%02X, which RTP has no place for",
				ErrBadStream, marker)
		}
	}
	return header, fmt.Errorf("%w: a JPEG that ends before its scan", ErrBadStream)
}

func isJPEGSide(n int) bool { return n > 0 && n <= maxJPEGSide && n%8 == 0 }

// checkScan checks the header of a scan, and that image data follows it.
func (h jpegHeader) checkScan(body, image []byte) error {
	if h.width == 0 {
		return fmt.Errorf("%w: a JPEG whose scan comes before its SOF0", ErrBadStream)
	}
	// Three components, each with the numbers of its two tables: the viewer
	// takes tables 0 for the luminance, and 1 for the others.
	if len(body) != 10 || body[2] != 0x00 || body[4] != 0x11 || body[6] != 0x11 {
		return fmt.Errorf("%w: a JPEG whose scan does not take Huffman tables 0, 1 and 1 for three components",
			ErrBadStream)
	}
	if len(image) == 0 {
		return fmt.Errorf("%w: a JPEG whose scan is empty", ErrBadStream)
	}
	return nil
}

// read adds the tables of a DHT segment.
func (h huffmanTables) read(body []byte) error {
	const head = 1 + 16 // class and number, then how many codes there are of each length
	for len(body) > 0 {
		size := head
		if len(body) >= head {
			for _, n := range body[1:head] {
				size += int(n)
			}
		}
		if len(body) < size {
			return fmt.Errorf("%w: a JPEG with a Huffman table cut short", ErrBadStream)
		}
		h[body[0]] = string(body[1:size])
		body = body[size:]
	}
	return nil
}

// checkHuffman refuses a JPEG that defines another table than the standard
// ones, of ITU-T T.81 annex K.3. RTP does not carry the tables, and the viewer
// takes these: it would show noise. A JPEG that defines none means them.
func (h jpegHeader) checkHuffman(standard huffmanTables) error {
	for id, table := range h.huffman {
		if table != standard[id] {
			return fmt.Errorf("%w: a JPEG with Huffman tables of its own, which RTP does not carry: "+
				"encode it with the standard ones, as ffmpeg does with -huffman default", ErrBadStream)
		}
	}
	return nil
}
