// SPDX-License-Identifier: MIT

package integrity

import (
	"bytes"
	"crypto/md5" //nolint:gosec // G501: a content fingerprint for the baseline, not a security boundary.
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	aacpcm "github.com/tphakala/go-aac/pcm"
	flacpcm "github.com/tphakala/go-flac/pcm"

	m4a "github.com/tphakala/go-m4a"
	"github.com/tphakala/go-m4a/aacm4a"
	"github.com/tphakala/go-m4a/flacm4a"
	"github.com/tphakala/go-m4a/internal/box"
	"github.com/tphakala/go-m4a/internal/testutil"
	"github.com/tphakala/go-m4a/opusm4a"
)

var update = flag.Bool("update", false, "rewrite testdata/baseline.json from the current output")

const baselinePath = "testdata/baseline.json"

// codecName names the inner codec of a corpus case. It is also the value stored
// in the baseline, so renaming one is a baseline change.
type codecName string

const (
	codecAAC  codecName = "aac-lc"
	codecOpus codecName = "opus"
	codecFLAC codecName = "flac"
)

// corpusCase is one deterministic input. Samples is per channel. For the lossy
// codecs it is chosen so that samples plus the priming is not a multiple of the
// codec frame size, so the trailing padding the edit list has to cut is never
// zero (baseline.json shows 709, 306, 641 and 647 samples); FLAC has no priming
// or padding and writes no edit list.
type corpusCase struct {
	name       string
	codec      codecName
	sampleRate int
	channels   int
	bitDepth   int
	samples    int
}

var corpus = []corpusCase{
	{"aac_mono48k", codecAAC, 48000, 1, 16, 30011},
	{"aac_stereo44k", codecAAC, 44100, 2, 16, 22222},
	{"opus_mono48k", codecOpus, 48000, 1, 16, 24007},
	{"opus_stereo48k", codecOpus, 48000, 2, 16, 19201},
	{"flac_mono44k", codecFLAC, 44100, 1, 16, 9001},
	{"flac_stereo48k_24bit", codecFLAC, 48000, 2, 24, 12345},
	{"flac_5.1_48k", codecFLAC, 48000, 6, 16, 4801},
}

// lossless reports whether the round trip must reproduce the source exactly.
func (c corpusCase) lossless() bool { return c.codec == codecFLAC }

// bytesPerSample is the width of one sample, in the source and in the decode
// alike. That holds because FLAC decodes at the source depth and the lossy
// bridges decode to 16-bit, which is why sourcePCM accepts only 16-bit lossy
// cases.
func (c corpusCase) bytesPerSample() int { return c.bitDepth / 8 }

// frameBytes is the size of one interleaved sample frame (all channels).
func (c corpusCase) frameBytes() int { return c.channels * c.bytesPerSample() }

// isin approximates sin(2*pi*phase/2^32) scaled to +-amp with the parabola
// 4x(1-x) on each half cycle. It is pure integer arithmetic on purpose: the
// source must be bit-identical on every architecture, and a float sine is not
// guaranteed to be (the compiler may fuse multiply-adds on arm64), which would
// move the FLAC fingerprint in the baseline.
func isin(phase uint32, amp int64) int64 {
	x := int64(phase >> 16) // 0..65535, one full cycle
	neg := x >= 1<<15
	if neg {
		x -= 1 << 15
	}
	// 4*x*(2^15-x) peaks at 2^30 at x = 2^14, so the shift normalizes to [0, amp].
	y := 4 * x * (1<<15 - x) * amp >> 30
	if neg {
		return -y
	}
	return y
}

