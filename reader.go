// SPDX-License-Identifier: MIT

package m4a

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/tphakala/go-m4a/internal/box"
)

// Info summarizes an MP4/M4A file's single audio track (AAC-LC, Opus, or FLAC),
// populated by NewReader from the moov metadata. The fields come straight from the
// file's own sample tables, the codec-specific box (esds, dOps, or dfLa), and the
// edit list; Codec reports which codec, and CodecConfig carries its configuration.
type Info struct {
	// SampleRate is the audio sample rate in Hz, derived from the ASC and, when
	// the ASC does not carry an explicit rate, the mp4a AudioSampleEntry.
	SampleRate int

	// Channels is the channel count the file declares, normally 1 (mono) or 2
	// (stereo). FLAC and surround Opus have more; for Opus it is normally the
	// dOps count. NewReader does not cap it, and a malformed file can declare up to
	// 65535 whatever the codec, so check it before sizing anything by it.
	Channels int

	// Codec identifies the audio codec of the selected track: CodecAACLC,
	// CodecOpus, or CodecFLAC. For an AAC track it reflects the container's MPEG-4
	// Audio family indication, not a verified AAC profile: an HE-AAC or HE-AACv2
	// track also reports CodecAACLC, and the decoder is what rejects it. See
	// CodecAACLC.
	Codec Codec

	// OpusOutputGain is the dOps OutputGain in signed Q7.8 dB (256 means
	// +1 dB). It is zero for other codecs.
	OpusOutputGain int16

	// ASC is the MPEG-4 AudioSpecificConfig from the esds DecoderSpecificInfo,
	// suitable for go-aac's pcm.WithRawStream. It is set for any MPEG-4 Audio track
	// the reader labels CodecAACLC (HE-AAC and HE-AACv2 included, since the reader
	// does not verify the profile); it is nil for Opus and FLAC. Info returns a
	// fresh copy.
	ASC []byte

	// CodecConfig is the codec-specific configuration recovered from the sample
	// entry: the AudioSpecificConfig for a CodecAACLC track (same bytes as ASC, and
	// preserved for HE-AAC too, which the decoder rather than the reader rejects),
	// the OpusSpecificBox (dOps) body for Opus, or the FLAC STREAMINFO metadata
	// block for FLAC. It is what a codec bridge passes to its decoder. Info returns
	// a fresh copy.
	//
	// A dOps body whose channel mapping family (byte 10) is not 0 includes the
	// channel mapping table that follows the family. The reader checks neither, so a
	// decoder has to.
	CodecConfig []byte

	// FrameCount is the number of access units (MP4 "samples") in the track.
	FrameCount int

	// EncoderDelay is the number of leading decoded samples per channel, at
	// SampleRate, to skip: the media_time of the first non-empty edit in the edit
	// list, else the Opus dOps PreSkip, else 0. An edit-list value is clamped to the
	// media length and, when the media timescale differs from SampleRate, rescaled and
	// rounded down (the same rounding as SeekTime's skip). The media length is what
	// the file declares, so the value is still untrusted input for arithmetic. An
	// edit-list value reads 0 when the file declares no media length (the sample
	// durations sum to zero and the mdhd duration is zero) or no media timescale (an
	// mdhd timescale of 0, or no mdhd); the Opus pre-skip fallback is reported as
	// written in every case. Leading empty edits (media_time -1) do not zero it; they
	// are StartOffset.
	EncoderDelay int64

	// PresentedSamples is the number of decoded samples per channel, at SampleRate,
	// to keep after skipping EncoderDelay: the presented audio, without the trailing
	// padding when the edit list excludes it. It is 0 when the file declares no
	// media timescale or no media length, or when the window is empty, which for an
	// Opus file without an edit list includes media that ends less than one media
	// tick after the pre-skip. When the media timescale differs from SampleRate,
	// both edges round down to a sample, so the count can differ slightly from
	// Duration at SampleRate and SeekTime can land on the sample after the last one
	// kept. The decoder may return fewer samples than the file declares, so bound
	// both fields by its output. For an edit list that SeekTime does not support, it
	// is the sum of the edits taken from the start of the first one and cut at the
	// media end, and skip-and-keep does not reproduce the presentation.
	PresentedSamples int64

	// Duration is the presented media length from the edit list window, excluding
	// any leading empty edit, rounded down to the nanosecond; use PresentedSamples
	// to trim decoded audio. Without an edit list it is the media length less the
	// Opus pre-skip (rounded up to a media tick), and a fragmented stream's
	// open-ended edit runs to the end of its fragments. SeekTime accepts the times
	// in [0, Duration), except that a time within half a media tick of Duration
	// rounds to the end and is refused. For an edit list that SeekTime does not
	// support (its documentation lists them) it is the sum of the presented edits.
	Duration time.Duration

	// StartOffset is the presentation time of the first presented sample: the
	// summed leading empty edits of the edit list. It is 0 for most files.
	StartOffset time.Duration

	// Brand is the ftyp major brand.
	Brand string
}

// Reader demuxes an MP4/M4A file (AAC-LC, Opus, or FLAC) into its access units,
// handling both a plain file (ftyp/moov/mdat) and a fragmented (CMAF) stream (an
// init segment followed by moof/mdat media segments). NewReader parses the moov
// metadata up front, and for a fragmented stream also lays out the samples the
// movie fragments carry; ReadFrame then returns each access unit in order from
// its computed (offset, size). Frames are read through a read-ahead window of up
// to 64 KiB, so a forward read seeks and reads once per window rather than once
// per access unit (a frame larger than half the window is read on its own), and
// the stream's bytes must not change after NewReader. NewReader itself reads box
// headers and small box bodies through a smaller window (openWindowSize) that it
// drops on return. The reader is not safe for concurrent use, and ReadFrame,
// RawStream, and their shared cursor advance together.
type Reader struct {
	r         io.ReadSeeker
	streamLen int64
	info      Info

	// maxBoxBuffer caps how many bytes a single box body may be allocated and read
	// into, guarding against a sparse or truncated file that declares a huge body.
	// 0 or less disables the cap. Set from NewReader options; consulted by
	// readSection and buildFragmentGeometry.
	maxBoxBuffer int64

	// Sample geometry. Exactly one of sizes (per-sample) or constSize (constant
	// size, sizes nil) describes the access-unit lengths. samplesPerChunk and
	// chunkOffsets are indexed by chunk; both are bounded by the chunk-offset
	// table length.
	sizes           []uint32
	constSize       uint32
	sampleCount     int
	samplesPerChunk []int64
	chunkOffsets    []int64

	// Running cursor shared by ReadFrame and RawStream, advanced one access unit
	// at a time so sequential reads are O(N) overall rather than O(N^2).
	nextSample    int
	curChunk      int
	sampleInChunk int64
	curOffset     int64

	// Frame read-ahead window (see window), allocated on the first frame read
	// (tests preset a smaller one).
	win window

	// Sample timing for SeekTime, built at open by setPresentation. timeRuns is
	// run-length (one 8-byte run per stretch of equal durations, never a per-sample
	// array), timescale is the media timescale and window the presented window the
	// edit list resolves to, which also feeds Info.
	timeRuns  []box.SttsRun
	timescale uint32
	window    presentation
}

