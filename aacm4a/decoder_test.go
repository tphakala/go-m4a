// SPDX-License-Identifier: MIT

package aacm4a

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	aac "github.com/tphakala/go-aac"
	aacpcm "github.com/tphakala/go-aac/pcm"

	"github.com/tphakala/go-m4a/internal/testutil"

	m4a "github.com/tphakala/go-m4a"
)

// frameBytes is the size of one decoded access unit in bytes.
func frameBytes(f *fixture) int { return aac.FrameSize * f.stride() }

func TestSeekableDecoderMatchesNewDecoder(t *testing.T) {
	fixtures := make(map[string]fixture)
	for _, tc := range exactConfigs {
		fixtures[tc.name] = exactFixture(t, tc.rate, tc.channels)
	}
	fixtures["pns48kStereo"] = pnsFixture(t, 48000, 2, 64000)
	for name, f := range fixtures {
		t.Run(name, func(t *testing.T) {
			d, _ := newSeekable(t, f.data)
			got, err := io.ReadAll(d)
			if err != nil {
				t.Fatalf("ReadAll: %v", err)
			}
			requireSame(t, "Read", got, linear(t, f.data))

			d2, _ := newSeekable(t, f.data)
			var buf bytes.Buffer
			if _, err := io.Copy(&buf, d2); err != nil {
				t.Fatalf("Copy: %v", err)
			}
			requireSame(t, "WriteTo", buf.Bytes(), got)
		})
	}
}

func TestSeekSampleBitExact(t *testing.T) {
	for _, tc := range exactConfigs {
		t.Run(tc.name, func(t *testing.T) {
			f := exactFixture(t, tc.rate, tc.channels)
			want := linear(t, f.data)
			d, info := newSeekable(t, f.data)
			fc := info.FrameCount
			for _, target := range []int{0, 1, seekPreRoll, seekPreRoll + 1, fc / 3, fc / 2, fc - 2, fc - 1} {
				if err := d.SeekSample(target); err != nil {
					t.Fatalf("SeekSample(%d): %v", target, err)
				}
				got, err := io.ReadAll(d)
				if err != nil {
					t.Fatalf("ReadAll after SeekSample(%d): %v", target, err)
				}
				requireSame(t, "remainder after SeekSample", got, want[target*frameBytes(&f):])
			}
		})
	}
}

func TestSeekTimeBitExact(t *testing.T) {
	for _, tc := range exactConfigs {
		t.Run(tc.name, func(t *testing.T) {
			f := exactFixture(t, tc.rate, tc.channels)
			want := linear(t, f.data)
			d, info := newSeekable(t, f.data)
			presented := info.PresentedSamples
			for _, n := range []int64{0, 1, 1023, 1024, 1025, presented / 2, presented - 1} {
				if err := d.SeekTime(sampleTime(n, tc.rate)); err != nil {
					t.Fatalf("SeekTime(%d samples): %v", n, err)
				}
				got, err := io.ReadAll(d)
				if err != nil {
					t.Fatalf("ReadAll after SeekTime(%d samples): %v", n, err)
				}
				requireSame(t, "remainder after SeekTime", got, want[(info.EncoderDelay+n)*int64(f.stride()):])
			}
		})
	}
}

