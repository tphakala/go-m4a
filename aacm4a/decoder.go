// SPDX-License-Identifier: MIT

package aacm4a

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	aac "github.com/tphakala/go-aac"
	aacpcm "github.com/tphakala/go-aac/pcm"

	m4a "github.com/tphakala/go-m4a"
)

const (
	// seekPreRoll is how many access units a seek decodes and discards ahead of
	// the target. The units before those only go through SkipFrame, which keeps
	// the PNS generator and the window history in step but clears the overlap-add
	// buffer. One decoded unit refills that buffer, and nothing else crosses a
	// frame in AAC-LC, so the target is exact. The codec reset that follows a unit
	// with no audio element is an exact start too, since a linear read resets
	// there as well. A second unit would only make a seek fail on a damaged unit
	// two before the target.
	seekPreRoll = 1

	// maxAccessUnit is the largest access unit the decoder accepts, the same
	// ceiling the m4a.Reader's RawStream enforces, so NewDecoder and the
	// seekable decoder refuse the same files. It also keeps a sparse file with a
	// huge sample size entry from driving a large allocation.
	maxAccessUnit = 0xffff
)

// Decoder streams the PCM of an AAC-LC .m4a as interleaved little-endian S16 and
// adds random access: SeekSample and SeekTime reposition the output, and the
// decoder handles the codec pre-roll itself. Build one with NewSeekableDecoder.
// NewDecoder returns an *aacpcm.Decoder, not this type.
//
// Without a seek the output is byte for byte what NewDecoder produces, unless an
// access unit carries no audio element. This decoder outputs 1024 samples per
// channel of silence for such a unit, so access unit i always starts at sample
// i*1024, and resets the codec. NewDecoder's decoder emits nothing for it and
// keeps its state. After such a unit the two therefore differ in position, in
// the first audio unit, which fades in here, and on a stream that uses
// perceptual noise substitution (PNS) in the noise from there on. A damaged unit
// can look like one with no audio element.
//
// Their errors also differ when the stream ends before a frame the sample table
// places inside it: Read returns a wrapped io.ErrUnexpectedEOF, where
// NewDecoder's decoder reports aacpcm.ErrCorruptStream wrapping it.
//
// The output is not edit-list aware: it holds every decoded sample, priming and
// final-frame padding included, as NewDecoder's does. After SeekSample(i) the
// next byte is the one at sample i*1024 of that output. After SeekTime(t) it is
// the sample at presentation time t, that is (Info().EncoderDelay + round(t *
// SampleRate)) when the file's sample durations are all 1024 at a media
// timescale equal to the sample rate, which holds for every file this package
// writes. The output then runs to the end of the decoded track, trailing padding
// included: the caller keeps Info().PresentedSamples - round(t*SampleRate) samples
// per channel.
//
// After a seek the output is exactly what a linear read of the same Decoder has
// from that position on, PNS included, as long as no access unit before it is
// damaged. A linear read stops at a damaged unit; a seek passes over it, unless
// it is the unit right before the target, whose error the next read returns.
// After a damaged unit the PNS noise differs from what the undamaged stream
// would give.
//
// PNS draws its noise from a generator that runs across the whole stream, so a
// seek has to read from the source and parse every access unit between the
// current position and the target. Seeking back past the unit last read starts
// again from the beginning of the stream. Measured per hour of 48 kHz audio at 32
// to 128 kbit/s, that takes 0.3 to 0.9 s on an i7-1260P and 0.9 to 2.4 s on a
// Raspberry Pi 5. The work runs inside the next Read, ReadContext or WriteTo, and
// only ReadContext can be canceled while it runs. Three consequences:
//
//   - A crafted file can make a seek cost as much as decoding everything before
//     the target, up to a little over 1 ms per access unit on the i7.
//     Info().FrameCount bounds that work; the file size does not, since access
//     units can share bytes.
//   - A source backed by a network fetches every byte before the target.
//   - Reading windows that overlap by seeking back for each one starts over every
//     time. Keep the overlap from the previous window instead.
//
// A Decoder is not safe for concurrent use.
type Decoder struct {
	rd         *m4a.Reader
	fd         *aacpcm.FrameDecoder
	frameCount int    // access units in the track
	stride     int    // bytes per interleaved sample frame: channels*2, from the ASC
	au         []byte // reused access-unit buffer, len <= maxAccessUnit
	pcm        []byte // output of access unit next-1, when first < next
	pending    []byte // unread window into pcm
	err        error  // latched terminal error, cleared by a successful seek

	// Codec position. Access units [0, next) have gone through fd, each once and
	// in stream order. first is the earliest unit whose exact output is still
	// available without starting over: next-1 while pcm holds that unit, next when
	// only the state after it is exact, next+seekPreRoll after a skip.
	next, first int

	// Output position. The next output starts skip samples per channel into access
	// unit target. A seek sets only these, and fill does the work, so seeks with no
	// read between them cost nothing.
	target int
	skip   int64
}

