// SPDX-License-Identifier: MIT

package aacm4a

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	aacpcm "github.com/tphakala/go-aac/pcm"

	"github.com/tphakala/go-m4a/internal/testutil"

	m4a "github.com/tphakala/go-m4a"
)

// TestEncodeInterleavedErrors covers the three input-rejection paths of
// EncodeInterleaved: a PCM buffer that is not a whole number of interleaved
// samples, an empty PCM buffer, and a sample rate with no AAC AudioSpecificConfig.
// Each must return an error and write nothing rather than write a malformed file
// or panic. The context is already canceled, which must not hide the bad input.
func TestEncodeInterleavedErrors(t *testing.T) {
	tests := []struct {
		name string
		cfg  aacpcm.Config
		pcm  []byte
	}{
		{
			// stride is 2 bytes (mono S16); a 5-byte buffer is one and a half
			// samples, so the whole-sample check must reject it.
			name: "odd length pcm",
			cfg:  aacpcm.Config{SampleRate: 48000, BitDepth: 16, Channels: 1},
			pcm:  []byte{0, 1, 2, 3, 4},
		},
		{
			// Empty input used to produce a file of one priming frame that presents
			// nothing. A non-nil empty slice, so a nil-only check would not pass.
			name: "empty pcm",
			cfg:  aacpcm.Config{SampleRate: 48000, BitDepth: 16, Channels: 1},
			pcm:  []byte{},
		},
		{
			// 12345 Hz is not an AAC rate, so encoding must fail before any bytes
			// are written.
			name: "unsupported sample rate",
			cfg:  aacpcm.Config{SampleRate: 12345, BitDepth: 16, Channels: 1},
			pcm:  make([]byte, 64),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var ws testutil.WriteSeeker
			err := func() (err error) {
				defer func() {
					if p := recover(); p != nil {
						t.Fatalf("panic in EncodeInterleaved: %v", p)
					}
				}()
				return EncodeInterleavedContext(&testutil.CancelAfter{}, &ws, tc.cfg, tc.pcm)
			}()
			if err == nil || errors.Is(err, context.Canceled) {
				t.Fatalf("EncodeInterleavedContext = %v, want an input error", err)
			}
			if n := len(ws.Bytes()); n != 0 {
				t.Errorf("EncodeInterleaved wrote %d bytes before failing, want 0", n)
			}
		})
	}
}

// TestEncodeInterleavedContextCancel cancels at every check of an encode in turn,
// until it completes. A canceled encode must not write to w. A nil context is an error.
func TestEncodeInterleavedContextCancel(t *testing.T) {
	const frames = 10
	cfg := aacpcm.Config{SampleRate: 48000, BitDepth: 16, Channels: 1}
	pcm := chirpS16(frames*1024, 1, 48000)

	var none testutil.WriteSeeker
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

	for checks := range 3 * frames {
		var ws testutil.WriteSeeker
		err := EncodeInterleavedContext(&testutil.CancelAfter{Checks: checks}, &ws, cfg, pcm)
		if err == nil {
			if checks <= frames {
				t.Errorf("completed with %d checks, want more than its %d frames", checks, frames)
			}
			return
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled after %d checks: err = %v, want context.Canceled", checks, err)
		}
		if n := len(ws.Bytes()); n != 0 {
			t.Errorf("canceled after %d checks: wrote %d bytes, want 0", checks, n)
		}
	}
	t.Error("the encode never completed")
}

// TestNewDecoderGarbage confirms NewDecoder over a stream that is not an MP4/M4A
// container returns an error (from the underlying reader) rather than panicking.
func TestNewDecoderGarbage(t *testing.T) {
	garbage := bytes.NewReader([]byte("this is definitely not an mp4 container"))

	dec, _, err := func() (*aacpcm.Decoder, m4a.Info, error) {
		defer func() {
			if p := recover(); p != nil {
				t.Fatalf("panic in NewDecoder on garbage input: %v", p)
			}
		}()
		return NewDecoder(garbage)
	}()
	if err == nil {
		t.Fatal("NewDecoder over garbage succeeded, want an error")
	}
	if dec != nil {
		t.Errorf("NewDecoder returned a non-nil decoder alongside the error")
	}
}
