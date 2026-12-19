// SPDX-License-Identifier: MIT

package m4a

import "errors"

// Package-wide sentinel errors. They are returned wrapped (via fmt.Errorf with
// %w) so callers can match with errors.Is while still getting a descriptive
// message. The Reader shares these with the Writer, so they live here rather
// than beside a single implementation; ErrDecodeLimit is here for the same
// reason, shared by the codec bridges rather than by the container code.
var (
	// ErrCorrupt indicates a malformed container: a truncated box, a size field
	// that overflows the stream, a missing required box (moov, stbl, esds), or
	// an inconsistent sample table.
	//
	// The codec bridges also return it for a well-formed container whose codec
	// payload will not decode: a STREAMINFO or dOps that does not build a decoder,
	// or a FLAC frame / Opus packet the codec rejects. Such a file parsed as a
	// container but is corrupt at the codec layer, so the bridges give it the same
	// typed verdict as the demuxer's own rejections.
	ErrCorrupt = errors.New("go-m4a: corrupt container")

	// ErrUnsupported indicates a well-formed MP4 that falls outside the reader's
	// scope: no audio track, a codec other than AAC-LC, Opus or FLAC, an esds
	// object type that is not AAC, or a movie fragment whose base offset is neither
	// default-base-is-moof nor an explicit base_data_offset. Both plain and
	// fragmented (CMAF) input are read; an init segment on its own, carrying an
	// mvex but no media fragments, is unsupported because it holds no samples. So are
	// compact sample sizes (an stz2 box).
	//
	// Reader.SeekTime returns it for a track with no sample timing and for an edit
	// list that does not reduce to one presented window.
	//
	// The codec bridges return it for the narrower scope they accept, which is a
	// subset of the reader's: a track whose codec is not the one that bridge
	// handles, or a channel layout it does not support. Such a file may be
	// perfectly readable through this package and simply belong to another bridge.
	ErrUnsupported = errors.New("go-m4a: unsupported container")

	// ErrClosed is returned by WriteFrame, SetSTREAMINFO and Close once a Close has
	// begun finalizing the file. The exception is Close itself after a failed Seek
	// or Write, which can be retried until it succeeds; see Writer.Close.
	ErrClosed = errors.New("go-m4a: writer is closed")

	// ErrDecodeLimit indicates that a decode was stopped because its output would
	// have exceeded the caller's byte limit: output landing exactly on the limit
	// is a fit, not an excess. It is returned by the codec bridges
	// (flacm4a, opusm4a) rather than by the container code here, which decodes
	// nothing; it lives in this package so both bridges report the same sentinel
	// and a caller handling a mix of codecs matches one error. See
	// DefaultMaxDecodedBytes for why the limit exists.
	//
	// It is a resource limit, not a verdict on the file. A stream that trips it
	// may be perfectly well-formed and merely longer than the caller allowed, so
	// the remedy is a larger limit or a streaming decode, not treating the input
	// as corrupt.
	ErrDecodeLimit = errors.New("go-m4a: decoded size limit exceeded")

	// ErrBoxTooLarge indicates that a box body declared a length above the
	// reader's box-buffer limit, so NewReader refused to allocate and read it.
	// The limit defaults to DefaultMaxBoxBuffer and is set per reader with
	// WithMaxBoxBuffer; it guards against a sparse or truncated file that declares
	// a multi-gigabyte box body (a moov, ftyp, or a fragment's moof) it does not
	// physically back, which would otherwise drive a large heap allocation before
	// the read fails.
	//
	// Like ErrDecodeLimit it is a resource limit, not a verdict on the file: a
	// legitimately large container trips it too, and the remedy is a larger limit
	// (WithMaxBoxBuffer) rather than treating the input as corrupt. It is kept
	// distinct from ErrCorrupt so a caller that set a strict limit can tell "over
	// my memory budget" apart from "malformed".
	ErrBoxTooLarge = errors.New("go-m4a: box body exceeds buffer limit")

	// ErrOutOfRange is returned by Reader.SeekSample for a sample index outside
	// [0, Info().FrameCount), by Reader.SeekTime for a time before 0 or at or past
	// the presented end, and by Writer.Close when WriterConfig.EncoderDelay exceeds
	// the media written (the codec's default delay is exempt), or when EncoderDelay
	// plus MediaLength, the default delay included, would end the edit list past it.
	// It is a verdict on the caller's argument, not on the file, so it is kept
	// distinct from ErrCorrupt: a player that maps a seek time past the end can
	// match it and clamp.
	ErrOutOfRange = errors.New("go-m4a: out of range")
)
