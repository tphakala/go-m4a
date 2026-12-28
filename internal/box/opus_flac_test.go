// SPDX-License-Identifier: MIT

package box

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"testing"
)

func TestAppendDopsMatchesFFmpeg(t *testing.T) {
	// The exact dOps box ffmpeg emits for a 48 kHz mono Opus stream: header, then
	// Version 0, OutputChannelCount 1, PreSkip 312 (0x0138), InputSampleRate 48000
	// (0x0000bb80), OutputGain 0, ChannelMappingFamily 0.
	want, _ := hex.DecodeString("00000013644f707300010138" + "0000bb80" + "000000")
	got := AppendDops(nil, 1, 312, 48000, 0)
	if !bytes.Equal(got, want) {
		t.Errorf("AppendDops = %x, want %x", got, want)
	}
	// Round-trip through the parser.
	d, err := ParseDops(got[8:])
	if err != nil {
		t.Fatalf("ParseDops: %v", err)
	}
	if d.Channels != 1 || d.PreSkip != 312 || d.InputSampleRate != 48000 || d.MappingFamily != 0 {
		t.Errorf("ParseDops = %+v, want 1 channel, pre-skip 312, 48000 Hz, family 0", d)
	}
}

// TestParseDopsMalformed feeds ParseDops hostile bytes: it must return an error,
// never panic, since the reader hands it untrusted input.
func TestParseDopsMalformed(t *testing.T) {
	badVersion := make([]byte, 11)
	badVersion[0] = 1 // version != 0
	cases := map[string][]byte{
		"empty":       {},
		"one short":   make([]byte, 10), // one under the 11-byte minimum
		"bad version": badVersion,
	}
	for name, in := range cases {
		if _, err := ParseDops(in); err == nil {
			t.Errorf("%s (%d bytes): ParseDops returned nil error, want a parse error", name, len(in))
		}
	}
}

// TestParseDflaMalformed feeds ParseDfla hostile bytes: it must return an error,
// never panic (in particular the 24-bit length must be bounds-checked).
func TestParseDflaMalformed(t *testing.T) {
	// A well-formed dfLa header whose STREAMINFO block claims 20 bytes (not the
	// fixed 34) with 20 bytes present: fits the buffer but is the wrong length.
	wrongLen := append([]byte{0, 0, 0, 0, 0x80, 0, 0, 20}, make([]byte, 20)...)
	cases := map[string][]byte{
		"empty":           {},
		"too short":       make([]byte, 7),                      // under version/flags(4)+block header(4)
		"not streaminfo":  {0, 0, 0, 0, 0x81, 0, 0, 34},         // block type 1, not STREAMINFO(0)
		"length overruns": {0, 0, 0, 0, 0x80, 0, 0, 34},         // claims 34 bytes, zero present
		"huge length":     {0, 0, 0, 0, 0x80, 0xff, 0xff, 0xff}, // 24-bit length far past the buffer
		"wrong length":    wrongLen,                             // 20 bytes present but STREAMINFO is fixed 34
	}
	for name, in := range cases {
		if _, err := ParseDfla(in); err == nil {
			t.Errorf("%s (%d bytes): ParseDfla returned nil error, want a parse error", name, len(in))
		}
	}
}

func TestAppendDflaRoundTrip(t *testing.T) {
	// A synthetic 34-byte STREAMINFO body (contents opaque to the container).
	si := make([]byte, StreamInfoBodyLen)
	for i := range si {
		si[i] = byte(i + 1)
	}
	dfla := AppendDfla(nil, si)

	// The dfLa body starts after the 8-byte box header.
	got, err := ParseDfla(dfla[8:])
	if err != nil {
		t.Fatalf("ParseDfla: %v", err)
	}
	if !bytes.Equal(got, si) {
		t.Errorf("ParseDfla returned %x, want %x", got, si)
	}
	// FullBox version/flags (4 zero bytes) then last-block|type-0 header (0x80).
	body := dfla[8:]
	if body[4] != 0x80 {
		t.Errorf("dfLa block header = %#x, want 0x80 (last | STREAMINFO)", body[4])
	}
}

// StreamInfoBodyLen mirrors go-flac's meta.StreamInfoBodyLen for the fixture size.
const StreamInfoBodyLen = 34

