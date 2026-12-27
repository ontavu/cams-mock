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

package stream

import (
	"fmt"
	"slices"

	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"
	"github.com/ontavu/cams-mock/internal/media"
	"github.com/pion/rtp"
)

// The payload types. JPEG, PCMU and PCMA have those of RFC 3551 section 6: 26,
// 0 and 8. The others are dynamic.
const (
	videoPayload    = 96
	aacPayload      = 97
	metadataPayload = 107
	pcmuPayload     = 0
	pcmaPayload     = 8
)

// packer cuts a frame into packets, numbered on from those of the frame before.
// Their timestamps count from the start of the frame. A payload is only read:
// the packets may be views of it.
type packer func(payload []byte, key bool) ([]*rtp.Packet, error)

// newPacker gives the format of a track in the SDP, and what packs its frames.
// The settings are those of the packers of media, through which each frame of a
// clip has passed before anything listens.
func newPacker(t *media.Track) (format.Format, packer, error) {
	switch t.Codec {
	case media.H264:
		f := &format.H264{PayloadTyp: videoPayload, SPS: t.Params[0], PPS: t.Params[1], PacketizationMode: 1}
		encoder, err := f.CreateEncoder()
		if err != nil {
			return nil, nil, fmt.Errorf("packer of %s: %w", t.Codec, err)
		}
		// The type of a unit: ITU-T H.264 section 7.3.1.
		return f, unitPacker(encoder.Encode, t.Params, func(unit []byte) bool {
			return h264.NALUType(unit[0]&0x1f) == h264.NALUTypeAccessUnitDelimiter
		}), nil
	case media.H265:
		f := &format.H265{PayloadTyp: videoPayload, VPS: t.Params[0], SPS: t.Params[1], PPS: t.Params[2]}
		encoder, err := f.CreateEncoder()
		if err != nil {
			return nil, nil, fmt.Errorf("packer of %s: %w", t.Codec, err)
		}
		// The type of a unit: ITU-T H.265 section 7.3.1.2.
		return f, unitPacker(encoder.Encode, t.Params, func(unit []byte) bool {
			return h265.NALUType(unit[0]>>1&0x3f) == h265.NALUType_AUD_NUT
		}), nil
	case media.JPEG:
		f := &format.MJPEG{}
		encoder, err := f.CreateEncoder()
		if err != nil {
			return nil, nil, fmt.Errorf("packer of %s: %w", t.Codec, err)
		}
		return f, func(payload []byte, _ bool) ([]*rtp.Packet, error) { return encoder.Encode(payload) }, nil
	case media.PCMU, media.PCMA:
		f := &format.G711{PayloadTyp: pcmaPayload, SampleRate: t.SampleRate, ChannelCount: 1}
		if t.Codec == media.PCMU {
			f.PayloadTyp, f.MULaw = pcmuPayload, true
		}
		encoder, err := f.CreateEncoder()
		if err != nil {
			return nil, nil, fmt.Errorf("packer of %s: %w", t.Codec, err)
		}
		return f, func(payload []byte, _ bool) ([]*rtp.Packet, error) { return encoder.Encode(payload) }, nil
	default: // AAC, the only other codec. The three lengths: RFC 3640 section 3.3.6.
		f := &format.MPEG4Audio{
			PayloadTyp: aacPayload, Config: t.AAC, SizeLength: 13, IndexLength: 3, IndexDeltaLength: 3,
		}
		encoder, err := f.CreateEncoder()
		if err != nil {
			return nil, nil, fmt.Errorf("packer of %s: %w", t.Codec, err)
		}
		return f, func(payload []byte, _ bool) ([]*rtp.Packet, error) { return encoder.Encode([][]byte{payload}) }, nil
	}
}

// unitPacker makes a packer of access units one of payloads. It puts the
// parameter sets before each key frame, so that a viewer who comes at any time
// can begin there, but after the delimiter of the access unit, which has to be
// its first unit: ITU-T H.264 section 7.4.1.2.3, H.265 section 7.4.2.4.4.
func unitPacker(encode func([][]byte) ([]*rtp.Packet, error), params [][]byte,
	isDelimiter func(unit []byte) bool) packer {
	return func(payload []byte, key bool) ([]*rtp.Packet, error) {
		var units h264.AVCC // which is that of H.265 too, and has no empty unit
		if err := units.Unmarshal(payload); err != nil {
			return nil, fmt.Errorf("access unit: %w", err)
		}
		if key {
			at := 0
			if isDelimiter(units[0]) {
				at = 1
			}
			units = slices.Insert(units, at, params...)
		}
		return encode(units)
	}
}
