// SPDX-License-Identifier: MIT

package flacm4a

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"testing"
	"time"

	m4a "github.com/tphakala/go-m4a"
	"github.com/tphakala/go-m4a/internal/testutil"
)

// genS16 builds interleaved little-endian 16-bit PCM: a per-channel sine at a
// distinct frequency.
func genS16(samplesPerCh, channels int) []byte {
	out := make([]byte, 0, samplesPerCh*channels*2)
	for i := range samplesPerCh {
		for c := range channels {
			v := int16(math.Round(20000 * math.Sin(float64(i)*(0.02+0.005*float64(c)))))
			out = binary.LittleEndian.AppendUint16(out, uint16(v))
		}
	}
	return out
}

func TestFLACRoundTrip(t *testing.T) {
	cases := []struct {
		name         string
		sampleRate   int
		channels     int
		samplesPerCh int
	}{
		{"mono44k", 44100, 1, 9000},
		{"stereo48k", 48000, 2, 12000},
		{"mono48k_short", 48000, 1, 100},
		{"5.1_48k", 48000, 6, 8000},
		{"7.1_48k", 48000, 8, 4000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pcm := genS16(tc.samplesPerCh, tc.channels)

			var buf testutil.WriteSeeker
			cfg := Config{SampleRate: tc.sampleRate, Channels: tc.channels, BitDepth: 16, CompressionLevel: 5}
			if err := EncodeInterleaved(&buf, cfg, pcm); err != nil {
				t.Fatalf("EncodeInterleaved: %v", err)
			}

			got, info, err := DecodeInterleaved(bytes.NewReader(buf.Bytes()))
			if err != nil {
				t.Fatalf("DecodeInterleaved: %v", err)
			}
			if info.Codec != m4a.CodecFLAC {
				t.Errorf("Codec = %v, want FLAC", info.Codec)
			}
			if info.SampleRate != tc.sampleRate || info.Channels != tc.channels {
				t.Errorf("format = %d Hz / %d ch, want %d/%d", info.SampleRate, info.Channels, tc.sampleRate, tc.channels)
			}
			// FLAC is lossless, so the decode must be byte-identical to the input.
			if !bytes.Equal(got, pcm) {
				t.Errorf("round-trip PCM mismatch: got %d bytes, want %d bytes", len(got), len(pcm))
			}
		})
	}
}

// TestFLACEncodeErrors covers the config guards that must reject bad input before
// go-flac sees it.
func TestFLACEncodeErrors(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
		pcm  []byte
	}{
		{"zero channels", Config{SampleRate: 44100, Channels: 0, BitDepth: 16}, make([]byte, 12)},
		{"too many channels", Config{SampleRate: 44100, Channels: 9, BitDepth: 16}, make([]byte, 36)},
		// A non-byte-aligned bit depth would compute the wrong stride and mis-parse.
		{"non-byte-aligned bit depth", Config{SampleRate: 44100, Channels: 1, BitDepth: 20}, make([]byte, 12)},
		{"partial trailing sample", Config{SampleRate: 44100, Channels: 2, BitDepth: 16}, make([]byte, 6)}, // stride 4, 6 bytes
		// Empty input used to fail only at Close, after the file header was written.
		{"empty pcm", Config{SampleRate: 44100, Channels: 1, BitDepth: 16}, []byte{}},
		{"sample rate go-flac rejects", Config{SampleRate: 0, Channels: 1, BitDepth: 16}, make([]byte, 12)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf testutil.WriteSeeker
			err := EncodeInterleavedContext(&testutil.CancelAfter{}, &buf, tc.cfg, tc.pcm)
			if err == nil || errors.Is(err, context.Canceled) {
				t.Errorf("EncodeInterleavedContext(%+v) = %v, want a validation error", tc.cfg, err)
			}
			if n := len(buf.Bytes()); n != 0 {
				t.Errorf("EncodeInterleaved wrote %d bytes before failing, want 0", n)
			}
		})
	}
}

// TestEncodeInterleavedContextCancel cancels at every check of an encode in turn,
// until it completes. A context that is already done must leave w empty, and a later
// cancel only the frames encoded so far. A nil context is an error.
func TestEncodeInterleavedContextCancel(t *testing.T) {
	const frames = 10
	cfg := Config{SampleRate: 48000, Channels: 1, BitDepth: 16, CompressionLevel: 5}
	pcm := genS16(frames*4096, 1)
	var full, none testutil.WriteSeeker
	if err := EncodeInterleaved(&full, cfg, pcm); err != nil {
		t.Fatalf("EncodeInterleaved: %v", err)
	}
	start, end := testutil.MDATPayload(t, full.Bytes())
	want := full.Bytes()[start:end]

	expired, cancel := context.WithDeadlineCause(t.Context(), time.Unix(0, 0), errors.New("cause"))
	defer cancel()
	if err := EncodeInterleavedContext(expired, &none, cfg, pcm); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("expired context: err = %v, want context.DeadlineExceeded", err)
	}
	var nilCtx context.Context
	if err := EncodeInterleavedContext(nilCtx, &none, cfg, pcm); err == nil {
		t.Error("nil context: no error")
	}
	if n := len(none.Bytes()); n != 0 {
		t.Errorf("context nil or expired: wrote %d bytes, want 0", n)
	}

	for checks := 1; checks < 3*frames; checks++ {
		var ws testutil.WriteSeeker
		ctx := &testutil.CancelAfter{Checks: checks, Reason: context.DeadlineExceeded}
		err := EncodeInterleavedContext(ctx, &ws, cfg, pcm)
		if err == nil {
			if checks <= frames {
				t.Errorf("completed with %d checks, want more than its %d frames", checks, frames)
			}
			if !bytes.Equal(ws.Bytes(), full.Bytes()) {
				t.Error("output differs from EncodeInterleaved")
			}
			return
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("canceled after %d checks: err = %v, want context.DeadlineExceeded", checks, err)
		}
		// Stopping may take a second look at the context, but not one per frame left.
		if ctx.Checks < -2 {
			t.Errorf("canceled after %d checks: checked %d times more", checks, -ctx.Checks)
		}
		got := ws.Bytes()
		got = got[min(start, len(got)):] // a cancel ahead of the header leaves nothing
		if len(got) >= len(want) || !bytes.HasPrefix(want, got) {
			t.Errorf("canceled after %d checks: %d bytes of frames on w, want a part of the full encode's %d", checks, len(got), len(want))
		}
	}
	t.Error("the encode never completed")
}