// TestSeekableDecoderSeekSequence replays random operations against a model that
// is just a byte position in the Decoder's own linear read.
func TestSeekableDecoderSeekSequence(t *testing.T) {
	mono, stereo := exactFixture(t, 44100, 1), exactFixture(t, 48000, 2)
	pns := pnsFixture(t, 48000, 2, 64000)
	for _, tc := range []struct {
		name string
		f    fixture
		data []byte
	}{
		{"mono44k", mono, mono.data},
		{"stereo48k", stereo, stereo.data},
		{"pnsEmptyUnits", pns, pns.remux(t, pns.withEmptyUnits(pns.emptyRuns()...))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.f
			want := linearSeekable(t, tc.data)
			stride := int64(f.stride())
			for seed := uint64(1); seed <= 8; seed++ {
				rng := rand.New(rand.NewPCG(seed, seed*977)) //nolint:gosec // G404: a fixed-seed operation script, not a security boundary.
				d, info := newSeekable(t, tc.data)
				presented := info.PresentedSamples
				fc := int64(info.FrameCount)
				pos := int64(0)
				for op := range 200 {
					switch rng.IntN(5) {
					case 0:
						k := rng.Int64N(fc+5) - 2
						err := d.SeekSample(int(k))
						if k >= 0 && k < fc {
							if err != nil {
								t.Fatalf("seed %d op %d: SeekSample(%d): %v", seed, op, k, err)
							}
							pos = k * aac.FrameSize * stride
						} else if !errors.Is(err, m4a.ErrOutOfRange) {
							t.Fatalf("seed %d op %d: SeekSample(%d) = %v, want ErrOutOfRange", seed, op, k, err)
						}
					case 1:
						n := rng.Int64N(presented+5) - 2
						err := d.SeekTime(sampleTime(n, f.rate))
						if n >= 0 && n < presented {
							if err != nil {
								t.Fatalf("seed %d op %d: SeekTime(%d samples): %v", seed, op, n, err)
							}
							pos = (info.EncoderDelay + n) * stride
						} else if !errors.Is(err, m4a.ErrOutOfRange) {
							t.Fatalf("seed %d op %d: SeekTime(%d samples) = %v, want ErrOutOfRange", seed, op, n, err)
						}
					case 2:
						if err := d.SeekTime(info.Duration); !errors.Is(err, m4a.ErrOutOfRange) {
							t.Fatalf("seed %d op %d: SeekTime(Duration) = %v, want ErrOutOfRange", seed, op, err)
						}
					case 3:
						if rng.IntN(8) != 0 {
							continue
						}
						var buf bytes.Buffer
						if _, err := d.WriteTo(&buf); err != nil {
							t.Fatalf("seed %d op %d: WriteTo: %v", seed, op, err)
						}
						requireSame(t, "WriteTo", buf.Bytes(), want[pos:])
						pos = int64(len(want))
						if n, err := d.Read(make([]byte, 16)); n != 0 || !errors.Is(err, io.EOF) {
							t.Fatalf("seed %d op %d: Read after WriteTo = %d, %v, want 0, EOF", seed, op, n, err)
						}
					default:
						buf := make([]byte, 1+rng.IntN(9000))
						n, err := d.Read(buf)
						if pos == int64(len(want)) {
							if n != 0 || !errors.Is(err, io.EOF) {
								t.Fatalf("seed %d op %d: Read at end = %d, %v, want 0, EOF", seed, op, n, err)
							}
							continue
						}
						if err != nil || n == 0 {
							t.Fatalf("seed %d op %d: Read = %d, %v at %d of %d", seed, op, n, err, pos, len(want))
						}
						requireSame(t, "Read", buf[:n], want[pos:pos+int64(n)])
						pos += int64(n)
					}
				}
			}
		})
	}
}

func TestSeekOutOfRangeKeepsPosition(t *testing.T) {
	f := exactFixture(t, 48000, 1)
	want := linear(t, f.data)
	d, info := newSeekable(t, f.data)
	head := make([]byte, 0, len(want))
	head = head[:3001]
	if _, err := io.ReadFull(d, head); err != nil {
		t.Fatalf("ReadFull: %v", err)
	}
	for name, err := range map[string]error{
		"SeekSample(-1)":       d.SeekSample(-1),
		"SeekSample(FC)":       d.SeekSample(info.FrameCount),
		"SeekTime(-1ns)":       d.SeekTime(-time.Nanosecond),
		"SeekTime(Duration)":   d.SeekTime(info.Duration),
		"SeekTime(Duration+1)": d.SeekTime(info.Duration + time.Hour),
	} {
		if !errors.Is(err, m4a.ErrOutOfRange) {
			t.Errorf("%s = %v, want ErrOutOfRange", name, err)
		}
	}
	rest, err := io.ReadAll(d)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	requireSame(t, "head plus rest", append(head, rest...), want)
}

func TestSeekTimeUnsupportedEditList(t *testing.T) {
	f := exactFixture(t, 48000, 1)
	want := linear(t, f.data)
	data := bytes.Clone(f.data)
	i := bytes.Index(data, []byte("elst"))
	if i < 0 {
		t.Fatal("no elst box in the fixture")
	}
	// Past the fourcc: version and flags, entry count, then the first entry's
	// segment duration and media time (4 bytes each in version 0, 8 in version 1),
	// then media_rate_integer.
	rateOff := i + 4 + 4 + 4 + 8
	if data[i+4] == 1 {
		rateOff = i + 4 + 4 + 4 + 16
	}
	binary.BigEndian.PutUint16(data[rateOff:], 2)

	d, _ := newSeekable(t, data)
	head := make([]byte, 0, len(want))
	head = head[:5000]
	if _, err := io.ReadFull(d, head); err != nil {
		t.Fatalf("ReadFull: %v", err)
	}
	if err := d.SeekTime(0); !errors.Is(err, m4a.ErrUnsupported) {
		t.Fatalf("SeekTime(0) = %v, want ErrUnsupported", err)
	}
	rest, err := io.ReadAll(d)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	requireSame(t, "head plus rest", append(head, rest...), want)

	if err := d.SeekSample(40); err != nil {
		t.Fatalf("SeekSample after the rejected SeekTime: %v", err)
	}
	got, err := io.ReadAll(d)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	requireSame(t, "remainder after SeekSample", got, want[40*frameBytes(&f):])
}