// NewSeekableDecoder opens an MP4/M4A file and returns a Decoder together with
// the container Info, like NewDecoder. opts configure the internal m4a.Reader.
// The track must be AAC: any other codec returns an error matching
// m4a.ErrUnsupported. HE-AAC and HE-AACv2 are rejected as in NewDecoder, and the
// error matches go-aac's aacpcm.ErrUnsupportedSBR or aacpcm.ErrUnsupportedPS as
// well as m4a.ErrUnsupported. On a decoder error the Info is still returned.
func NewSeekableDecoder(r io.ReadSeeker, opts ...m4a.ReaderOption) (*Decoder, m4a.Info, error) {
	rd, err := m4a.NewReader(r, opts...)
	if err != nil {
		return nil, m4a.Info{}, err
	}
	info := rd.Info()
	if info.Codec != m4a.CodecAACLC {
		return nil, info, fmt.Errorf("go-m4a/aacm4a: track codec is %v, not AAC: %w", info.Codec, m4a.ErrUnsupported)
	}
	fd, err := aacpcm.NewRawDecoder(info.ASC)
	if err != nil {
		return nil, info, fmt.Errorf("go-m4a/aacm4a: decoder config: %w", withM4ASentinel(err))
	}
	return &Decoder{
		rd:         rd,
		fd:         fd,
		frameCount: info.FrameCount,
		stride:     fd.Channels() * 2,
	}, info, nil
}

// Info returns the container Info of the opened file.
func (d *Decoder) Info() m4a.Info { return d.rd.Info() }

// Read implements io.Reader. It returns the PCM bytes in order, split anywhere,
// and io.EOF at the end of the track. An error is latched: Read returns it again
// until a successful SeekSample or SeekTime.
func (d *Decoder) Read(p []byte) (int, error) {
	return d.ReadContext(context.Background(), p)
}

// ReadContext is Read with cancellation, for the read after a seek, which does the
// work the type documentation describes. Once a read has returned data, that work is
// done and each further read decodes at most one access unit. ReadContext checks ctx
// before each access unit and returns an error wrapping ctx.Err() once ctx is done.
// That error is not latched, and the work done so far is kept: the next read goes on
// from there, and the output is the same as without the cancel. Output left over from
// an earlier read is returned even when ctx is done, and a latched error is returned
// in place of ctx's. A read of the source that blocks is not interrupted, and one that
// fails latches its error as in Read, even if it failed because of ctx. A nil ctx is
// an error.
func (d *Decoder) ReadContext(ctx context.Context, p []byte) (int, error) {
	if ctx == nil {
		return 0, errors.New("go-m4a/aacm4a: nil context")
	}
	if len(p) == 0 {
		return 0, nil
	}
	if d.err != nil {
		return 0, d.err
	}
	if err := d.fill(ctx); err != nil {
		return 0, err
	}
	n := copy(p, d.pending)
	d.pending = d.pending[n:]
	return n, nil
}