func TestAppendSttsRuns(t *testing.T) {
	// A two-run table like Opus/FLAC produce: 50 samples of 960, then 1 of 312.
	runs := []SttsRun{{Count: 50, Delta: 960}, {Count: 1, Delta: 312}}
	stts := AppendSttsRuns(nil, runs)

	samples, dur, err := ParseStts(stts[8:]) // body after the 8-byte box header
	if err != nil {
		t.Fatalf("ParseStts: %v", err)
	}
	if samples != 51 {
		t.Errorf("total samples = %d, want 51", samples)
	}
	if want := uint64(50*960 + 312); dur != want {
		t.Errorf("total duration = %d, want %d", dur, want)
	}
	// AppendStts must be the single-run special case.
	if !bytes.Equal(AppendStts(nil, 51, 1024), AppendSttsRuns(nil, []SttsRun{{Count: 51, Delta: 1024}})) {
		t.Error("AppendStts differs from the equivalent single-run AppendSttsRuns")
	}
}

func TestOpusFlacSampleEntriesParse(t *testing.T) {
	// An Opus sample entry (dOps child) must parse via the shared AudioSampleEntry
	// reader, with the child box reachable at childOffset.
	dops := AppendDops(nil, 2, 312, 48000, 0)
	opus := AppendOpusEntry(nil, 2, 48000, dops)
	assertSampleEntry(t, opus, fourCCOpus, 2, 48000, fourCCDops)

	// A 24-bit STREAMINFO (bps-1 = 23: bit 0 of byte 12 set, high nibble of byte 13
	// 0x7). The fLaC samplesize must carry that depth, and the dfLa child must wrap
	// the block exactly once.
	si := make([]byte, StreamInfoBodyLen)
	si[12] = 0x01
	si[13] = 0x70
	flac := AppendFlacEntry(nil, 1, 44100, si)
	assertSampleEntry(t, flac, fourCCFlac, 1, 44100, fourCCDfla)
	if got := binary.BigEndian.Uint16(flac[26:28]); got != 24 {
		t.Errorf("fLaC samplesize = %d, want 24 (the STREAMINFO bits per sample)", got)
	}
	// The dfLa body starts at entry offset 44: 8 entry header, 28 fixed fields and
	// the 8-byte dfLa header. ParseDfla rejects a block that is not 34 bytes, so a
	// double-wrapped child fails here.
	got, err := ParseDfla(flac[44:])
	if err != nil {
		t.Fatalf("ParseDfla: %v", err)
	}
	if !bytes.Equal(got, si) {
		t.Errorf("dfLa STREAMINFO = %x, want %x", got, si)
	}
}

// TestFLACSampleEntryRateReduction pins the reduction AppendFlacEntry applies so a
// rate above the 16.16 field ceiling does not overflow it. The standard high rates
// land on a real base rate by even halving (the Xiph FLAC-in-ISOBMFF
// greatest-regular-division rule, which also matches ffmpeg for these rates); a
// rate with no regular division within the field falls back to 65535. The true
// rate is carried by STREAMINFO and the container timescale, not this legacy hint.
func TestFLACSampleEntryRateReduction(t *testing.T) {
	cases := []struct {
		rate uint32
		want uint32
	}{
		{8000, 8000},
		{44100, 44100},
		{48000, 48000},
		{65535, 65535},
		{65536, 32768},
		{88200, 44100},
		{96000, 48000},
		{176400, 44100},
		{192000, 48000},
		// Odd rates above the field have no regular division that fits, so they take
		// the 65535 fallback rather than a truncated, nonconforming hint.
		{65537, 65535},
		{131071, 65535},
		{1048575, 65535}, // the 20-bit STREAMINFO maximum
	}
	for _, tc := range cases {
		if got := flacSampleEntryRate(tc.rate); got != tc.want {
			t.Errorf("flacSampleEntryRate(%d) = %d, want %d", tc.rate, got, tc.want)
		}
		// The value actually written into the fLaC AudioSampleEntry is the reduced one.
		si := make([]byte, StreamInfoBodyLen)
		flac := AppendFlacEntry(nil, 2, tc.rate, si)
		assertSampleEntry(t, flac, fourCCFlac, 2, tc.want, fourCCDfla)
	}
}

// TestSTREAMINFOSampleRate pins the 20-bit rate extraction used on the read path to
// recover a FLAC track's true rate from STREAMINFO rather than the reduced sample
// entry.
func TestSTREAMINFOSampleRate(t *testing.T) {
	for _, rate := range []uint32{8000, 44100, 96000, 192000, 0xFFFFF} {
		si := make([]byte, StreamInfoBodyLen)
		// Pack the 20-bit rate starting at byte 10, per RFC 9639 section 8.2.
		si[10] = byte(rate >> 12)
		si[11] = byte(rate >> 4)
		si[12] = byte(rate << 4)
		if got := STREAMINFOSampleRate(si); got != rate {
			t.Errorf("STREAMINFOSampleRate(%d packed) = %d, want %d", rate, got, rate)
		}
	}
	// A block too short to hold the field yields 0, so a reader falls back to the
	// sample entry rather than reading past the slice.
	if got := STREAMINFOSampleRate(make([]byte, 12)); got != 0 {
		t.Errorf("STREAMINFOSampleRate(short) = %d, want 0", got)
	}
}