// sourcePCM builds the case's interleaved little-endian PCM: a linear chirp per
// channel, each channel following its own frequency trajectory so a channel
// swap or deinterleave bug decorrelates the decode instead of slipping past.
func sourcePCM(c corpusCase) []byte {
	// The generator only writes 16- and 24-bit samples, the lossy checks read
	// 16-bit channels, and the phase increment below shifts up to max(f0, f1)*n
	// left by 32, so a case outside those bounds would degrade silently rather
	// than fail.
	switch {
	case c.bitDepth != 16 && c.bitDepth != 24:
		panic(fmt.Sprintf("corpus case %s: bit depth %d, want 16 or 24", c.name, c.bitDepth))
	case !c.lossless() && c.bitDepth != 16:
		panic(fmt.Sprintf("corpus case %s: lossy cases must be 16-bit, got %d", c.name, c.bitDepth))
	case max(int64(c.sampleRate)/8, int64(300+200*(c.channels-1)))*int64(c.samples) >= 1<<31:
		panic(fmt.Sprintf("corpus case %s: %d samples at %d Hz overflows the phase increment", c.name, c.samples, c.sampleRate))
	}
	amp := int64(16000) << (c.bitDepth - 16)
	bps := c.bytesPerSample()
	out := make([]byte, 0, c.samples*c.frameBytes())
	phases := make([]uint32, c.channels)
	n := int64(c.samples)
	rate := int64(c.sampleRate)
	for i := range n {
		for ch := range c.channels {
			f0 := int64(300 + 200*ch)
			f1 := rate / int64(8+2*ch)
			// Phase increment in 2^-32 cycles for the instantaneous frequency
			// f0 + (f1-f0)*i/n. The numerator is at most max(f0, f1)*n, which the
			// guard above keeps below 2^31, so the shift stays below 2^63.
			inc := ((f0*n + (f1-f0)*i) << 32) / (rate * n)
			v := isin(phases[ch], amp)
			phases[ch] += uint32(inc) // wraps by design: a phase accumulator
			switch bps {
			case 2:
				out = binary.LittleEndian.AppendUint16(out, uint16(v))
			case 3:
				u := uint32(v)
				out = append(out, byte(u), byte(u>>8), byte(u>>16))
			}
		}
	}
	return out
}

// encode runs the case's bridge encoder over pcm and returns the file bytes.
func encode(t *testing.T, c corpusCase, pcm []byte) []byte {
	t.Helper()
	var ws testutil.WriteSeeker
	var err error
	switch c.codec {
	case codecAAC:
		err = aacm4a.EncodeInterleaved(&ws, aacpcm.Config{SampleRate: c.sampleRate, BitDepth: c.bitDepth, Channels: c.channels}, pcm)
	case codecOpus:
		err = opusm4a.EncodeInterleaved(&ws, opusm4a.Config{SampleRate: c.sampleRate, Channels: c.channels, Bitrate: 64000 * c.channels}, pcm)
	case codecFLAC:
		err = flacm4a.EncodeInterleaved(&ws, flacm4a.Config{SampleRate: c.sampleRate, Channels: c.channels, BitDepth: c.bitDepth, CompressionLevel: 5}, pcm)
	}
	if err != nil {
		t.Fatalf("encode %s: %v", c.name, err)
	}
	return ws.Bytes()
}

// decode runs the case's bridge decoder over a file and returns the full decoded
// PCM, before any edit-list trim, together with the reader's Info.
func decode(t *testing.T, c corpusCase, data []byte) ([]byte, m4a.Info) {
	t.Helper()
	var (
		pcm  []byte
		info m4a.Info
		err  error
	)
	switch c.codec {
	case codecAAC:
		var d *aacpcm.Decoder
		d, info, err = aacm4a.NewDecoder(bytes.NewReader(data))
		if err == nil {
			pcm, err = io.ReadAll(d)
		}
	case codecOpus:
		pcm, info, err = opusm4a.DecodeInterleaved(bytes.NewReader(data))
	case codecFLAC:
		pcm, info, err = flacm4a.DecodeInterleaved(bytes.NewReader(data))
	}
	if err != nil {
		t.Fatalf("decode %s: %v", c.name, err)
	}
	return pcm, info
}