// auRanges returns each access unit's byte range in data, which must be a plain
// file from m4a.Writer with the units contiguous in mdat.
func auRanges(t *testing.T, data []byte) [][2]int {
	t.Helper()
	rd, err := m4a.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	start, _ := testutil.MDATPayload(t, data)
	var out [][2]int
	off := start
	for {
		au, err := rd.ReadFrame()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("ReadFrame: %v", err)
		}
		if !bytes.Equal(data[off:off+len(au)], au) {
			t.Fatalf("access unit %d is not contiguous in mdat", len(out))
		}
		out = append(out, [2]int{off, off + len(au)})
		off += len(au)
	}
}

// corruptUnit returns a copy of the mono file data whose access unit k fails to
// decode: it opens with a channel pair element, which a mono stream cannot hold.
func corruptUnit(t *testing.T, data []byte, k int) []byte {
	t.Helper()
	bad := bytes.Clone(data)
	bad[auRanges(t, data)[k][0]] = 0x20
	return bad
}

func TestSeekableDecoderErrorLatchAndRecovery(t *testing.T) {
	f := exactFixture(t, 44100, 1)
	clean := linear(t, f.data)
	k := len(f.aus) / 2
	bad := corruptUnit(t, f.data, k)

	d, _ := newSeekable(t, bad)
	got, err := io.ReadAll(d)
	if !errors.Is(err, aacpcm.ErrCorruptStream) || !errors.Is(err, m4a.ErrCorrupt) {
		t.Fatalf("ReadAll error = %v, want both aacpcm.ErrCorruptStream and m4a.ErrCorrupt", err)
	}
	requireSame(t, "output before the bad unit", got, clean[:k*frameBytes(&f)])
	if n, err2 := d.Read(make([]byte, 8)); n != 0 || !errors.Is(err2, err) {
		t.Fatalf("second Read = %d, %v, want 0 and the latched %v", n, err2, err)
	}
	if _, err2 := d.WriteTo(io.Discard); !errors.Is(err2, err) {
		t.Fatalf("WriteTo = %v, want the latched %v", err2, err)
	}

	if err := d.SeekSample(k + 1 + seekPreRoll); err != nil {
		t.Fatalf("SeekSample past the bad unit: %v", err)
	}
	rest, err := io.ReadAll(d)
	if err != nil {
		t.Fatalf("ReadAll after recovery: %v", err)
	}
	requireSame(t, "remainder after recovery", rest, clean[(k+1+seekPreRoll)*frameBytes(&f):])

	// The pre-roll of a seek just after the bad unit decodes it, and that error
	// must surface rather than be skipped.
	if err := d.SeekSample(k + 1); err != nil {
		t.Fatalf("SeekSample(k+1) is lazy and must succeed: %v", err)
	}
	if n, err := d.Read(make([]byte, 64)); n != 0 || !errors.Is(err, m4a.ErrCorrupt) {
		t.Fatalf("Read through a bad pre-roll unit = %d, %v, want 0 and ErrCorrupt", n, err)
	}
}

// TestDecodersStreamCutAfterOpen pins the error shape of both constructors when
// the stream ends at an access unit boundary after the decoder was built: the
// Reader reports a wrapped io.ErrUnexpectedEOF, which NewDecoder's decoder wraps
// in aacpcm.ErrCorruptStream and NewSeekableDecoder's Decoder returns as is.
// Neither may end as if the stream were complete (io.ReadAll returns nil on a
// clean io.EOF), and neither carries m4a.ErrCorrupt, since the container is
// intact. The cut sits on a unit boundary so the refill reads no byte: without
// the Reader's mapping that is a bare io.EOF, the clean end go-aac's raw stream
// reader looks for. Neither constructor reads a frame, so the source swap is
// first seen by the frame read.
func TestDecodersStreamCutAfterOpen(t *testing.T) {
	f := exactFixture(t, 44100, 1)
	ranges := auRanges(t, f.data)
	cutAt := ranges[len(ranges)/2][0]

	constructors := []struct {
		name        string
		open        func(io.ReadSeeker) (io.Reader, error)
		wantCorrupt bool // errors.Is(err, aacpcm.ErrCorruptStream)
	}{
		{name: "NewDecoder", wantCorrupt: true, open: func(r io.ReadSeeker) (io.Reader, error) {
			d, _, err := NewDecoder(r)
			return d, err
		}},
		{name: "NewSeekableDecoder", open: func(r io.ReadSeeker) (io.Reader, error) {
			d, _, err := NewSeekableDecoder(r)
			return d, err
		}},
	}
	for _, c := range constructors {
		t.Run(c.name, func(t *testing.T) {
			src := &struct{ io.ReadSeeker }{bytes.NewReader(f.data)}
			d, err := c.open(src)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			src.ReadSeeker = bytes.NewReader(f.data[:cutAt])

			_, err = io.ReadAll(d)
			if err == nil {
				t.Fatal("ReadAll succeeded, want an error for a stream cut short")
			}
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Errorf("error %q does not match io.ErrUnexpectedEOF", err)
			}
			if errors.Is(err, m4a.ErrCorrupt) {
				t.Errorf("error %q matches m4a.ErrCorrupt, but the container is not at fault", err)
			}
			if got := errors.Is(err, aacpcm.ErrCorruptStream); got != c.wantCorrupt {
				t.Errorf("error %q matches aacpcm.ErrCorruptStream = %t, want %t", err, got, c.wantCorrupt)
			}
		})
	}
}