// Box and brand codes the reader matches while walking the tree.
var (
	fourccMoov = box.NewFourCC("moov")
	fourccTrak = box.NewFourCC("trak")
	fourccTkhd = box.NewFourCC("tkhd")
	fourccMvhd = box.NewFourCC("mvhd")
	fourccMvex = box.NewFourCC("mvex")
	fourccEdts = box.NewFourCC("edts")
	fourccElst = box.NewFourCC("elst")
	fourccMdia = box.NewFourCC("mdia")
	fourccMdhd = box.NewFourCC("mdhd")
	fourccHdlr = box.NewFourCC("hdlr")
	fourccMinf = box.NewFourCC("minf")
	fourccStbl = box.NewFourCC("stbl")
	fourccStsd = box.NewFourCC("stsd")
	fourccStts = box.NewFourCC("stts")
	fourccStsc = box.NewFourCC("stsc")
	fourccStsz = box.NewFourCC("stsz")
	fourccStz2 = box.NewFourCC("stz2")
	fourccStco = box.NewFourCC("stco")
	fourccCo64 = box.NewFourCC("co64")
	fourccEsds = box.NewFourCC("esds")

	fourccMp4a = box.NewFourCC("mp4a")
	fourccOpus = box.NewFourCC("Opus")
	fourccFlac = box.NewFourCC("fLaC")
	fourccDops = box.NewFourCC("dOps")
	fourccDfla = box.NewFourCC("dfLa")
	fourccSoun = box.NewFourCC("soun")

	fourccFtyp = box.NewFourCC("ftyp")
	fourccMoof = box.NewFourCC("moof")
)

// DefaultMaxBoxBuffer is the default ceiling, in bytes, on how much a single box
// body (moov, ftyp, or a fragment's moof) the reader will allocate and read for
// untrusted input. It bounds the memory a crafted file can drive the reader to
// allocate up front: every box length is already bounded by the stream length,
// but a sparse file can report a large stream length while backing almost none of
// it, so a body declared at several gigabytes would otherwise allocate that much
// before the (sparse, zero-filled) read succeeds. 256 MiB clears any realistic
// container by a wide margin (even a full day of AAC keeps its moov to a few tens
// of megabytes) while keeping a hostile allocation bounded. Override it per reader
// with WithMaxBoxBuffer, including WithMaxBoxBuffer(0) to lift the cap entirely.
const DefaultMaxBoxBuffer = 256 << 20

// frameWindowSize is the size, in bytes, of the read-ahead window frames are
// read through. Reading one access unit at a time cost a Seek and a Read per
// unit, two syscalls each on an *os.File: about 2830 for an 846 KiB AAC clip,
// measured at 8 to 20 ms per cold decode on a Raspberry Pi 5 SD card (issue
// #80). With 64 KiB the same clip takes about 14 refills, the window holds
// several FLAC frames, and the cost per Reader stays bounded. A network source
// pays up to 64 KiB of transfer for the first read after a jump, or one frame
// when it is larger than half the window. The size is a constant, capped only by
// the stream length, never by a claim in the file. NewReader's own reads use the
// smaller openWindowSize.
const frameWindowSize = 64 << 10

// readerConfig holds the resolved NewReader options.
type readerConfig struct {
	maxBoxBuffer int64
	// openWindow is the size of NewReader's open-time window: openWindowSize unless
	// a test overrides it.
	openWindow int
}

// ReaderOption configures a Reader at construction. Pass options to NewReader.
type ReaderOption func(*readerConfig)

// WithMaxBoxBuffer sets the ceiling, in bytes, on how large a single box body may
// be before NewReader refuses it with a wrapped ErrBoxTooLarge. It applies
// uniformly to the moov and ftyp bodies and to each fragment's moof body. A value
// of 0 or less disables the cap, restoring the pre-limit behavior of allocating
// whatever length a box declares (still bounded by the stream length and, on a
// 32-bit build, by the addressable-slice ceiling). The default is
// DefaultMaxBoxBuffer.
func WithMaxBoxBuffer(n int64) ReaderOption {
	return func(c *readerConfig) {
		c.maxBoxBuffer = n
	}
}

// NewReader reads and parses the moov metadata from r and returns a Reader
// positioned at the first access unit. It locates moov whether it precedes or
// follows mdat, selects the first "soun" track carrying a supported sample entry
// (mp4a AAC-LC, Opus, or fLaC), and builds the sample geometry from the
// stsc/stsz/stco tables. When r is a fragmented (CMAF) stream (moof boxes present),
// it instead reads the init segment's sample entry and lays out the samples the
// movie fragments carry. It returns a wrapped ErrCorrupt for malformed input and a
// wrapped ErrUnsupported for well-formed input outside scope (no supported audio
// track, an unsupported codec, or an AAC object type that is not MPEG-4 Audio).
// A failure of the underlying reader is returned wrapped with its cause, and a
// stream that ends before the length its Seek from the end reported (a file cut
// short after that Seek) is a wrapped io.ErrUnexpectedEOF, not io.EOF.
//
// Options tune the reader; WithMaxBoxBuffer sets how large a single box body may
// be before NewReader refuses it with a wrapped ErrBoxTooLarge, guarding against a
// sparse or truncated file that declares a body it does not physically back.
func NewReader(r io.ReadSeeker, opts ...ReaderOption) (*Reader, error) {
	if r == nil {
		return nil, errors.New("go-m4a: nil reader")
	}
	cfg := readerConfig{maxBoxBuffer: DefaultMaxBoxBuffer, openWindow: openWindowSize}
	for _, opt := range opts {
		opt(&cfg)
	}
	streamLen, err := r.Seek(0, io.SeekEnd)
	if err != nil {
		return nil, fmt.Errorf("go-m4a: seek end: %w", err)
	}
	if streamLen < 0 {
		return nil, fmt.Errorf("go-m4a: negative stream length %d: %w", streamLen, ErrCorrupt)
	}

	src := &openReader{r: r, end: streamLen, win: newWindow(cfg.openWindow, streamLen)}
	brand, moovPayload, moofs, err := scanTopLevel(src, cfg.maxBoxBuffer)
	if err != nil {
		return nil, err
	}

	rd := &Reader{r: r, streamLen: streamLen, maxBoxBuffer: cfg.maxBoxBuffer}
	rd.info.Brand = brand
	if len(moofs) > 0 {
		if err := rd.parseFragmented(moovPayload, moofs, src); err != nil {
			return nil, err
		}
	} else if err := rd.parseMoov(moovPayload); err != nil {
		return nil, err
	}
	rd.resetCursor()
	return rd, nil
}