// facts is what the container says about itself, read from the boxes with the
// internal/box parsers rather than through the Reader under test. Those parsers
// are the ones the writer's marshalers and the Reader share, so a bug in them
// can agree with itself here; the signal checks and the ffmpeg cross-checks are
// what catch that.
type facts struct {
	brand          string
	topLevel       []string
	movieTimescale uint32
	movieDuration  uint64 // mvhd duration, in the movie timescale
	trackDuration  uint64 // tkhd duration, in the movie timescale
	mediaTimescale uint32
	mediaDuration  uint64
	hasEdit        bool
	editMediaTime  int64
	editSegment    uint64 // segment_duration, in the movie timescale
	sampleCount    uint32 // stsz sample_count: the number of access units
	sttsDuration   uint64 // sum of the stts sample_count * sample_delta runs
	sttsRuns       []box.SttsRun
	entryRate      int // sample entry samplerate; Info.SampleRate does not come from it
	entryChannels  int // sample entry channelcount, which the Reader overrides from the codec's own box
	entryBitDepth  int // sample entry samplesize
}

var (
	fourccMvhd = box.NewFourCC("mvhd")
	fourccTrak = box.NewFourCC("trak")
	fourccTkhd = box.NewFourCC("tkhd")
	fourccEdts = box.NewFourCC("edts")
	fourccElst = box.NewFourCC("elst")
	fourccMdia = box.NewFourCC("mdia")
	fourccMdhd = box.NewFourCC("mdhd")
	fourccMinf = box.NewFourCC("minf")
	fourccStbl = box.NewFourCC("stbl")
	fourccStsd = box.NewFourCC("stsd")
	fourccStsz = box.NewFourCC("stsz")
	fourccStts = box.NewFourCC("stts")
)