func TestSeekableDecoderFragmented(t *testing.T) {
	f := exactFixture(t, 48000, 2)
	stream, segments := fragmentedStream(t, f.aus, f.wcfg)
	if segments < 2 {
		t.Fatalf("got %d segments, want at least 2", segments)
	}
	want := linear(t, stream)
	d, info := newSeekable(t, stream)
	fc := info.FrameCount
	for _, target := range []int{0, 1, seekPreRoll + 1, fc / 3, fc / 2, fc - 1} {
		if err := d.SeekSample(target); err != nil {
			t.Fatalf("SeekSample(%d): %v", target, err)
		}
		got, err := io.ReadAll(d)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		requireSame(t, "remainder after SeekSample", got, want[target*frameBytes(&f):])
	}
	presented := info.PresentedSamples
	for _, n := range []int64{0, 1, 1025, presented / 2, presented - 1} {
		if err := d.SeekTime(sampleTime(n, 48000)); err != nil {
			t.Fatalf("SeekTime(%d samples): %v", n, err)
		}
		got, err := io.ReadAll(d)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		requireSame(t, "remainder after SeekTime", got, want[(info.EncoderDelay+n)*int64(f.stride()):])
	}
}

func TestSeekTimeIntoOverlongUnit(t *testing.T) {
	f := exactFixture(t, 48000, 1)
	const j = 10
	var ws testutil.WriteSeeker
	w, err := m4a.NewWriter(&ws, f.wcfg)
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	for i, au := range f.aus {
		dur := uint32(aac.FrameSize)
		if i == j {
			dur = 4096
		}
		if err := w.WriteFrameDuration(au, dur); err != nil {
			t.Fatalf("WriteFrameDuration: %v", err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	data := ws.Bytes()
	want := linear(t, data)
	d, info := newSeekable(t, data)

	// Presentation time n is media tick EncoderDelay+n; unit j starts at tick
	// j*1024 and spans 4096 ticks.
	at := func(tick int64) time.Duration { return sampleTime(tick-info.EncoderDelay, 48000) }

	if err := d.SeekTime(at(j*aac.FrameSize + 500)); err != nil {
		t.Fatalf("SeekTime into the first 1024 samples of the long unit: %v", err)
	}
	got, err := io.ReadAll(d)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	requireSame(t, "remainder", got, want[(j*aac.FrameSize+500)*f.stride():])

	err = d.SeekTime(at(j*aac.FrameSize + 2000))
	if !errors.Is(err, m4a.ErrUnsupported) {
		t.Fatalf("SeekTime into the long unit's second half = %v, want ErrUnsupported", err)
	}
	if n, err2 := d.Read(make([]byte, 64)); n != 0 || !errors.Is(err2, m4a.ErrUnsupported) {
		t.Fatalf("Read after the refused seek = %d, %v, want 0 and ErrUnsupported", n, err2)
	}
	if err := d.SeekSample(20); err != nil {
		t.Fatalf("SeekSample: %v", err)
	}
	got, err = io.ReadAll(d)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	requireSame(t, "remainder after recovery", got, want[20*frameBytes(&f):])
}

// TestSeekableDecoderPNS checks every target on streams with noise substitution,
// as encoded and with access units that hold no audio element. The expected
// output comes from NewDecoder alone: each run of units between the empty ones
// decoded as a stream of its own, with silence for the empty ones.
func TestSeekableDecoderPNS(t *testing.T) {
	for _, ch := range []int{1, 2} {
		f := pnsFixture(t, 48000, ch, 32000*ch)
		for _, tc := range []struct {
			name  string
			empty []int
		}{{"as encoded", nil}, {"empty units", f.emptyRuns()}} {
			t.Run(fmt.Sprintf("%dch/%s", ch, tc.name), func(t *testing.T) {
				fb := frameBytes(&f)
				var want []byte
				from := 0
				for _, i := range append(slices.Clone(tc.empty), len(f.aus)) {
					if from < i {
						want = append(want, linear(t, f.remux(t, f.aus[from:i]))...)
					}
					if i < len(f.aus) {
						want = append(want, make([]byte, fb)...)
					}
					from = i + 1
				}

				data := f.remux(t, f.withEmptyUnits(tc.empty...))
				requireSame(t, "linear read", linearSeekable(t, data), want)
				if got := len(want) - len(linear(t, data)); got != len(tc.empty)*fb {
					t.Errorf("NewDecoder's output is %d bytes shorter, want %d; update the Decoder docs", got, len(tc.empty)*fb)
				}

				d, info := newSeekable(t, data)
				for target := info.FrameCount - 1; target >= 0; target-- {
					if err := d.SeekSample(target); err != nil {
						t.Fatalf("SeekSample(%d): %v", target, err)
					}
					got, err := io.ReadAll(io.LimitReader(d, int64(8*fb)))
					if err != nil {
						t.Fatalf("read after SeekSample(%d): %v", target, err)
					}
					ref := want[target*fb:]
					requireSame(t, fmt.Sprintf("after SeekSample(%d)", target), got, ref[:min(len(ref), 8*fb)])
				}
			})
		}
	}
}

// TestSeekableDecoderSeekPastBadUnit seeks around one unit the decoder cannot
// decode, or the container refuses to hand out. The codec never sees such a unit,
// so the expected output is NewDecoder's on the same stream without it.
func TestSeekableDecoderSeekPastBadUnit(t *testing.T) {
	const k = 60
	f := pnsFixture(t, 44100, 1, 32000)
	fb := frameBytes(&f)
	want := linear(t, f.remux(t, slices.Delete(slices.Clone(f.aus), k, k+1)))

	oversized := slices.Clone(f.aus)
	oversized[k] = make([]byte, 70000)

	// Give unit k size 0 and its bytes to the unit before, which keeps every
	// offset valid. stsz holds, past the fourcc, version and flags, the constant
	// size and the count, then one size per unit.
	zeroSize := bytes.Clone(f.data)
	entry := zeroSize[bytes.Index(zeroSize, []byte("stsz"))+16+4*(k-1):]
	be := binary.BigEndian
	be.PutUint32(entry, be.Uint32(entry)+be.Uint32(entry[4:]))
	be.PutUint32(entry[4:], 0)

	for _, tc := range []struct {
		name string
		data []byte
		want error
	}{
		{"corrupt", corruptUnit(t, f.data, k), aacpcm.ErrCorruptStream},
		{"oversized", f.remux(t, oversized), m4a.ErrUnsupported},
		{"zero size", zeroSize, m4a.ErrCorrupt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, _ := newSeekable(t, tc.data)
			stopsAtK := func(what string, target int) {
				t.Helper()
				got, err := io.ReadAll(d)
				if !errors.Is(err, tc.want) {
					t.Fatalf("%s: error = %v, want %v", what, err, tc.want)
				}
				requireSame(t, what, got, want[target*fb:k*fb])
			}
			seek := func(target int) {
				t.Helper()
				if err := d.SeekSample(target); err != nil {
					t.Fatalf("SeekSample(%d): %v", target, err)
				}
			}

			stopsAtK("linear read", 0)
			seek(k - 1)
			stopsAtK("back to the unit before, after a linear read", k-1)

			for _, target := range []int{k + 2, k + 30, k + 2} {
				seek(target)
				got, err := io.ReadAll(d)
				if err != nil {
					t.Fatalf("ReadAll after SeekSample(%d): %v", target, err)
				}
				requireSame(t, fmt.Sprintf("after SeekSample(%d)", target), got, want[(target-1)*fb:])
			}

			// The bad unit is the target, then the pre-roll. The first time, the unit
			// before it is decoded as pre-roll only, so its PCM is not exact and must
			// not be served by the seek back to it.
			seek(k)
			stopsAtK("the bad unit as target", k)
			seek(k - 1)
			stopsAtK("back to the unit before, after a failed seek", k-1)
			seek(k + 1)
			stopsAtK("the bad unit as pre-roll", k)
		})
	}
}

// source is a file that can fail from a given offset on, and records the lowest
// offset sought.
type source struct {
	*bytes.Reader

	failAt int64
	err    error // returned for reads at or past failAt; nil reads normally
	lowest int64
}

func (s *source) Seek(offset int64, whence int) (int64, error) {
	pos, err := s.Reader.Seek(offset, whence)
	s.lowest = min(s.lowest, pos)
	return pos, err
}

func (s *source) Read(p []byte) (int, error) {
	if s.err != nil {
		left := s.failAt - (s.Size() - int64(s.Len()))
		if left <= 0 {
			return 0, s.err
		}
		p = p[:min(int64(len(p)), left)]
	}
	return s.Reader.Read(p)
}

// TestSeekableDecoderSkipReadError fails the source while a seek skips ahead.
// Unlike a damaged unit, that must end the read, and seeks must be exact again
// once the source works.
func TestSeekableDecoderSkipReadError(t *testing.T) {
	const k, target = 100, 120
	f := pnsFixture(t, 48000, 2, 64000)
	want := linear(t, f.data)
	failAt := int64(auRanges(t, f.data)[k][0])
	boom := errors.New("read failed")
	for _, tc := range []struct {
		name      string
		err, want error
	}{
		{"source error", boom, boom},
		{"source cut short", io.EOF, io.ErrUnexpectedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, next := range []int{k - 1, k, k + 1, target} {
				src := &source{Reader: bytes.NewReader(f.data), failAt: failAt}
				d, _, err := NewSeekableDecoder(src)
				if err != nil {
					t.Fatalf("NewSeekableDecoder: %v", err)
				}
				src.err = tc.err
				if err := d.SeekSample(target); err != nil {
					t.Fatalf("SeekSample(%d): %v", target, err)
				}
				for range 2 { // the second read gets the latched error
					n, err := d.Read(make([]byte, 64))
					if n != 0 || !errors.Is(err, tc.want) || errors.Is(err, m4a.ErrCorrupt) {
						t.Fatalf("Read = %d, %v, want 0 and %v without ErrCorrupt", n, err, tc.want)
					}
				}

				src.err = nil
				if err := d.SeekSample(next); err != nil {
					t.Fatalf("SeekSample(%d): %v", next, err)
				}
				got, err := io.ReadAll(d)
				if err != nil {
					t.Fatalf("ReadAll after SeekSample(%d): %v", next, err)
				}
				requireSame(t, fmt.Sprintf("after SeekSample(%d)", next), got, want[next*frameBytes(&f):])
			}
		})
	}
}

// TestSeekableDecoderSeekGoesOn checks that only a seek back past the unit last
// read starts over from the beginning of the stream. The others must go on from
// where the decoder is, or each would cost a skip through the whole file.
func TestSeekableDecoderSeekGoesOn(t *testing.T) {
	f := pnsFixture(t, 48000, 2, 64000)
	fb := frameBytes(&f)
	data := f.remux(t, slices.Repeat(f.aus, 20))
	want := linearSeekable(t, data)
	src := &source{Reader: bytes.NewReader(data)}
	d, info, err := NewSeekableDecoder(src)
	if err != nil {
		t.Fatalf("NewSeekableDecoder: %v", err)
	}

	seek := func(target int) {
		t.Helper()
		if err := d.SeekSample(target); err != nil {
			t.Fatalf("SeekSample(%d): %v", target, err)
		}
	}
	// check reads half a unit, which must be the output from sample on.
	check := func(sample int) {
		t.Helper()
		got := make([]byte, fb/2)
		if _, err := io.ReadFull(d, got); err != nil {
			t.Fatalf("read at sample %d: %v", sample, err)
		}
		off := sample * f.stride()
		requireSame(t, fmt.Sprintf("at sample %d", sample), got, want[off:off+len(got)])
	}

	at := info.FrameCount / 2
	early := int64(len(data) / 3) // well past the start, well before unit at
	seek(at)
	check(at * aac.FrameSize)

	src.lowest = int64(len(data))
	seek(at) // the unit just read
	check(at * aac.FrameSize)
	inside := at*aac.FrameSize + 300 // the same unit, by time
	if err := d.SeekTime(sampleTime(int64(inside)-info.EncoderDelay, f.rate)); err != nil {
		t.Fatalf("SeekTime: %v", err)
	}
	check(inside)
	seek(at + 1) // the next unit
	check((at + 1) * aac.FrameSize)
	seek(at + 500) // ahead
	check((at + 500) * aac.FrameSize)
	seek(3) // back, then ahead before any read
	seek(at + 900)
	check((at + 900) * aac.FrameSize)
	if src.lowest < early {
		t.Errorf("a seek that can go on read from offset %d of %d", src.lowest, len(data))
	}

	seek(3)
	check(3 * aac.FrameSize)
	if src.lowest >= early {
		t.Errorf("a seek back read from offset %d at the lowest, so this test cannot see one starting over", src.lowest)
	}
}

func TestNewSeekableDecoderHEAACSentinels(t *testing.T) {
	base := buildAACContainer(t, ascAACLC)
	for _, tc := range []struct {
		name   string
		asc    []byte
		wantPS bool
	}{{"HE-AAC", ascHEAAC, false}, {"HE-AACv2", ascHEAACv2, true}} {
		t.Run(tc.name, func(t *testing.T) {
			data := rewriteASC(t, base, ascAACLC, tc.asc)
			d, info, err := NewSeekableDecoder(bytes.NewReader(data))
			if err == nil || d != nil {
				t.Fatalf("NewSeekableDecoder = %v, %v, want a nil decoder and an error", d, err)
			}
			if !errors.Is(err, aacpcm.ErrUnsupportedSBR) || !errors.Is(err, aacpcm.ErrUnsupported) || !errors.Is(err, m4a.ErrUnsupported) {
				t.Errorf("err = %v, want aacpcm.ErrUnsupportedSBR, aacpcm.ErrUnsupported and m4a.ErrUnsupported", err)
			}
			if got := errors.Is(err, aacpcm.ErrUnsupportedPS); got != tc.wantPS {
				t.Errorf("errors.Is(err, ErrUnsupportedPS) = %v, want %v", got, tc.wantPS)
			}
			if info.Codec != m4a.CodecAACLC {
				t.Errorf("info.Codec = %v, want the Info returned alongside the error", info.Codec)
			}
		})
	}

	t.Run("reserved sampling index", func(t *testing.T) {
		// Sampling frequency index 13 is reserved: object type 2, index 13, one channel.
		data := rewriteASC(t, base, ascAACLC, []byte{0x16, 0x88, 0x00})
		d, _, err := NewSeekableDecoder(bytes.NewReader(data))
		if err == nil || d != nil {
			t.Fatalf("NewSeekableDecoder = %v, %v, want a nil decoder and an error", d, err)
		}
		t.Logf("reserved sampling index: %v", err)
		if !errors.Is(err, m4a.ErrCorrupt) && !errors.Is(err, m4a.ErrUnsupported) {
			t.Errorf("err = %v, want an m4a sentinel", err)
		}
	})
}

func TestNewSeekableDecoderNotAAC(t *testing.T) {
	for _, name := range []string{"opus_mono48k.mp4", "flac_mono44k.mp4"} {
		data, err := os.ReadFile(filepath.Join("..", "testdata", "interop", name))
		if err != nil {
			t.Fatal(err)
		}
		d, _, err := NewSeekableDecoder(bytes.NewReader(data))
		if d != nil || !errors.Is(err, m4a.ErrUnsupported) {
			t.Errorf("%s: NewSeekableDecoder = %v, %v, want a nil decoder and ErrUnsupported", name, d, err)
		}
	}
}

func TestNewSeekableDecoderGarbage(t *testing.T) {
	d, _, err := NewSeekableDecoder(bytes.NewReader([]byte("this is definitely not an mp4 container")))
	if err == nil || d != nil {
		t.Fatalf("NewSeekableDecoder = %v, %v, want a nil decoder and an error", d, err)
	}
}

func TestDecodersForwardReaderOptions(t *testing.T) {
	f := exactFixture(t, 48000, 1)
	if _, _, err := NewDecoder(bytes.NewReader(f.data)); err != nil {
		t.Fatalf("NewDecoder without options: %v", err)
	}
	if _, _, err := NewSeekableDecoder(bytes.NewReader(f.data)); err != nil {
		t.Fatalf("NewSeekableDecoder without options: %v", err)
	}
	if _, _, err := NewDecoder(bytes.NewReader(f.data), m4a.WithMaxBoxBuffer(16)); !errors.Is(err, m4a.ErrBoxTooLarge) {
		t.Errorf("NewDecoder with a 16-byte box limit = %v, want ErrBoxTooLarge", err)
	}
	if _, _, err := NewSeekableDecoder(bytes.NewReader(f.data), m4a.WithMaxBoxBuffer(16)); !errors.Is(err, m4a.ErrBoxTooLarge) {
		t.Errorf("NewSeekableDecoder with a 16-byte box limit = %v, want ErrBoxTooLarge", err)
	}
}

func TestSeekableDecoderOversizedAccessUnit(t *testing.T) {
	asc, err := audioSpecificConfig(48000, 1)
	if err != nil {
		t.Fatal(err)
	}
	var ws testutil.WriteSeeker
	w, err := m4a.NewWriter(&ws, m4a.WriterConfig{SampleRate: 48000, Channels: 1, ASC: asc})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	if err := w.WriteFrame(make([]byte, 70000)); err != nil {
		t.Fatalf("WriteFrame: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	d, _ := newSeekable(t, ws.Bytes())
	if n, err := d.Read(make([]byte, 64)); n != 0 || !errors.Is(err, m4a.ErrUnsupported) {
		t.Fatalf("Read = %d, %v, want 0 and ErrUnsupported", n, err)
	}
	if cap(d.au) > maxAccessUnit {
		t.Errorf("access unit buffer grew to %d, above the %d ceiling", cap(d.au), maxAccessUnit)
	}
	nd, _, err := NewDecoder(bytes.NewReader(ws.Bytes()))
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	if _, err := io.ReadAll(nd); !errors.Is(err, m4a.ErrUnsupported) {
		t.Errorf("NewDecoder decode of the same file = %v, want ErrUnsupported", err)
	}
}

func TestSeekableDecoderReadAllocs(t *testing.T) {
	f := exactFixture(t, 48000, 2)
	d, _ := newSeekable(t, f.remux(t, f.withEmptyUnits(10, 30)))
	buf := make([]byte, frameBytes(&f))
	if _, err := io.ReadFull(d, buf); err != nil {
		t.Fatal(err)
	}
	if n := testing.AllocsPerRun(20, func() {
		if _, err := io.ReadFull(d, buf); err != nil {
			t.Fatal(err)
		}
	}); n != 0 {
		t.Errorf("steady-state Read allocates %v times per access unit, want 0", n)
	}
	// The seek to 20 starts over, the one to 50 skips ahead, and each passes an
	// empty unit.
	if n := testing.AllocsPerRun(20, func() {
		for _, target := range []int{50, 20} {
			if err := d.SeekSample(target); err != nil {
				t.Fatal(err)
			}
			if _, err := io.ReadFull(d, buf); err != nil {
				t.Fatal(err)
			}
		}
	}); n != 0 {
		t.Errorf("two seeks, each with a read, allocate %v times, want 0", n)
	}
}

// TestSeekableDecoderInterop seeks to every unit of files from other encoders.
// The ffmpeg ones use noise substitution.
func TestSeekableDecoderInterop(t *testing.T) {
	for _, name := range []string{
		"afconvert_mono48k.m4a", "afconvert_stereo44k.m4a",
		"ffmpeg_mono48k.m4a", "ffmpeg_stereo44k.m4a", "ffmpeg_noedit_mono48k.m4a",
	} {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("..", "testdata", "interop", name))
			if err != nil {
				t.Fatal(err)
			}
			want := linear(t, data)
			d, info := newSeekable(t, data)
			for target := range info.FrameCount {
				if err := d.SeekSample(target); err != nil {
					t.Fatalf("SeekSample(%d): %v", target, err)
				}
				got, err := io.ReadAll(d)
				if err != nil {
					t.Fatalf("ReadAll after SeekSample(%d): %v", target, err)
				}
				requireSame(t, fmt.Sprintf("after SeekSample(%d)", target), got, want[target*aac.FrameSize*info.Channels*2:])
			}
		})
	}
}