// moofExtent locates one top-level moof box: its file offset (the base for
// default-base-is-moof resolution) plus the body-slice bounds scanTopLevel
// already parsed and bounds-checked, so the demux path reads each fragment body
// without re-reading and re-parsing the moof header.
type moofExtent struct {
	offset    int64 // moof box start
	bodyStart int64 // first byte after the moof header
	bodyLen   int64 // moof body length
}

// scanTopLevel walks the top-level boxes of src, returning the ftyp major brand,
// the moov box body, and the extent of every top-level moof box. A non-empty
// moofs slice marks fragmented (CMAF) input, which NewReader demuxes through the
// movie fragments rather than the moov sample tables. styp, sidx, and mfra are
// skipped; a missing moov is ErrCorrupt.
func scanTopLevel(src *openReader, maxBoxBuffer int64) (brand string, moovPayload []byte, moofs []moofExtent, err error) {
	streamLen := src.end
	var moov []byte
	// One buffer reused for every top-level box header instead of a fresh allocation
	// per box: box.ParseHeader copies the fields it keeps and does not retain its
	// argument, so the bytes are free to be overwritten on the next box. The buffer
	// escapes to the heap once (the window's read can pass it to io.ReadFull through
	// the reader interface), but that is a single allocation amortized over every box
	// rather than one per box. A full header is 16 bytes; trailing bytes shorter than
	// that read into the prefix.
	var hdrBuf [16]byte
	for off := int64(0); off < streamLen; {
		remaining := streamLen - off
		if remaining < 8 {
			break // trailing bytes too small to be a box header; tolerate as padding
		}
		hdrLen := int64(16)
		if remaining < 16 {
			hdrLen = remaining
		}
		head := hdrBuf[:hdrLen]
		if rerr := src.read(off, head); rerr != nil {
			return "", nil, nil, fmt.Errorf("go-m4a: read box header at %d: %w", off, rerr)
		}
		h, perr := box.ParseHeader(head)
		if perr != nil {
			return "", nil, nil, fmt.Errorf("go-m4a: %w: %w", perr, ErrCorrupt)
		}
		total := h.Total
		if h.ToEnd {
			total = remaining
		}
		if total < h.HeaderLen || total > remaining {
			return "", nil, nil, fmt.Errorf("go-m4a: box %q at %d runs past stream: %w", h.Type, off, ErrCorrupt)
		}

		switch h.Type {
		case fourccMoof:
			moofs = append(moofs, moofExtent{offset: off, bodyStart: off + h.HeaderLen, bodyLen: total - h.HeaderLen})
		case fourccFtyp:
			body, berr := readSection(src, off+h.HeaderLen, total-h.HeaderLen, maxBoxBuffer)
			if berr != nil {
				return "", nil, nil, fmt.Errorf("go-m4a: read ftyp: %w", berr)
			}
			if len(body) >= 4 {
				brand = string(body[:4])
			}
		case fourccMoov:
			body, berr := readSection(src, off+h.HeaderLen, total-h.HeaderLen, maxBoxBuffer)
			if berr != nil {
				return "", nil, nil, fmt.Errorf("go-m4a: read moov: %w", berr)
			}
			moov = body
		}
		off += total
	}
	if moov == nil {
		return "", nil, nil, fmt.Errorf("go-m4a: no moov box: %w", ErrCorrupt)
	}
	return brand, moov, moofs, nil
}

