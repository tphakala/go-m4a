// SPDX-License-Identifier: MIT

package m4a

import (
	"bytes"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tphakala/go-m4a/internal/box"
	"github.com/tphakala/go-m4a/internal/testutil"
)

// isReaderSentinel reports whether err is one of the errors the Reader is allowed
// to return over in-memory input, where the underlying reader cannot fail: a
// wrapped ErrCorrupt or ErrUnsupported for rejected input, a wrapped
// ErrBoxTooLarge for a box body over the buffer limit, or io.EOF at the clean end
// of the frames. Any other error from a Reader that NewReader accepted is a
// contract violation the fuzzer must surface.
func isReaderSentinel(err error) bool {
	return errors.Is(err, ErrCorrupt) || errors.Is(err, ErrUnsupported) ||
		errors.Is(err, ErrBoxTooLarge) || errors.Is(err, io.EOF)
}

// writerSeed builds a valid in-memory M4A from a handful of synthetic access
// units, so the fuzz corpus starts from at least one file the Writer itself
// produced. It returns ok=false rather than failing if the Writer path errors,
// so a seed hiccup never breaks corpus setup.
func writerSeed() (data []byte, ok bool) {
	ws := &testutil.WriteSeeker{}
	w, err := NewWriter(ws, WriterConfig{SampleRate: 48000, Channels: 1, ASC: ascMono48k})
	if err != nil {
		return nil, false
	}
	for _, au := range synthFrames(6) {
		if err := w.WriteFrame(au); err != nil {
			return nil, false
		}
	}
	if err := w.Close(); err != nil {
		return nil, false
	}
	return ws.Bytes(), true
}

// fragmentedSeed builds a valid fragmented (CMAF) stream, an init segment plus two
// media segments, so the fuzz corpus reaches the moof/traf/tfhd/trun demux path
// that a plain-file seed never constructs.
func fragmentedSeed() (data []byte, ok bool) {
	cfg := WriterConfig{SampleRate: 48000, Channels: 1, ASC: ascMono48k}
	init, err := InitSegment(cfg)
	if err != nil {
		return nil, false
	}
	fw, err := NewFragmentWriter(cfg)
	if err != nil {
		return nil, false
	}
	out := bytes.Clone(init)
	for _, seg := range [][]byte{{0x21, 0x22, 0x23}, {0x31, 0x32}} {
		for range 3 {
			if err := fw.WriteFrameDuration(seg, 1024); err != nil {
				return nil, false
			}
		}
		if out, err = fw.AppendSegment(out); err != nil {
			return nil, false
		}
	}
	return out, true
}