// WriteTo implements io.WriterTo, so io.Copy streams without an intermediate
// buffer. To cancel it, return an error from w. To cancel the work of a seek as well,
// first read with ReadContext into a non-empty buffer and write what it returns to w;
// WriteTo then goes on from there.
func (d *Decoder) WriteTo(w io.Writer) (int64, error) {
	if d.err != nil {
		return 0, d.err
	}
	var total int64
	for {
		if err := d.fill(context.Background()); err != nil {
			if errors.Is(err, io.EOF) {
				return total, nil
			}
			return total, err
		}
		n, err := w.Write(d.pending)
		total += int64(n)
		d.pending = d.pending[n:]
		if err != nil {
			return total, err
		}
		if len(d.pending) != 0 {
			return total, io.ErrShortWrite
		}
	}
}

// fill runs the codec until pending holds output, or returns the latched error,
// io.EOF or, once ctx is done, an error wrapping ctx.Err().
func (d *Decoder) fill(ctx context.Context) error {
	for len(d.pending) == 0 {
		if d.err != nil {
			return d.err
		}
		// Not latched: every step below leaves the decoder where the next fill can
		// go on.
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("go-m4a/aacm4a: read canceled: %w", err)
		}
		var err error
		switch {
		case d.target < d.first:
			err = d.rewind()
		case d.next < d.target-seekPreRoll:
			err = d.skipNext()
		case d.next <= d.target:
			err = d.decodeNext()
		default: // next == target+1: pcm holds the target
			d.pending = d.pcm[int(d.skip)*d.stride:]
			d.target, d.skip = d.next, 0
		}
		if errors.Is(err, io.EOF) {
			return io.EOF // not latched: a later Read gets here again
		}
		if err != nil {
			return d.fail(err)
		}
	}
	return nil
}

// rewind takes the codec back to the start of the stream.
func (d *Decoder) rewind() error {
	if err := d.fd.Reset(); err != nil {
		return wrapDecodeErr(0, err)
	}
	d.next, d.first = 0, 0
	return nil
}

// nextSize returns the size of access unit next, or io.EOF at the end of the
// track. It does no I/O, so any other error is a verdict on the unit and not a
// failed read, and skipNext may step over it.
func (d *Decoder) nextSize() (int, error) {
	if d.next >= d.frameCount {
		return 0, io.EOF
	}
	// The Reader is not at next after a refused unit or a SeekTime.
	if err := d.rd.SeekSample(d.next); err != nil {
		return 0, err
	}
	n, err := d.rd.ReadFrameInto(nil)
	switch {
	case !errors.Is(err, io.ErrShortBuffer):
		return 0, err
	case n > maxAccessUnit:
		return 0, fmt.Errorf("go-m4a/aacm4a: access unit %d of %d bytes exceeds %d: %w",
			d.next, n, maxAccessUnit, m4a.ErrUnsupported)
	}
	return n, nil
}

// readAU reads access unit next, n bytes long, into the reused buffer. It fails
// only when the source does.
func (d *Decoder) readAU(n int) ([]byte, error) {
	if cap(d.au) < n {
		// Grow geometrically so a VBR stream does not reallocate at every new
		// high-water mark.
		d.au = make([]byte, min(max(n, 2*cap(d.au)), maxAccessUnit))
	}
	au := d.au[:n]
	_, err := d.rd.ReadFrameInto(au)
	return au, err
}

// skipNext takes the codec past access unit next without decoding it. A unit the
// container refuses or the codec rejects leaves the codec state as it was and is
// stepped over; only a failed read of the source is an error.
func (d *Decoder) skipNext() error {
	if n, err := d.nextSize(); err == nil {
		au, err := d.readAU(n)
		if err != nil {
			return err
		}
		// Reset where decodeNext does, or the output would not match a linear read.
		if err := d.fd.SkipFrame(au); errors.Is(err, aacpcm.ErrNoAudioElement) {
			if err := d.fd.Reset(); err != nil {
				return wrapDecodeErr(d.next, err)
			}
		}
	}
	d.next++
	d.first = d.next + seekPreRoll
	return nil
}