// readSection reads exactly n bytes at off. n is a header size or a box
// length the caller has already bounded against streamLen, so it never exceeds the
// logical file size, but that is not a physical bound: a sparse file reports a
// large streamLen while backing almost none of it. limit, when positive, caps n
// as a memory guard, rejecting a body above it with a wrapped ErrBoxTooLarge before
// the allocation rather than letting a declared-but-unbacked length drive a large
// make.
func readSection(src *openReader, off, n, limit int64) ([]byte, error) {
	if n < 0 {
		return nil, fmt.Errorf("negative length %d: %w", n, ErrCorrupt)
	}
	if limit > 0 && n > limit {
		// The box body is larger than the caller's box-buffer budget. This is a
		// memory-exhaustion guard, not a malformation, so it wraps ErrBoxTooLarge
		// rather than ErrCorrupt; the remedy is a larger WithMaxBoxBuffer. It sits
		// below the maxInt ceiling: on a 32-bit build a body between limit and maxInt
		// is caught here first.
		return nil, fmt.Errorf("section length %d exceeds the %d-byte box-buffer limit: %w", n, limit, ErrBoxTooLarge)
	}
	if n > maxInt {
		// A >2 GiB box on a 32-bit build would panic make() or truncate; reject
		// it as corrupt rather than crash. Wrap ErrCorrupt so a caller
		// classifying with errors.Is catches it like any other malformation.
		return nil, fmt.Errorf("section length %d exceeds addressable memory: %w", n, ErrCorrupt)
	}
	buf := make([]byte, n)
	if err := src.read(off, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

// track collects the fields the reader extracts from one trak while deciding
// whether it is the AAC-LC audio track to demux.
type track struct {
	handler box.FourCC
	codec   box.FourCC // first stsd sample-entry type
	haveSE  bool       // a first sample entry was parsed
	trackID uint32     // tkhd track_ID, used to bind movie fragments to this track

	asc          []byte // AAC-LC AudioSpecificConfig (esds); nil for Opus/FLAC
	objectType   byte   // AAC-LC esds objectTypeIndication
	codecConfig  []byte // codec-specific config: ASC (AAC), dOps body (Opus), STREAMINFO (FLAC)
	opusPreSkip  uint16 // Opus dOps PreSkip, the pre-skip analog of the AAC encoder delay
	opusGain     int16  // Opus dOps OutputGain
	seChannels   uint16
	seSampleRate uint32

	stsc []byte
	stsz []byte
	stco []byte
	co64 []byte
	stts []byte
	seen struct{ stsc, stsz, stz2, stco, co64 bool }

	mdhdTS  uint32
	mdhdDur uint64

	edits []box.ElstEntry
}

// selectSounTrack keeps the first supported soun track while walking a moov's
// trak children. chosen holds the pick (nil until found); sawSoun records that a
// soun handler was seen at all, so the caller can tell an unsupported codec apart
// from a file with no audio track. Shared by parseMoov and parseInitMoov so the
// plain and fragmented selection paths cannot drift.
func selectSounTrack(trak []byte, chosen **track, sawSoun *bool) error {
	if *chosen != nil {
		return nil // already have the track we want
	}
	tr, err := parseTrak(trak)
	if err != nil {
		return err
	}
	if tr.handler == fourccSoun {
		*sawSoun = true
		if isSupportedCodec(tr.codec) {
			*chosen = tr
		}
	}
	return nil
}

// errNoSupportedSoun builds the track-selection failure shared by parseMoov and
// parseInitMoov. sawSoun distinguishes an audio track with an unsupported codec
// from a file with no audio track; both cases wrap ErrUnsupported.
func errNoSupportedSoun(sawSoun bool) error {
	if sawSoun {
		return fmt.Errorf("go-m4a: audio track codec is not mp4a, Opus, or fLaC: %w", ErrUnsupported)
	}
	return fmt.Errorf("go-m4a: no supported audio track: %w", ErrUnsupported)
}

// parseMoov walks the moov box, reads the movie header, rejects fragmented
// files (an mvex box), then selects the first supported "soun" track (mp4a
// AAC-LC, Opus, or fLaC) and builds its sample geometry.
func (rd *Reader) parseMoov(moov []byte) error {
	var movieTS uint32
	var chosen *track
	var sawSoun bool

	err := box.WalkChildren(moov, func(typ box.FourCC, body []byte) error {
		switch typ {
		case fourccMvhd:
			ts, _, perr := box.ParseMvhd(body)
			if perr != nil {
				return perr
			}
			movieTS = ts
		case fourccMvex:
			return fmt.Errorf("go-m4a: fragmented input (mvex): %w", ErrUnsupported)
		case fourccTrak:
			return selectSounTrack(body, &chosen, &sawSoun)
		}
		return nil
	})
	if err != nil {
		return wrapParse(err)
	}
	if chosen == nil {
		return errNoSupportedSoun(sawSoun)
	}

	return rd.applyTrack(chosen, movieTS)
}

// parseTrak walks one trak box, collecting its handler type, edit list, media
// header, sample-entry codec, and sample tables into a track value.
func parseTrak(trak []byte) (*track, error) {
	tr := &track{}
	err := box.WalkChildren(trak, func(typ box.FourCC, body []byte) error {
		switch typ {
		case fourccTkhd:
			id, perr := box.ParseTkhd(body)
			if perr != nil {
				return perr
			}
			tr.trackID = id
		case fourccEdts:
			return parseEdts(body, tr)
		case fourccMdia:
			return parseMdia(body, tr)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return tr, nil
}

// parseEdts reads the edit list from an edts box.
func parseEdts(edts []byte, tr *track) error {
	body, found, err := box.FindChild(edts, fourccElst)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	edits, perr := box.ParseElst(body)
	if perr != nil {
		return perr
	}
	tr.edits = edits
	return nil
}

// parseMdia walks an mdia box, reading the media header, the handler type, and
// descending into minf > stbl.
func parseMdia(mdia []byte, tr *track) error {
	return box.WalkChildren(mdia, func(typ box.FourCC, body []byte) error {
		switch typ {
		case fourccMdhd:
			ts, dur, perr := box.ParseMdhd(body)
			if perr != nil {
				return perr
			}
			tr.mdhdTS, tr.mdhdDur = ts, dur
		case fourccHdlr:
			ht, perr := box.ParseHdlr(body)
			if perr != nil {
				return perr
			}
			tr.handler = ht
		case fourccMinf:
			stbl, found, ferr := box.FindChild(body, fourccStbl)
			if ferr != nil {
				return ferr
			}
			if !found {
				return nil
			}
			return parseStbl(stbl, tr)
		}
		return nil
	})
}

// parseStbl collects the sample-table boxes and the codec sample entry from an
// stbl box. It does not yet validate cross-table consistency; applyTrack does.
func parseStbl(stbl []byte, tr *track) error {
	return box.WalkChildren(stbl, func(typ box.FourCC, body []byte) error {
		switch typ {
		case fourccStsd:
			return parseStsd(body, tr)
		case fourccStts:
			tr.stts = body
		case fourccStsc:
			tr.stsc, tr.seen.stsc = body, true
		case fourccStsz:
			tr.stsz, tr.seen.stsz = body, true
		case fourccStz2:
			tr.seen.stz2 = true
		case fourccStco:
			tr.stco, tr.seen.stco = body, true
		case fourccCo64:
			tr.co64, tr.seen.co64 = body, true
		}
		return nil
	})
}

// isSupportedCodec reports whether the sample-entry fourCC is one this reader can
// demux: mp4a (AAC-LC), Opus, or fLaC.
func isSupportedCodec(codec box.FourCC) bool {
	return codec == fourccMp4a || codec == fourccOpus || codec == fourccFlac
}

// parseStsd reads the first sample entry from an stsd box, recording its codec,
// the shared AudioSampleEntry fields, and the codec-specific configuration box:
// esds (AAC-LC), dOps (Opus), or dfLa (FLAC).
func parseStsd(stsd []byte, tr *track) error {
	// stsd body: version/flags(4) + entry_count(4), then the sample entries.
	if len(stsd) < 8 {
		return fmt.Errorf("go-m4a: stsd too short: %d bytes: %w", len(stsd), ErrCorrupt)
	}
	entries := stsd[8:]
	h, err := box.ParseHeader(entries)
	if err != nil {
		return err
	}
	if h.ToEnd || h.Total < h.HeaderLen || h.Total > int64(len(entries)) {
		return fmt.Errorf("go-m4a: stsd sample entry runs past box: %w", ErrCorrupt)
	}
	tr.codec = h.Type
	tr.haveSE = true
	if !isSupportedCodec(h.Type) {
		return nil // an unsupported codec; track selection rejects it later
	}

	// Every supported codec uses the same AudioSampleEntry fixed fields; only the
	// codec-specific child box differs.
	se := entries[h.HeaderLen:h.Total]
	ch, rate, childOff, err := box.ParseAudioSampleEntry(se)
	if err != nil {
		return err
	}
	tr.seChannels = ch
	tr.seSampleRate = rate
	children := se[childOff:]

	switch h.Type {
	case fourccMp4a:
		return parseMp4aConfig(children, tr)
	case fourccOpus:
		return parseOpusConfig(children, tr)
	case fourccFlac:
		return parseFlacConfig(children, tr)
	}
	return nil
}

// parseMp4aConfig reads the AAC AudioSpecificConfig from the mp4a sample entry's
// esds child, when present, into tr.
func parseMp4aConfig(children []byte, tr *track) error {
	// afconvert follows esds with a sibling box, so find it by type rather than
	// assuming position.
	esds, found, err := box.FindChild(children, fourccEsds)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	asc, objType, err := box.ParseEsds(esds)
	if err != nil {
		return err
	}
	tr.asc = asc
	tr.codecConfig = asc
	tr.objectType = objType
	return nil
}

// parseOpusConfig reads the dOps body from the Opus sample entry's child, when
// present, into tr.
func parseOpusConfig(children []byte, tr *track) error {
	dops, found, err := box.FindChild(children, fourccDops)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	d, err := box.ParseDops(dops)
	if err != nil {
		return err
	}
	tr.opusPreSkip = d.PreSkip
	tr.opusGain = d.OutputGain
	tr.codecConfig = dops // the dOps body
	if d.Channels != 0 {
		tr.seChannels = uint16(d.Channels) // dOps OutputChannelCount is authoritative
	}
	return nil
}

// parseFlacConfig reads the STREAMINFO metadata block from the fLaC sample
// entry's dfLa child, when present, into tr.
func parseFlacConfig(children []byte, tr *track) error {
	dfla, found, err := box.FindChild(children, fourccDfla)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	si, err := box.ParseDfla(dfla)
	if err != nil {
		return err
	}
	tr.codecConfig = si // the STREAMINFO metadata block
	return nil
}

// applyTrack validates the selected track's tables, fills Info, and builds the
// sample geometry (per-sample sizes plus per-chunk sample counts and offsets).
func (rd *Reader) applyTrack(tr *track, movieTS uint32) error {
	// Codec-specific configuration must be present and, for AAC, the object type
	// must be MPEG-4 Audio. The sample geometry below is codec-agnostic.
	if err := rd.validateCodec(tr); err != nil {
		return err
	}
	if tr.seen.stz2 && !tr.seen.stsz {
		return fmt.Errorf("go-m4a: stz2 sample sizes are unsupported: %w", ErrUnsupported)
	}
	if !tr.seen.stsz {
		return fmt.Errorf("go-m4a: missing stsz: %w", ErrCorrupt)
	}
	if !tr.seen.stsc {
		return fmt.Errorf("go-m4a: missing stsc: %w", ErrCorrupt)
	}
	if !tr.seen.stco && !tr.seen.co64 {
		return fmt.Errorf("go-m4a: missing chunk offsets (stco/co64): %w", ErrCorrupt)
	}

	if err := rd.buildGeometry(tr); err != nil {
		return err
	}

	// Cross-check the stts total against the stsz sample count. A spec-compliant
	// file agrees; a mismatch signals corruption. stts may be absent in an
	// otherwise-readable file, so this only checks when the box was present.
	var runs []box.SttsRun
	if tr.stts != nil {
		raw, serr := box.ParseSttsRuns(tr.stts)
		if serr != nil {
			return wrapParse(serr)
		}
		// Normalize into the run-length form SeekTime walks while summing.
		var sttsSamples uint64
		for _, r := range raw {
			sttsSamples += uint64(r.Count)
			runs = appendTimeRun(runs, r.Count, r.Delta)
		}
		if sttsSamples != uint64(rd.sampleCount) {
			return fmt.Errorf("go-m4a: stts sample count %d disagrees with stsz %d: %w",
				sttsSamples, rd.sampleCount, ErrCorrupt)
		}
	}

	rd.fillFormatInfo(tr)
	rd.setPresentation(tr, movieTS, runs, false)
	rd.info.FrameCount = rd.sampleCount
	return nil
}

// validateCodec confirms the selected track carries a supported codec with its
// codec-specific configuration present, and records the codec in Info. For AAC
// the esds object type must be MPEG-4 Audio. It is shared by the plain and
// fragmented paths, which both select a track before building any geometry.
func (rd *Reader) validateCodec(tr *track) error {
	switch tr.codec {
	case fourccMp4a:
		if tr.asc == nil {
			return fmt.Errorf("go-m4a: mp4a track has no esds AudioSpecificConfig: %w", ErrCorrupt)
		}
		if tr.objectType != objectTypeMP4Audio {
			return fmt.Errorf("go-m4a: object type %#x is not AAC: %w", tr.objectType, ErrUnsupported)
		}
		rd.info.Codec = CodecAACLC
	case fourccOpus:
		if tr.codecConfig == nil {
			return fmt.Errorf("go-m4a: Opus track has no dOps OpusSpecificBox: %w", ErrCorrupt)
		}
		rd.info.Codec = CodecOpus
	case fourccFlac:
		if tr.codecConfig == nil {
			return fmt.Errorf("go-m4a: fLaC track has no dfLa STREAMINFO: %w", ErrCorrupt)
		}
		rd.info.Codec = CodecFLAC
	default:
		return fmt.Errorf("go-m4a: unsupported codec %q: %w", tr.codec, ErrUnsupported)
	}
	return nil
}

// fillFormatInfo copies the codec configuration into the Reader and fills the
// format fields that do not depend on the sample geometry: the codec
// configuration, sample rate and channel count. The edit-list values come from
// setPresentation. It is shared by the plain and fragmented paths; the caller
// sets FrameCount once the geometry is built.
func (rd *Reader) fillFormatInfo(tr *track) {
	// Copy the codec config (and the ASC for AAC) so the Reader is independent of
	// the moov buffer. tr.asc is nil for Opus and FLAC, so ASC stays nil there.
	if tr.asc != nil {
		rd.info.ASC = bytes.Clone(tr.asc)
	}
	rd.info.CodecConfig = bytes.Clone(tr.codecConfig)
	rd.info.OpusOutputGain = tr.opusGain
	rd.info.SampleRate, rd.info.Channels = resolveFormat(tr)
}

// buildGeometry decodes the size and chunk tables, cross-checks their counts,
// and lays out the per-chunk sample counts and offsets. Every count is bounded
// against the stream length before allocation and every chunk offset is bounded
// against the stream length so no ReadFrame can seek out of bounds.
func (rd *Reader) buildGeometry(tr *track) error {
	constSize, count, sizes, err := box.ParseStsz(tr.stsz)
	if err != nil {
		return wrapParse(err)
	}
	// A constant-size table carries no per-sample entries, so bound its declared
	// count against the stream: every access unit occupies constSize file bytes.
	if constSize != 0 && int64(count)*int64(constSize) > rd.streamLen {
		return fmt.Errorf("go-m4a: stsz constant %d x count %d exceeds stream %d: %w",
			constSize, count, rd.streamLen, ErrCorrupt)
	}
	if int64(count) > maxInt {
		// On a 32-bit build int(count) for count >= 2^31 would go negative and
		// silently truncate the sample count; reject it as corrupt.
		return fmt.Errorf("go-m4a: stsz sample count %d exceeds addressable memory: %w", count, ErrCorrupt)
	}
	rd.constSize = constSize
	rd.sizes = sizes
	rd.sampleCount = int(count)

	stsc, err := box.ParseStsc(tr.stsc)
	if err != nil {
		return wrapParse(err)
	}
	chunkOffsets, err := rd.chunkOffsetTable(tr)
	if err != nil {
		return err
	}
	rd.chunkOffsets = chunkOffsets

	perChunk, err := expandStsc(stsc, len(chunkOffsets), rd.sampleCount)
	if err != nil {
		return err
	}
	rd.samplesPerChunk = perChunk

	return rd.validateOffsets()
}

// chunkOffsetTable returns the chunk offsets from stco or co64 as int64 file
// offsets, rejecting an offset that does not fit a signed 64-bit file position.
func (*Reader) chunkOffsetTable(tr *track) ([]int64, error) {
	var raw []uint64
	var err error
	if tr.seen.co64 {
		raw, err = box.ParseCo64(tr.co64)
	} else {
		raw, err = box.ParseStco(tr.stco)
	}
	if err != nil {
		return nil, wrapParse(err)
	}
	offsets := make([]int64, len(raw))
	for i, o := range raw {
		if o > 1<<62 {
			return nil, fmt.Errorf("go-m4a: chunk offset %d too large: %w", o, ErrCorrupt)
		}
		offsets[i] = int64(o)
	}
	return offsets, nil
}

// expandStsc turns the run-length sample-to-chunk table into a per-chunk sample
// count of length numChunks, validating that first_chunk values are strictly
// increasing and in range and that the totals match the sample count.
func expandStsc(entries []box.StscEntry, numChunks, sampleCount int) ([]int64, error) {
	if numChunks == 0 {
		if sampleCount == 0 {
			return nil, nil
		}
		return nil, fmt.Errorf("go-m4a: %d samples but no chunks: %w", sampleCount, ErrCorrupt)
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("go-m4a: empty stsc: %w", ErrCorrupt)
	}
	if entries[0].FirstChunk != 1 {
		return nil, fmt.Errorf("go-m4a: stsc first_chunk %d, want 1: %w", entries[0].FirstChunk, ErrCorrupt)
	}

	perChunk := make([]int64, numChunks)
	var total int64
	prevFirst := uint32(0)
	for i, e := range entries {
		if e.FirstChunk <= prevFirst || e.FirstChunk > uint32(numChunks) {
			return nil, fmt.Errorf("go-m4a: stsc first_chunk %d out of order or range: %w", e.FirstChunk, ErrCorrupt)
		}
		prevFirst = e.FirstChunk
		last := uint32(numChunks) // this run extends to the final chunk...
		if i+1 < len(entries) {
			// ...or up to the next run's first chunk. The next entry's
			// FirstChunk is used here, one iteration before its own turn at the
			// top-of-loop validation, so validate it now: an unchecked value of
			// 0 underflows to 0xFFFFFFFF, and any value past numChunks makes the
			// fill loop below write out of bounds.
			next := entries[i+1].FirstChunk
			if next <= e.FirstChunk || next > uint32(numChunks) {
				return nil, fmt.Errorf("go-m4a: stsc first_chunk %d out of order or range: %w", next, ErrCorrupt)
			}
			last = next - 1
		}
		runChunks := int64(last) - int64(e.FirstChunk) + 1
		// runChunks is now bounded by numChunks, but SamplesPerChunk is an
		// unbounded uint32, so compute the product overflow-safely: compare
		// runChunks against remaining/spc rather than forming runChunks*spc,
		// which could overflow int64 on a hostile table.
		spc := int64(e.SamplesPerChunk)
		remaining := int64(sampleCount) - total
		if spc > 0 && runChunks > remaining/spc {
			return nil, fmt.Errorf("go-m4a: stsc samples exceed sample_count %d: %w", sampleCount, ErrCorrupt)
		}
		samples := runChunks * spc
		for c := e.FirstChunk; c <= last; c++ {
			perChunk[c-1] = spc
		}
		total += samples
	}
	if total != int64(sampleCount) {
		return nil, fmt.Errorf("go-m4a: stsc maps %d samples, stsz has %d: %w", total, sampleCount, ErrCorrupt)
	}
	return perChunk, nil
}

// validateOffsets walks every sample once, confirming each access unit lies
// wholly within the stream, so ReadFrame can seek without a further bounds
// surprise. It also confirms the chunk table and sample count agree.
func (rd *Reader) validateOffsets() error {
	sample := 0
	for c, base := range rd.chunkOffsets {
		if c >= len(rd.samplesPerChunk) {
			break
		}
		cursor := base
		for k := int64(0); k < rd.samplesPerChunk[c]; k++ {
			if sample >= rd.sampleCount {
				return fmt.Errorf("go-m4a: chunk table overshoots sample count: %w", ErrCorrupt)
			}
			size := int64(rd.sizeOf(sample))
			if cursor < 0 || size < 0 || cursor+size > rd.streamLen {
				return fmt.Errorf("go-m4a: sample %d at [%d,%d) outside stream %d: %w",
					sample, cursor, cursor+size, rd.streamLen, ErrCorrupt)
			}
			cursor += size
			sample++
		}
	}
	if sample != rd.sampleCount {
		return fmt.Errorf("go-m4a: chunk table covers %d of %d samples: %w", sample, rd.sampleCount, ErrCorrupt)
	}
	return nil
}

// resolveFormat resolves the track's sample rate and channel count, per codec. For
// AAC-LC it prefers the ASC-derived values, falling back to the mp4a
// AudioSampleEntry fields when the ASC does not carry them (an explicit-rate index
// or a zero channel configuration). For Opus the encapsulation fixes the rate at 48
// kHz. For FLAC it takes the authoritative rate from the dfLa STREAMINFO, since the
// sample entry holds only a reduced hint for rates above 65535 Hz, and falls back
// to the sample entry when STREAMINFO is absent or declares 0.
func resolveFormat(tr *track) (sampleRate, channels int) {
	sampleRate = int(tr.seSampleRate)
	channels = int(tr.seChannels)
	switch {
	case tr.codec == fourccMp4a && len(tr.asc) >= 2:
		// For AAC the ASC is more authoritative than the AudioSampleEntry.
		_, sfi, chanCfg := parseASC(tr.asc)
		if int(sfi) < len(samplingFrequencyTable) {
			sampleRate = samplingFrequencyTable[sfi]
		}
		if chanCfg >= 1 && chanCfg <= 2 {
			channels = int(chanCfg)
		}
	case tr.codec == fourccOpus:
		// Opus always decodes at 48 kHz, and the encapsulation fixes the sample
		// entry samplerate at 48000, so report that regardless of a foreign or
		// malformed file's samplerate field. The dOps OutputChannelCount already
		// set tr.seChannels.
		sampleRate = opusTimescale
	case tr.codec == fourccFlac:
		// FLAC has no ASC, and its AudioSampleEntry samplerate is only a reduced hint
		// for rates above 65535 Hz: a muxer (this package included) halves such a rate
		// to fit the 16.16 field. The authoritative rate is the 20-bit value in the
		// dfLa STREAMINFO, so prefer it and fall back to the sample entry only when the
		// block is absent or declares 0 (unknown).
		//
		// A nonzero rate is also the "this STREAMINFO is real" signal, so only then is
		// the channel count taken from STREAMINFO too. Its channelcount is likewise
		// authoritative (the AudioSampleEntry channelcount is only advisory, and a
		// foreign muxer may cap it at 2 for a multichannel FLAC stream), but an
		// all-zero placeholder block would decode as 1 channel and must not override a
		// real sample-entry count, so the override rides with the rate.
		if r := box.STREAMINFOSampleRate(tr.codecConfig); r > 0 {
			sampleRate = int(r)
			if c := box.STREAMINFOChannels(tr.codecConfig); c > 0 {
				channels = c
			}
		}
	}
	return sampleRate, channels
}

// sizeOf returns the byte length of sample i, from the per-sample table or the
// constant size.
func (rd *Reader) sizeOf(i int) uint32 {
	if rd.sizes != nil {
		return rd.sizes[i]
	}
	return rd.constSize
}

// SeekSample moves the running cursor to access unit sample (0-based, below
// Info().FrameCount) so that the next ReadFrame, ReadFrameInto or RawStream read
// returns that unit. It does no I/O: the position is computed from the sample
// tables already in memory, walking the chunk table to the chunk that holds the
// sample and summing the sizes before it within that chunk. A seek to the current
// or the next unit does not walk the tables. Skipping ahead this way costs at
// most one seek and one window refill on the next read, and none when the target
// already lies in the read-ahead window, where reading through the skipped units
// transfers every byte in between. An index outside [0, Info().FrameCount)
// returns an error wrapping ErrOutOfRange and leaves the cursor unchanged.
//
// It may be called at any point, including after the end of the stream. An
// io.Reader returned by an earlier RawStream call may hold part of a frame read
// before the seek, so discard it and call RawStream again; likewise start a new
// decoder, since codec state does not carry across a jump.
func (rd *Reader) SeekSample(sample int) error {
	if sample < 0 || sample >= rd.sampleCount {
		return fmt.Errorf("go-m4a: seek to sample %d, track has %d: %w", sample, rd.sampleCount, ErrOutOfRange)
	}
	// Staying put or stepping to the next unit needs no walk. The one below starts
	// at the chunk's first unit, so stepping through a chunk with it would be
	// quadratic.
	switch sample - rd.nextSample {
	case 0:
		return nil
	case 1:
		rd.advance(rd.sizeOf(rd.nextSample))
		return nil
	}
	var (
		chunk int
		base  int64 // index of the first access unit of chunk
	)
	for chunk < len(rd.samplesPerChunk) && base+rd.samplesPerChunk[chunk] <= int64(sample) {
		base += rd.samplesPerChunk[chunk]
		chunk++
	}
	// Unreachable for a Reader built by NewReader (validateOffsets and the
	// fragment geometry check that the chunk table covers every sample), kept so
	// a table inconsistency surfaces as an error rather than an index panic.
	if chunk >= len(rd.chunkOffsets) {
		return fmt.Errorf("go-m4a: sample %d beyond the chunk table: %w", sample, ErrCorrupt)
	}
	off := rd.chunkOffsets[chunk]
	// Every sample already lies inside the stream (validated at open), so these
	// sums stay below streamLen and cannot overflow int64.
	if rd.sizes == nil {
		off += int64(rd.constSize) * (int64(sample) - base)
	} else {
		for i := base; i < int64(sample); i++ {
			off += int64(rd.sizes[i])
		}
	}
	rd.nextSample = sample
	rd.curChunk = chunk
	rd.sampleInChunk = int64(sample) - base
	rd.curOffset = off
	return nil
}

// resetCursor positions the running cursor at the first access unit, skipping
// any leading chunks that hold zero samples.
func (rd *Reader) resetCursor() {
	rd.nextSample = 0
	rd.curChunk = 0
	rd.sampleInChunk = 0
	if rd.sampleCount == 0 {
		return
	}
	for rd.curChunk < len(rd.samplesPerChunk) && rd.samplesPerChunk[rd.curChunk] == 0 {
		rd.curChunk++
	}
	if rd.curChunk < len(rd.chunkOffsets) {
		rd.curOffset = rd.chunkOffsets[rd.curChunk]
	}
}

// Info returns a copy of the parsed track summary, including a fresh copy of the
// ASC so the caller cannot mutate the Reader's state.
func (rd *Reader) Info() Info {
	out := rd.info
	out.ASC = bytes.Clone(rd.info.ASC)
	out.CodecConfig = bytes.Clone(rd.info.CodecConfig)
	return out
}

// ASC returns a fresh copy of the AudioSpecificConfig, suitable for passing to
// go-aac's pcm.WithRawStream.
func (rd *Reader) ASC() []byte {
	return bytes.Clone(rd.info.ASC)
}

// ReadFrame returns the next access unit in decode order and advances the
// cursor. It returns io.EOF after the last access unit. A frame whose computed
// extent falls outside the stream is a wrapped ErrCorrupt. A failure of the
// underlying reader is returned wrapped with its cause, and a stream that ends
// before the frame does (shorter than it was at open) is a wrapped
// io.ErrUnexpectedEOF; neither matches io.EOF.
func (rd *Reader) ReadFrame() ([]byte, error) {
	size, err := rd.nextFrameSize()
	if err != nil {
		return nil, err
	}
	buf := make([]byte, size)
	if err := rd.readFrameInto(buf, size); err != nil {
		return nil, err
	}
	return buf, nil
}

// ReadFrameInto reads the next access unit into dst and returns its length,
// advancing the cursor. It is the form of ReadFrame for callers that reuse a
// buffer across frames: it allocates nothing per frame, and the Reader's
// read-ahead window is allocated once, on the first frame read through any of
// the frame APIs. If dst is too small to hold the frame,
// ReadFrameInto reads nothing, does not advance, and returns the required length
// with io.ErrShortBuffer, so the caller can grow dst and call again. It returns
// io.EOF after the last access unit, and the same errors as ReadFrame for a
// frame that cannot be read.
func (rd *Reader) ReadFrameInto(dst []byte) (int, error) {
	size, err := rd.nextFrameSize()
	if err != nil {
		return 0, err
	}
	if len(dst) < int(size) {
		return int(size), io.ErrShortBuffer
	}
	if err := rd.readFrameInto(dst, size); err != nil {
		return 0, err
	}
	return int(size), nil
}

// nextFrameSize validates and returns the size of the next access unit without
// advancing the cursor. It returns io.EOF at the end of the track, and a
// wrapped ErrCorrupt for a zero-length frame or one whose extent falls outside
// the stream. The size is bounded against streamLen, so a caller may allocate a
// buffer of that size safely (on a 32-bit build a >2 GiB frame is rejected by
// the maxInt guard before any allocation).
func (rd *Reader) nextFrameSize() (uint32, error) {
	if rd.nextSample >= rd.sampleCount {
		return 0, io.EOF
	}
	size := rd.sizeOf(rd.nextSample)
	if size == 0 {
		return 0, fmt.Errorf("go-m4a: frame %d has zero length: %w", rd.nextSample, ErrCorrupt)
	}
	off := rd.curOffset
	if off < 0 || off+int64(size) > rd.streamLen {
		return 0, fmt.Errorf("go-m4a: frame %d at [%d,%d) outside stream %d: %w",
			rd.nextSample, off, off+int64(size), rd.streamLen, ErrCorrupt)
	}
	if int64(size) > maxInt {
		return 0, fmt.Errorf("go-m4a: frame %d of %d bytes exceeds addressable memory: %w",
			rd.nextSample, size, ErrCorrupt)
	}
	return size, nil
}

// readFrameInto copies the current frame's size bytes into dst[:size] and on
// success advances the cursor. dst must have length at least size (the caller
// sizes it from nextFrameSize). A frame that lies wholly inside the read-ahead
// window is copied from it; otherwise the window reads it from the stream.
// Splitting the read from allocation lets RawStream reuse one buffer across
// frames instead of allocating per frame.
func (rd *Reader) readFrameInto(dst []byte, size uint32) error {
	dst = dst[:size]
	if !rd.win.lookup(rd.curOffset, dst) {
		if cap(rd.win.buf) == 0 {
			rd.win = newWindow(frameWindowSize, rd.streamLen)
		}
		// nextFrameSize keeps the frame's extent within streamLen.
		if op, err := rd.win.read(rd.r, rd.curOffset, rd.streamLen, dst); err != nil {
			return rd.frameReadErr(op, err)
		}
	}
	rd.advance(size)
	return nil
}

// frameReadErr wraps a failed frame Seek or Read. nextFrameSize bounded the
// extent against streamLen, so running out of bytes means the stream shrank
// since open, and unexpectedEOF keeps that from reading as the clean end of
// frames. Other errors keep their cause without ErrCorrupt: the container is not
// at fault.
func (rd *Reader) frameReadErr(op string, err error) error {
	return fmt.Errorf("go-m4a: %s frame %d: %w", op, rd.nextSample, unexpectedEOF(err))
}

// advance moves the running cursor past the just-read sample, stepping to the
// next non-empty chunk when the current one is exhausted.
func (rd *Reader) advance(size uint32) {
	rd.nextSample++
	rd.sampleInChunk++
	rd.curOffset += int64(size)
	if rd.nextSample >= rd.sampleCount {
		return
	}
	for rd.curChunk < len(rd.samplesPerChunk) && rd.sampleInChunk >= rd.samplesPerChunk[rd.curChunk] {
		rd.curChunk++
		rd.sampleInChunk = 0
		if rd.curChunk < len(rd.chunkOffsets) {
			rd.curOffset = rd.chunkOffsets[rd.curChunk]
		}
	}
}

// RawStream returns an io.Reader that emits each access unit framed as a 2-byte
// big-endian length prefix followed by the access-unit bytes, exactly the
// framing go-aac's pcm.WithRawStream consumes. It shares the Reader's cursor
// with ReadFrame and reports ErrUnsupported if any access unit exceeds 65535
// bytes (impossible for AAC-LC, guarded regardless). A frame that cannot be read
// ends the stream with the error ReadFrame would return, never io.EOF.
func (rd *Reader) RawStream() io.Reader {
	return &rawReader{rd: rd}
}

// rawReader adapts sequential frames into a length-prefixed byte stream,
// buffering one framed access unit at a time. It reuses a single scratch buffer
// across frames (grown to the largest frame seen), so the streaming decode path
// allocates nothing per frame after warm-up rather than the two heap buffers a
// ReadFrame-then-copy adapter would.
type rawReader struct {
	rd      *Reader
	scratch []byte // reused: 2-byte big-endian length prefix followed by the access unit
	buf     []byte // unread window into scratch
	err     error
}

// Read fills p from the buffered frame, fetching and framing the next access
// unit directly into the reused scratch buffer when the window drains. It
// surfaces io.EOF at the end of the stream and caches a terminal error so later
// calls stay consistent.
func (rr *rawReader) Read(p []byte) (int, error) {
	for len(rr.buf) == 0 {
		if rr.err != nil {
			return 0, rr.err
		}
		size, err := rr.rd.nextFrameSize()
		if err != nil {
			rr.err = err
			return 0, err
		}
		if size > 0xffff {
			rr.err = fmt.Errorf("go-m4a: access unit %d bytes exceeds 65535: %w", size, ErrUnsupported)
			return 0, rr.err
		}
		need := int(size) + 2
		if cap(rr.scratch) < need {
			rr.scratch = make([]byte, need)
		} else {
			rr.scratch = rr.scratch[:need]
		}
		binary.BigEndian.PutUint16(rr.scratch, uint16(size))
		if err := rr.rd.readFrameInto(rr.scratch[2:need], size); err != nil {
			rr.err = err
			return 0, err
		}
		rr.buf = rr.scratch[:need]
	}
	n := copy(p, rr.buf)
	rr.buf = rr.buf[n:]
	return n, nil
}

// wrapParse turns a box-package parse error into a wrapped ErrCorrupt, unless it
// already carries a public sentinel (ErrCorrupt or ErrUnsupported), in which
// case it passes through unchanged. This keeps the descriptive box message while
// making errors.Is(err, ErrCorrupt) hold for low-level malformations.
func wrapParse(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrCorrupt) || errors.Is(err, ErrUnsupported) {
		return err
	}
	return fmt.Errorf("go-m4a: %w: %w", err, ErrCorrupt)
}

// objectTypeMP4Audio is the esds DecoderConfigDescriptor objectTypeIndication
// for MPEG-4 Audio (ISO/IEC 14496-3), which covers AAC. The container derives
// AAC-LC specifics from the ASC rather than this registration byte.
const objectTypeMP4Audio = 0x40

// maxInt is the largest value the platform int can hold: math.MaxInt64 on a
// 64-bit build, math.MaxInt32 on a 32-bit one. A count or length parsed from a
// file as a 32-bit field is bounded against it before any make() or int
// conversion, so a hostile value cannot truncate to a negative int or panic
// make() on a 32-bit target (BirdNET-Go ships on 32-bit ARM).
const maxInt = int64(^uint(0) >> 1)