// FuzzReader is the continuous demuxer fuzz target the CI workflow drives. It
// asserts a safety contract: over any input, NewReader plus a full
// ReadFrame/RawStream drain never panics, and every error surfaced is a wrapped
// ErrCorrupt, ErrUnsupported, or io.EOF. A crash, or any other error class, is a
// real reader bug. Each frame ReadFrame returns must also be the input's bytes at
// the frame's offset, read through a read-ahead window sized from the input
// length so small inputs still exercise refills and frames larger than the
// window.
func FuzzReader(f *testing.F) {
	// Seed with the interop fixtures. A missing or unreadable fixture is skipped,
	// not fatal, so the fuzzer still runs in a trimmed checkout. Both the AAC-LC
	// fixtures and the Opus/FLAC fixtures are seeded so the fuzzer reaches the dOps
	// and dfLa parsers, which mutating an AAC seed would essentially never construct.
	seedNames := make([]string, 0, len(interopFiles)+len(opusFlacFixtures))
	for _, tc := range interopFiles {
		seedNames = append(seedNames, tc.name)
	}
	for _, tc := range opusFlacFixtures {
		seedNames = append(seedNames, tc.name)
	}
	for _, name := range seedNames {
		path := filepath.Join("testdata", "interop", name)
		if b, err := os.ReadFile(path); err == nil {
			f.Add(b)
		}
	}
	// Seed with one file the Writer produced from synthetic access units.
	if b, ok := writerSeed(); ok {
		f.Add(b)
	}
	// Seed with a fragmented (CMAF) stream so the fuzzer exercises the demux path.
	if b, ok := fragmentedSeed(); ok {
		f.Add(b)
	}
	// Seed with a multi-entry edit list (a leading empty edit) so the fuzzer starts
	// from the resolver's supported multi-entry shape.
	if b, ok := writerSeed(); ok {
		f.Add(setEditList(f, b, []box.ElstEntry{edit(500, -1), edit(2000, 1024)}))
	}
	// Seed with a version-1 edit whose media_time is far past the media, so the
	// fuzzer starts from the clamp.
	if b, ok := writerSeed(); ok {
		f.Add(setEditList(f, b, []box.ElstEntry{edit(2000, math.MaxInt64)}))
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		defer func() {
			if p := recover(); p != nil {
				t.Fatalf("panic on %d-byte input % x: %v", len(data), data, p)
			}
		}()

		// An open window of len(data)%61 bytes (the default when that is 0) varies
		// the open-time reads against the box layout independently of the frame
		// window below.
		r, err := NewReader(bytes.NewReader(data), openWindow(len(data)%61))
		// Window size 1 reads every box on its own, so the windowed open must decide
		// exactly as that unbuffered open does.
		if got, want := openOutcome(bytes.NewReader(data), openWindow(len(data)%61)), openOutcome(bytes.NewReader(data), openWindow(1)); got != want {
			t.Fatalf("windowed open = %s, unbuffered open = %s", got, want)
		}
		if err != nil {
			// A rejected input is a valid outcome, but the rejection must carry a
			// typed sentinel, exactly as the ReadFrame/RawStream errors below are
			// checked. A bare or mistyped error from NewReader is a contract break.
			if !isReaderSentinel(err) {
				t.Errorf("NewReader error = %v, want ErrCorrupt/ErrUnsupported/io.EOF", err)
			}
			return
		}

		// A window of len(data)%128 bytes (the default when that is 0) makes the
		// fuzzer vary the window against the frame layout.
		if w := len(data) % 128; w > 0 {
			r.win.buf = make([]byte, 0, w)
		}

		n := r.Info().FrameCount

		// Time seeks over the timing table built at open. Any outcome must be nil,
		// ErrOutOfRange or ErrUnsupported (never ErrCorrupt, never a panic), a
		// negative time must be ErrOutOfRange, an error must leave the cursor
		// where it was, and a success must land the cursor on the returned unit.
		for _, d := range []time.Duration{-1, 0, r.Info().Duration / 2, r.Info().Duration, math.MaxInt64} {
			before := [4]int64{int64(r.nextSample), int64(r.curChunk), r.sampleInChunk, r.curOffset}
			sample, skip, terr := r.SeekTime(d)
			after := [4]int64{int64(r.nextSample), int64(r.curChunk), r.sampleInChunk, r.curOffset}
			switch {
			case terr != nil:
				if !errors.Is(terr, ErrOutOfRange) && !errors.Is(terr, ErrUnsupported) {
					t.Errorf("SeekTime(%v) error = %v, want ErrOutOfRange or ErrUnsupported", d, terr)
				}
				if d < 0 && !errors.Is(terr, ErrOutOfRange) {
					t.Errorf("SeekTime(%v) error = %v, want ErrOutOfRange for a negative time", d, terr)
				}
				if before != after || sample != 0 || skip != 0 {
					t.Errorf("SeekTime(%v) failed but returned (%d, %d) or moved the cursor", d, sample, skip)
				}
			case d < 0:
				t.Errorf("SeekTime(%v) succeeded for a negative time", d)
			case sample < 0 || sample >= n || skip < 0 || r.nextSample != sample:
				t.Errorf("SeekTime(%v) = (%d, %d) with cursor at %d, FrameCount %d", d, sample, skip, r.nextSample, n)
			}
		}

		// One window feeds Info.Duration and SeekTime, so for any supported edit
		// list SeekTime refuses Duration itself and accepts 0 exactly when the
		// window is not empty. The rounding argument needs a media timescale of at
		// most 5e8 and a Duration that did not saturate.
		info := r.Info()
		if info.Duration < 0 || info.StartOffset < 0 || info.EncoderDelay < 0 || info.PresentedSamples < 0 {
			t.Errorf("negative Duration %v, StartOffset %v, EncoderDelay %d or PresentedSamples %d",
				info.Duration, info.StartOffset, info.EncoderDelay, info.PresentedSamples)
		}
		// Skip-and-keep stays inside the samples the timing table declares (a sum of 0
		// leaves only the mdhd duration, which the Reader does not keep), and an empty
		// window keeps nothing.
		if info.PresentedSamples > 0 {
			end := info.EncoderDelay + info.PresentedSamples
			sum := sumTicks(r.timeRuns)
			if declared := ticksToSamples(sum, r.timescale, info.SampleRate); end < 0 || (sum > 0 && uint64(end) > declared) {
				t.Errorf("EncoderDelay %d + PresentedSamples %d is past the %d declared samples", info.EncoderDelay, info.PresentedSamples, declared)
			}
			if info.Duration == 0 && r.timescale <= 5e8 {
				t.Errorf("PresentedSamples %d with Duration 0", info.PresentedSamples)
			}
		}
		if _, _, zerr := r.SeekTime(0); !errors.Is(zerr, ErrUnsupported) && r.timescale <= 5e8 && info.Duration < math.MaxInt64 {
			if _, _, derr := r.SeekTime(info.Duration); !errors.Is(derr, ErrOutOfRange) {
				t.Errorf("SeekTime(Duration %v) error = %v, want ErrOutOfRange", info.Duration, derr)
			}
			if (zerr == nil) != (info.Duration > 0) {
				t.Errorf("SeekTime(0) error = %v with Duration %v", zerr, info.Duration)
			}
		}

		// Seek around the sample tables before reading. Any in-range index must be
		// accepted (the tables were validated at open), and an index past the end
		// must be refused with ErrOutOfRange. The last seek is to 0, so the drain
		// below reads every unit through the cursor SeekSample computed.
		for _, at := range []int{n, n - 1, n / 2, 0} {
			serr := r.SeekSample(at)
			switch {
			case at < 0 || at >= n:
				if !errors.Is(serr, ErrOutOfRange) {
					t.Errorf("SeekSample(%d) of %d = %v, want ErrOutOfRange", at, n, serr)
				}
			case serr != nil:
				t.Errorf("SeekSample(%d) of %d = %v, want nil", at, n, serr)
			}
		}

		// Drain the access units. ReadFrame ends at a non-nil error, which must be
		// io.EOF or a wrapped corruption/unsupported sentinel, and every frame
		// before it must be the input's bytes at the offset the cursor named.
		for {
			off := r.curOffset
			frame, ferr := r.ReadFrame()
			if ferr != nil {
				if !isReaderSentinel(ferr) {
					t.Errorf("ReadFrame error = %v, want ErrCorrupt/ErrUnsupported/io.EOF", ferr)
				}
				break
			}
			if !bytes.Equal(frame, data[off:off+int64(len(frame))]) {
				t.Fatalf("frame at offset %d differs from the input bytes", off)
			}
		}

		// Drain the length-prefixed raw stream, which shares the Reader cursor.
		// io.Copy folds io.EOF into a nil return, so only a real error remains to
		// check against the sentinels.
		if _, cerr := io.Copy(io.Discard, r.RawStream()); cerr != nil && !isReaderSentinel(cerr) {
			t.Errorf("RawStream error = %v, want ErrCorrupt/ErrUnsupported/io.EOF", cerr)
		}
	})
}