// decodeNext decodes access unit next into pcm, as silence when it has no audio
// element. On an error the codec, pcm and next stay as they were.
func (d *Decoder) decodeNext() error {
	n, err := d.nextSize()
	if err != nil {
		return err
	}
	au, err := d.readAU(n)
	if err != nil {
		return err
	}
	out, _, err := d.fd.DecodeFrame(d.pcm[:0], au)
	if errors.Is(err, aacpcm.ErrNoAudioElement) { // it also matches ErrCorruptStream
		if err = d.fd.Reset(); err == nil {
			size := aac.FrameSize * d.stride
			out = slices.Grow(d.pcm[:0], size)[:size]
			clear(out)
		}
	}
	if err != nil {
		return wrapDecodeErr(d.next, err)
	}
	d.pcm = out
	d.next++
	// Right after a skip pcm lacks the overlap, and first stays at next.
	d.first = max(d.first, d.next-1)
	return nil
}

// SeekSample positions the output at the start of access unit sample's decoded
// PCM, byte sample*1024*stride of this Decoder's linear output, where sample is
// in [0, Info().FrameCount). Any other value returns an error wrapping
// m4a.ErrOutOfRange and changes nothing. The seek is lazy: the next read does the
// work the type documentation describes. That read returns an error in the target
// or in the unit before it, and any failed read of the source; decode errors and
// units the container refuses further back are passed over. A successful seek
// clears a latched error.
func (d *Decoder) SeekSample(sample int) error {
	if sample < 0 || sample >= d.frameCount {
		return fmt.Errorf("go-m4a/aacm4a: seek to sample %d, track has %d: %w", sample, d.frameCount, m4a.ErrOutOfRange)
	}
	d.seek(sample, 0)
	return nil
}

// SeekTime positions the output at presentation time t, as m4a.Reader.SeekTime
// defines it: the range is [0, Info().Duration), and an edit list that does not
// reduce to one presented window returns an error wrapping m4a.ErrUnsupported.
// Those errors change nothing. When the seek succeeds, the output starts at the
// sample the type documentation describes. A file whose unit durations are not 1024 at the
// sample rate is mapped through the container's timing, which does not match the
// decoded timeline. A time that lands 1024 or more samples into an access unit,
// which a unit whose container duration exceeds the 1024 samples it decodes to
// allows, returns an error wrapping m4a.ErrUnsupported, drops pending output and
// blocks reads until the next successful seek. The seek is lazy, as SeekSample.
func (d *Decoder) SeekTime(t time.Duration) error {
	idx, skip, err := d.rd.SeekTime(t)
	if err != nil {
		return err
	}
	if skip < 0 || skip >= aac.FrameSize {
		return d.fail(fmt.Errorf("go-m4a/aacm4a: seek time %v lands %d samples into access unit %d, which decodes to %d: %w",
			t, skip, idx, aac.FrameSize, m4a.ErrUnsupported))
	}
	d.seek(idx, skip)
	return nil
}

// seek records where the output goes on. Dropping a latched error is safe: a
// failed unit leaves next and first describing the codec as it is.
func (d *Decoder) seek(target int, skip int64) {
	d.target, d.skip = target, skip
	d.pending, d.err = nil, nil
}

// fail latches err, drops any pending output and returns err.
func (d *Decoder) fail(err error) error {
	d.pending, d.err = nil, err
	return err
}

// wrapDecodeErr labels a go-aac decode error with the access unit index and the
// matching m4a sentinel, keeping go-aac's sentinel matchable too.
func wrapDecodeErr(idx int, err error) error {
	return fmt.Errorf("go-m4a/aacm4a: decode access unit %d: %w", idx, withM4ASentinel(err))
}

// withM4ASentinel adds m4a.ErrUnsupported or m4a.ErrCorrupt to a go-aac error,
// whichever its sentinel maps to, and returns err as is for anything else.
func withM4ASentinel(err error) error {
	switch {
	case errors.Is(err, aacpcm.ErrUnsupported):
		return fmt.Errorf("%w: %w", err, m4a.ErrUnsupported)
	case errors.Is(err, aacpcm.ErrCorruptStream):
		return fmt.Errorf("%w: %w", err, m4a.ErrCorrupt)
	}
	return err
}