// failingWriter accepts limit bytes, then fails (err set) or short-writes (err
// nil, the writer reports fewer bytes than given without an error).
type failingWriter struct {
	buf   bytes.Buffer
	limit int
	err   error
}

func (w *failingWriter) Write(p []byte) (int, error) {
	n := min(len(p), max(0, w.limit-w.buf.Len()))
	w.buf.Write(p[:n])
	if n < len(p) {
		return n, w.err
	}
	return n, nil
}

func TestSeekableDecoderWriteToFailures(t *testing.T) {
	f := exactFixture(t, 44100, 1)
	clean := linear(t, f.data)
	k := len(f.aus) / 2

	t.Run("decode error", func(t *testing.T) {
		d, _ := newSeekable(t, corruptUnit(t, f.data, k))
		var buf bytes.Buffer
		n, err := d.WriteTo(&buf)
		if !errors.Is(err, aacpcm.ErrCorruptStream) || !errors.Is(err, m4a.ErrCorrupt) {
			t.Fatalf("WriteTo error = %v, want both aacpcm.ErrCorruptStream and m4a.ErrCorrupt", err)
		}
		if n != int64(k*frameBytes(&f)) {
			t.Errorf("WriteTo count = %d, want %d", n, k*frameBytes(&f))
		}
		requireSame(t, "bytes written before the error", buf.Bytes(), clean[:k*frameBytes(&f)])
	})

	t.Run("writer error", func(t *testing.T) {
		d, _ := newSeekable(t, f.data)
		boom := errors.New("disk full")
		w := &failingWriter{limit: 1000, err: boom}
		n, err := d.WriteTo(w)
		if !errors.Is(err, boom) || n != 1000 {
			t.Fatalf("WriteTo = %d, %v, want 1000 and the writer's own error", n, err)
		}
		// The writer's failure is not a decode error: the decoder keeps going
		// from the bytes the writer did not take.
		rest, err := io.ReadAll(d)
		if err != nil {
			t.Fatalf("ReadAll after a writer error: %v", err)
		}
		requireSame(t, "tail after a writer error", rest, clean[1000:])
	})

	t.Run("short write", func(t *testing.T) {
		d, _ := newSeekable(t, f.data)
		w := &failingWriter{limit: 700}
		n, err := d.WriteTo(w)
		if !errors.Is(err, io.ErrShortWrite) || n != 700 {
			t.Fatalf("WriteTo = %d, %v, want 700 and io.ErrShortWrite", n, err)
		}
		rest, err := io.ReadAll(d)
		if err != nil {
			t.Fatalf("ReadAll after a short write: %v", err)
		}
		requireSame(t, "tail after a short write", rest, clean[700:])
	})
}
