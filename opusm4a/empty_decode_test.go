// SPDX-License-Identifier: MIT

package opusm4a

import (
	"bytes"
	"testing"

	"github.com/tphakala/go-m4a/internal/box"
)

// dopsBody returns a dOps body with a pre-skip of 312 and the given channel count,
// mapping family and channel mapping table (StreamCount, CoupledCount, then one
// entry per channel).
func dopsBody(channels, family byte, table ...byte) []byte {
	return append([]byte{0, channels, 0x01, 0x38, 0, 0, 0xBB, 0x80, 0, 0, family}, table...)
}

// buildOpusFile assembles an Opus .mp4 by hand, one access unit of dur samples per
// packet, because this package's own writer refuses both a track with no frames and
// any dOps other than a family 0 one. dops is the dOps body. The sample entry always
// states 2 channels, which a nonzero dOps count overrides. Each more adds an stsd box
// holding an Opus entry with that channel count and no dOps.
func buildOpusFile(t *testing.T, dops []byte, dur int, packets [][]byte, more ...uint16) []byte {
	t.Helper()
	out := box.AppendFtyp(nil, box.NewFourCC("M4A "), 0, box.NewFourCC("M4A "), box.NewFourCC("isom"))

	// One chunk holds every packet; with no packets there is no mdat and no chunk.
	sizes := make([]uint32, len(packets))
	for i, pkt := range packets {
		sizes[i] = uint32(len(pkt))
	}
	var runs []box.SttsRun
	var offsets []uint32
	if len(packets) > 0 {
		payload := bytes.Join(packets, nil)
		out = box.AppendBoxHeader(out, uint32(8+len(payload)), box.NewFourCC("mdat"))
		runs = []box.SttsRun{{Count: uint32(len(packets)), Delta: uint32(dur)}}
		offsets = []uint32{uint32(len(out))}
		out = append(out, payload...)
	}
	mediaLength := uint64(dur * len(packets))

	dopsBox := box.AppendBoxHeader(nil, uint32(8+len(dops)), box.NewFourCC("dOps"))
	dopsBox = append(dopsBox, dops...)
	stbl := box.AppendStsdEntry(nil, box.AppendOpusEntry(nil, 2, opusRate, dopsBox))
	for _, channels := range more {
		stbl = box.AppendStsdEntry(stbl, box.AppendOpusEntry(nil, channels, opusRate, nil))
	}
	stbl = box.AppendSttsRuns(stbl, runs)
	stbl = box.AppendStsc(stbl, 1, uint32(len(packets)), 1)
	stbl = box.AppendStsz(stbl, sizes)
	stbl = box.AppendStco(stbl, offsets)

	var minf []byte
	minf = box.AppendSmhd(minf)
	minf = box.AppendDinf(minf)
	minf = box.AppendStbl(minf, stbl)

	var mdia []byte
	mdia = box.AppendMdhd(mdia, opusRate, mediaLength)
	mdia = box.AppendHdlr(mdia, box.NewFourCC("soun"), "SoundHandler")
	mdia = box.AppendMinf(mdia, minf)

	var trak []byte
	trak = box.AppendTkhd(trak, 1, mediaLength)
	trak = box.AppendMdia(trak, mdia)

	moov := box.AppendMvhd(nil, opusRate, mediaLength)
	moov = box.AppendTrak(moov, trak)
	return box.AppendMoov(out, moov)
}

// TestDecodeInterleavedEmptyReturnsNil pins the empty-track contract: a decode
// that produces no audio hands back a nil slice, not a non-nil zero-length one,
// so a caller's pcm == nil check and a JSON marshal both see the absent case as
// absent. Reachable only from a foreign file, since the writer will not produce
// one.
func TestDecodeInterleavedEmptyReturnsNil(t *testing.T) {
	file := buildOpusFile(t, dopsBody(1, 0), 0, nil)

	pcm, info, err := DecodeInterleaved(bytes.NewReader(file))
	if err != nil {
		t.Fatalf("DecodeInterleaved on an empty track: %v", err)
	}
	if info.FrameCount != 0 {
		t.Errorf("FrameCount = %d, want 0", info.FrameCount)
	}
	if pcm != nil {
		t.Errorf("PCM = %#v (len %d), want nil for an empty decode", pcm, len(pcm))
	}
}