func TestSTREAMINFOChannels(t *testing.T) {
	// The 3-bit channel field stores channels-1 in bits 3..1 of byte 12, per RFC
	// 9639 section 8.2. Use a rate whose low nibble is 0xF (0xBB8F) so byte 12's high
	// nibble is all ones: that maximally stresses the (si[12]>>1)&0x07 mask, which a
	// mutant dropping the mask would fail. Assert the rate reads back too, proving the
	// two adjacent fields do not bleed into each other in either direction.
	rate := uint32(0xBB8F)
	for ch := 1; ch <= 8; ch++ {
		si := make([]byte, StreamInfoBodyLen)
		si[10] = byte(rate >> 12)
		si[11] = byte(rate >> 4)
		si[12] = byte(rate<<4) | byte((ch-1)<<1)
		if got := STREAMINFOChannels(si); got != ch {
			t.Errorf("STREAMINFOChannels(%d ch, rate %#x) = %d, want %d", ch, rate, got, ch)
		}
		if got := STREAMINFOSampleRate(si); got != rate {
			t.Errorf("STREAMINFOSampleRate with %d ch packed = %#x, want %#x (channel bits bled into rate)", ch, got, rate)
		}
	}
	// A block too short to hold byte 12 yields 0, mirroring STREAMINFOSampleRate so a
	// caller can treat 0 as "unknown" rather than read past the slice.
	if got := STREAMINFOChannels(make([]byte, 12)); got != 0 {
		t.Errorf("STREAMINFOChannels(short) = %d, want 0", got)
	}
}

func TestSTREAMINFOBitsPerSample(t *testing.T) {
	// The 5-bit field stores bits-per-sample minus 1: its high bit is bit 0 of byte 12
	// and its low four bits the high nibble of byte 13, per RFC 9639 section 8.2. Set
	// every neighbouring bit (rate low nibble 0xF, eight channels, total-samples high
	// nibble 0xF) so a missing mask or the wrong nibble shows up, and check the
	// neighbours still read back.
	rate := uint32(0xBB8F)
	for depth := 1; depth <= 32; depth++ {
		bps := byte(depth - 1)
		si := make([]byte, StreamInfoBodyLen)
		si[10] = byte(rate >> 12)
		si[11] = byte(rate >> 4)
		si[12] = byte(rate<<4) | 7<<1 | bps>>4
		si[13] = bps<<4 | 0x0F
		if got := STREAMINFOBitsPerSample(si); got != depth {
			t.Errorf("STREAMINFOBitsPerSample(%d-bit packed) = %d, want %d", depth, got, depth)
		}
		if got := STREAMINFOChannels(si); got != 8 {
			t.Errorf("STREAMINFOChannels with %d-bit packed = %d, want 8", depth, got)
		}
		if got := STREAMINFOSampleRate(si); got != rate {
			t.Errorf("STREAMINFOSampleRate with %d-bit packed = %#x, want %#x", depth, got, rate)
		}
	}
	// The field reaches into byte 13, so a 13-byte block is too short and yields 0.
	if got := STREAMINFOBitsPerSample(make([]byte, 13)); got != 0 {
		t.Errorf("STREAMINFOBitsPerSample(short) = %d, want 0", got)
	}
}

func assertSampleEntry(t *testing.T, entry []byte, wantType FourCC, wantCh uint16, wantRate uint32, wantChild FourCC) {
	t.Helper()
	h, err := ParseHeader(entry)
	if err != nil {
		t.Fatalf("ParseHeader: %v", err)
	}
	if h.Type != wantType {
		t.Errorf("sample entry type = %q, want %q", h.Type, wantType)
	}
	body := entry[h.HeaderLen:h.Total]
	ch, rate, childOff, err := ParseAudioSampleEntry(body)
	if err != nil {
		t.Fatalf("ParseAudioSampleEntry: %v", err)
	}
	if ch != wantCh || rate != wantRate {
		t.Errorf("AudioSampleEntry = (ch %d, rate %d), want (%d, %d)", ch, rate, wantCh, wantRate)
	}
	child, err := ParseHeader(body[childOff:])
	if err != nil {
		t.Fatalf("child ParseHeader: %v", err)
	}
	if child.Type != wantChild {
		t.Errorf("child box = %q, want %q", child.Type, wantChild)
	}
}