// inspect walks the top-level boxes and reads the single track's timing boxes
// and its stsz sample count.
func inspect(t *testing.T, data []byte) facts {
	t.Helper()
	var f facts
	var moov []byte
	err := box.WalkChildren(data, func(typ box.FourCC, body []byte) error {
		name := string(typ[:])
		f.topLevel = append(f.topLevel, name)
		switch name {
		case "ftyp":
			if len(body) >= 4 {
				f.brand = string(body[:4])
			}
		case "moov":
			moov = body
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking the top-level boxes of the %d-byte file (read so far: %v): %v", len(data), f.topLevel, err)
	}
	if moov == nil {
		t.Fatal("no moov box")
	}

	mvhd := child(t, moov, fourccMvhd)
	if f.movieTimescale, f.movieDuration, err = box.ParseMvhd(mvhd); err != nil {
		t.Fatalf("mvhd: %v", err)
	}

	trak := child(t, moov, fourccTrak)
	f.trackDuration = tkhdDuration(child(t, trak, fourccTkhd))
	if edts, ok, err := box.FindChild(trak, fourccEdts); err != nil {
		t.Fatalf("edts: %v", err)
	} else if ok {
		elst := child(t, edts, fourccElst)
		entries, err := box.ParseElst(elst)
		if err != nil {
			t.Fatalf("elst: %v", err)
		}
		// Own output and ffmpeg remuxes carry a single entry.
		if len(entries) > 0 {
			f.hasEdit, f.editSegment, f.editMediaTime = true, entries[0].SegmentDuration, entries[0].MediaTime
		}
	}
	mdia := child(t, trak, fourccMdia)
	f.mediaTimescale, f.mediaDuration, err = box.ParseMdhd(child(t, mdia, fourccMdhd))
	if err != nil {
		t.Fatalf("mdhd: %v", err)
	}
	stbl := child(t, child(t, mdia, fourccMinf), fourccStbl)
	if _, f.sampleCount, _, err = box.ParseStsz(child(t, stbl, fourccStsz)); err != nil {
		t.Fatalf("stsz: %v", err)
	}
	stts := child(t, stbl, fourccStts)
	if _, f.sttsDuration, err = box.ParseStts(stts); err != nil {
		t.Fatalf("stts: %v", err)
	}
	if f.sttsRuns, err = box.ParseSttsRuns(stts); err != nil {
		t.Fatalf("stts: %v", err)
	}
	// stsd body: version/flags, entry_count, then the one sample entry's box header.
	entry := child(t, stbl, fourccStsd)[16:]
	channels, rate, _, err := box.ParseAudioSampleEntry(entry)
	if err != nil {
		t.Fatalf("stsd: %v", err)
	}
	f.entryRate, f.entryChannels = int(rate), int(channels)
	f.entryBitDepth = int(binary.BigEndian.Uint16(entry[18:]))
	return f
}

// tkhdDuration reads the duration of a tkhd body, which box.ParseTkhd does not
// return: it follows version/flags, the creation and modification times (8 bytes
// each in version 1, else 4), track_ID and a reserved word.
func tkhdDuration(tkhd []byte) uint64 {
	if tkhd[0] == 1 {
		return binary.BigEndian.Uint64(tkhd[28:])
	}
	return uint64(binary.BigEndian.Uint32(tkhd[20:]))
}

func child(t *testing.T, payload []byte, typ box.FourCC) []byte {
	t.Helper()
	body, ok, err := box.FindChild(payload, typ)
	if err != nil {
		t.Fatalf("find %q: %v", typ[:], err)
	}
	if !ok {
		t.Fatalf("missing %q box", typ[:])
	}
	return body
}

// presentation returns the edit list's priming trim and presented length, both
// in media-timescale samples. Without an edit list, or with an empty edit
// (media_time -1), the whole media is presented.
func (f *facts) presentation() (start, length int64) {
	if !f.hasEdit || f.editMediaTime < 0 {
		return 0, int64(f.mediaDuration)
	}
	if f.movieTimescale == 0 {
		return f.editMediaTime, -1 // no length can be derived; the callers report it
	}
	seg := int64(f.editSegment) * int64(f.mediaTimescale) / int64(f.movieTimescale)
	return f.editMediaTime, seg
}

// record is the per-case baseline entry. No field depends on floating-point
// output, so it is identical on every architecture: lossy encoders may round
// differently per platform, but none of these facts depend on the bits they
// produce. PCMMD5 fingerprints the trimmed FLAC decode; checkSignal already
// requires that decode to equal the source, so it pins the corpus generator as
// much as the container. The lossy frame and duration fields follow the
// encoder's framing and flush, so a codec dependency bump can move them
// legitimately; regenerate and review the diff when it does.
//
// The format fields come from the file, not the corpus table, except that an Opus
// rate is always 48000. FLAC declares BitDepth and SourceSamples in STREAMINFO; for
// a lossy file they are the sample entry's samplesize and Info.PresentedSamples.
type record struct {
	Codec            codecName `json:"codec"`
	SampleRate       int       `json:"sample_rate"`
	Channels         int       `json:"channels"`
	BitDepth         int       `json:"bit_depth"`
	SourceSamples    int       `json:"source_samples"`
	Brand            string    `json:"brand"`
	TopLevelBoxes    []string  `json:"top_level_boxes"`
	Timescale        uint32    `json:"timescale"`
	MediaDuration    uint64    `json:"media_duration"`
	HasEditList      bool      `json:"has_edit_list"`
	EditMediaTime    int64     `json:"edit_media_time"`
	EditSegment      uint64    `json:"edit_segment_duration"`
	FrameCount       int       `json:"frame_count"`
	DecodedSamples   int       `json:"decoded_samples"`
	PresentedSamples int       `json:"presented_samples"`
	PCMMD5           string    `json:"pcm_md5,omitempty"`
}

// roundTrip is one case taken through encode, inspect, and decode, with the
// source and the edit-list-trimmed decode kept for the signal checks.
type roundTrip struct {
	src     []byte
	file    []byte
	trimmed []byte
	rec     record
}

func runCase(t *testing.T, c corpusCase) roundTrip {
	t.Helper()
	src := sourcePCM(c)
	file := encode(t, c, src)
	f := inspect(t, file)
	pcm, info := decode(t, c, file)

	fb := c.frameBytes()
	if len(pcm)%fb != 0 {
		t.Fatalf("decoded %d bytes, not a whole number of %d-byte frames", len(pcm), fb)
	}
	decoded := len(pcm) / fb
	start, length := f.presentation()

	rt := roundTrip{src: src, file: file}
	if end := (start + length) * int64(fb); start >= 0 && length >= 0 && end <= int64(len(pcm)) {
		rt.trimmed = pcm[start*int64(fb) : end]
	}
	rt.rec = record{
		Codec:            c.codec,
		SampleRate:       info.SampleRate,
		Channels:         info.Channels,
		BitDepth:         f.entryBitDepth,
		SourceSamples:    int(info.PresentedSamples),
		Brand:            f.brand,
		TopLevelBoxes:    f.topLevel,
		Timescale:        f.mediaTimescale,
		MediaDuration:    f.mediaDuration,
		HasEditList:      f.hasEdit,
		EditMediaTime:    f.editMediaTime,
		EditSegment:      f.editSegment,
		FrameCount:       info.FrameCount,
		DecodedSamples:   decoded,
		PresentedSamples: len(rt.trimmed) / fb,
	}
	if c.lossless() {
		fd, err := flacpcm.NewFrameDecoder(info.CodecConfig)
		if err != nil {
			t.Fatalf("STREAMINFO: %v", err)
		}
		si := fd.StreamInfo()
		rt.rec.BitDepth, rt.rec.SourceSamples = si.BitDepth, int(si.TotalSamples)
		sum := md5.Sum(rt.trimmed) //nolint:gosec // G401: fingerprint, not security.
		rt.rec.PCMMD5 = hex.EncodeToString(sum[:])
	}

	checkStructure(t, c, &f, &info)
	checkDeclaredFormat(t, c, &f, &info, &rt.rec)
	// mdhd declares how much media the track holds, and the decode is what the
	// frames actually hold, so the two must agree: an mdhd that overstates or
	// understates the media, or a demux that reads too few or too many frames,
	// breaks this even when the edit list still fits inside the decode. The stts
	// runs must sum to the same duration, which catches a sample table whose
	// durations do not add up to mdhd (for example FLAC's short last block timed
	// as a full one). Every unit lasts the same except a shorter last one, which
	// catches runs reordered with the same sum. (NewReader already rejects an stts
	// sample count that disagrees with stsz.)
	// Info.FrameCount is reported rather than used to bound the decode, so it is
	// checked against the stsz sample count directly.
	if uint64(decoded) != f.mediaDuration {
		t.Errorf("decoded %d samples per channel, but mdhd declares %d", decoded, f.mediaDuration)
	}
	if f.sttsDuration != f.mediaDuration {
		t.Errorf("stts durations sum to %d, but mdhd declares %d", f.sttsDuration, f.mediaDuration)
	}
	if r := f.sttsRuns; len(r) != 1 && (len(r) != 2 || r[1].Count != 1 || r[1].Delta >= r[0].Delta) {
		t.Errorf("stts runs %v, want equal durations with at most one shorter unit at the end", r)
	}
	if info.FrameCount != int(f.sampleCount) {
		t.Errorf("Info.FrameCount %d, but stsz holds %d samples", info.FrameCount, f.sampleCount)
	}
	if rt.trimmed == nil {
		t.Fatalf("edit list [%d, +%d) samples falls outside the %d decoded samples", start, length, decoded)
	}
	return rt
}

// checkStructure asserts the invariants of this writer's output, independent of
// the baseline. Some are policy rather than format rules (equal movie and media
// timescales, no edit list on FLAC), so it does not apply to other muxers' files.
func checkStructure(t *testing.T, c corpusCase, f *facts, info *m4a.Info) {
	t.Helper()
	if len(f.topLevel) == 0 || f.topLevel[0] != "ftyp" {
		t.Errorf("top-level boxes %v: ftyp must come first", f.topLevel)
	}
	for _, want := range []string{"moov", "mdat"} {
		if !slices.Contains(f.topLevel, want) {
			t.Errorf("top-level boxes %v: missing %s", f.topLevel, want)
		}
	}
	if f.movieTimescale != f.mediaTimescale {
		t.Errorf("movie timescale %d != media timescale %d", f.movieTimescale, f.mediaTimescale)
	}
	if int(f.mediaTimescale) != c.sampleRate {
		t.Errorf("media timescale %d, want the %d Hz sample rate", f.mediaTimescale, c.sampleRate)
	}

	start, length := f.presentation()
	switch {
	case c.lossless() && f.hasEdit:
		t.Errorf("FLAC file carries an edit list (media_time %d); FLAC has no priming to trim", f.editMediaTime)
	case !c.lossless() && !f.hasEdit:
		t.Error("lossy file has no edit list, so its priming is presented as audio")
	}
	if length != int64(c.samples) {
		t.Errorf("presented length %d samples, want the %d-sample source", length, c.samples)
	}
	if start != info.EncoderDelay {
		t.Errorf("edit media_time %d != Info.EncoderDelay %d", start, info.EncoderDelay)
	}
	if info.PresentedSamples != int64(c.samples) {
		t.Errorf("Info.PresentedSamples %d, want the %d-sample source", info.PresentedSamples, c.samples)
	}
	if int64(f.mediaDuration) < start+length {
		t.Errorf("media duration %d cannot cover the edit [%d, +%d)", f.mediaDuration, start, length)
	}
	wantDur := time.Duration(length) * time.Second / time.Duration(c.sampleRate)
	if d := info.Duration - wantDur; d < -time.Microsecond || d > time.Microsecond {
		t.Errorf("Info.Duration %v, want %v", info.Duration, wantDur)
	}
}

// checkDeclaredFormat asserts that the format the file declares is the case's, and
// that the sample entry's rate, channel count and samplesize, the mvhd and tkhd
// durations and the dOps PreSkip, which repeat values held elsewhere, agree with it.
func checkDeclaredFormat(t *testing.T, c corpusCase, f *facts, info *m4a.Info, rec *record) {
	t.Helper()
	if rec.SampleRate != c.sampleRate || rec.Channels != c.channels || rec.BitDepth != c.bitDepth || rec.SourceSamples != c.samples {
		t.Errorf("file declares %d Hz, %d ch, %d-bit, %d samples, want %d Hz, %d ch, %d-bit, %d samples",
			rec.SampleRate, rec.Channels, rec.BitDepth, rec.SourceSamples, c.sampleRate, c.channels, c.bitDepth, c.samples)
	}
	// Every corpus rate fits the 16-bit samplerate; above that FLAC writes a reduced one.
	if f.entryRate != c.sampleRate || f.entryChannels != c.channels || f.entryBitDepth != c.bitDepth {
		t.Errorf("sample entry declares %d Hz, %d ch, %d-bit, want %d Hz, %d ch, %d-bit",
			f.entryRate, f.entryChannels, f.entryBitDepth, c.sampleRate, c.channels, c.bitDepth)
	}
	// The movie and media timescales are equal here (checkStructure), so the header
	// durations are the presented length itself.
	if want := uint64(c.samples); f.movieDuration != want || f.trackDuration != want {
		t.Errorf("mvhd and tkhd durations %d and %d, want the presented length %d", f.movieDuration, f.trackDuration, want)
	}
	if c.codec == codecOpus {
		dops, err := box.ParseDops(info.CodecConfig)
		if err != nil {
			t.Fatalf("dOps: %v", err)
		}
		if int64(dops.PreSkip) != f.editMediaTime {
			t.Errorf("dOps PreSkip %d != edit media_time %d", dops.PreSkip, f.editMediaTime)
		}
	}
}

// drift lists the baseline fields that differ, one line per field by JSON name.
func drift(got, want *record) []string {
	var out []string
	w := reflect.ValueOf(want).Elem()
	for field, v := range reflect.ValueOf(got).Elem().Fields() {
		if gv, wv := v.Interface(), w.FieldByIndex(field.Index).Interface(); !reflect.DeepEqual(gv, wv) {
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			out = append(out, fmt.Sprintf("%s: got %v, want %v", name, gv, wv))
		}
	}
	return out
}

func TestDriftNamesOnlyChangedFields(t *testing.T) {
	want := record{Codec: codecFLAC, TopLevelBoxes: []string{"ftyp", "mdat", "moov"}, FrameCount: 3, PCMMD5: "aa"}
	got := want
	got.TopLevelBoxes = []string{"ftyp", "moov", "mdat"}
	got.PCMMD5 = "bb"
	lines := []string{"top_level_boxes: got [ftyp moov mdat], want [ftyp mdat moov]", "pcm_md5: got bb, want aa"}
	if d := drift(&got, &want); !slices.Equal(d, lines) {
		t.Errorf("drift = %q, want %q", d, lines)
	}
}

func rms(x []float64) float64 {
	if len(x) == 0 {
		return 0
	}
	var sum float64
	for _, v := range x {
		sum += v * v
	}
	return math.Sqrt(sum / float64(len(x)))
}

// minCorrelation is the floor for a lossy decode's peak correlation with the
// source. It is loose on purpose: this is a gross-breakage and alignment probe,
// and perceptual quality is gated in the codec repos.
const minCorrelation = 0.9

// maxLag bounds the alignment search. It resolves a small mistrim; a larger
// one, or a decode that no longer resembles the source, shows up as a peak
// below minCorrelation instead.
const maxLag = 16

// checkSignal compares a trimmed decode with the source: bit-exact for FLAC, and
// for the lossy codecs, on every channel, aligned at lag 0 (a mistrimmed edit
// list shifts the peak) with RMS within a factor of two. Each channel follows
// its own chirp, so a channel swap or corruption decorrelates that channel.
func checkSignal(t *testing.T, c corpusCase, src, trimmed []byte) {
	t.Helper()
	if c.lossless() {
		if !bytes.Equal(trimmed, src) {
			t.Errorf("lossless round trip differs from the source (%d vs %d bytes)", len(trimmed), len(src))
		}
		return
	}
	for ch := range c.channels {
		a, b := testutil.ChannelS16(src, c.channels, ch), testutil.ChannelS16(trimmed, c.channels, ch)
		bestLag, best := 0, math.Inf(-1)
		for lag := -maxLag; lag <= maxLag; lag++ {
			if v := testutil.NormXCorr(a, b, lag); v > best {
				best, bestLag = v, lag
			}
		}
		switch {
		case best < minCorrelation:
			t.Errorf("channel %d: peak correlation %.4f < %.2f within +-%d samples: the decode is shifted further than that or no longer resembles the source",
				ch, best, minCorrelation, maxLag)
		case bestLag != 0:
			t.Errorf("channel %d: decode is shifted %d samples against the source; the edit-list trim is off", ch, bestLag)
		}
		if in, out := rms(a), rms(b); out < 0.5*in || out > 2*in {
			t.Errorf("channel %d: decoded RMS %.0f outside [0.5, 2] x source RMS %.0f", ch, out, in)
		}
	}
}

func TestContainerIntegrity(t *testing.T) {
	got := make(map[string]record, len(corpus))
	for _, c := range corpus {
		t.Run(c.name, func(t *testing.T) {
			rt := runCase(t, c)
			checkSignal(t, c, rt.src, rt.trimmed)
			got[c.name] = rt.rec
		})
	}
	if t.Failed() {
		return
	}
	// A -run filter selects only some cases. Comparing that subset would report
	// every other case as missing, and writing it would drop them from the file.
	if len(got) != len(corpus) {
		if *update {
			t.Fatalf("-update needs the whole corpus (%d of %d cases ran); drop the subtest filter", len(got), len(corpus))
		}
		t.Logf("%d of %d cases ran; skipping the baseline comparison", len(got), len(corpus))
		return
	}

	if *update {
		out, err := json.MarshalIndent(got, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(baselinePath), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(baselinePath, append(out, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %s", baselinePath)
		return
	}

	raw, err := os.ReadFile(baselinePath)
	if err != nil {
		t.Fatalf("read baseline (regenerate with -update): %v", err)
	}
	var want map[string]record
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatalf("parse %s: %v", baselinePath, err)
	}
	for name := range want {
		if _, ok := got[name]; !ok {
			t.Errorf("baseline case %s is no longer in the corpus; regenerate with -update", name)
		}
	}
	for name, g := range got {
		w, ok := want[name]
		if !ok {
			t.Errorf("case %s has no baseline entry; regenerate with -update", name)
			continue
		}
		if d := drift(&g, &w); len(d) > 0 {
			t.Errorf("%s drifted from the baseline:\n  %s\nIf the change is intended, regenerate with -update and review the diff.", name, strings.Join(d, "\n  "))
		}
	}
}
