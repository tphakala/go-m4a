// SPDX-License-Identifier: MIT

package opusm4a

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	m4a "github.com/tphakala/go-m4a"
	"github.com/tphakala/go-m4a/internal/testutil"
)

// genSine builds interleaved little-endian 16-bit PCM of a 440 Hz sine at 48 kHz.
func genSine(samplesPerCh, channels int) []byte {
	return genSineAt(samplesPerCh, channels, 48000)
}

func rms(pcm []byte) float64 {
	n := len(pcm) / 2
	if n == 0 {
		return 0
	}
	var sum float64
	for i := range n {
		v := float64(int16(binary.LittleEndian.Uint16(pcm[2*i:])))
		sum += v * v
	}
	return math.Sqrt(sum / float64(n))
}

func TestOpusRoundTrip(t *testing.T) {
	for _, channels := range []int{1, 2} {
		t.Run(fmt.Sprintf("ch%d", channels), func(t *testing.T) {
			const samplesPerCh = 24000 // 0.5 s at 48 kHz
			pcm := genSine(samplesPerCh, channels)

			var buf testutil.WriteSeeker
			cfg := Config{SampleRate: 48000, Channels: channels, Bitrate: 96000}
			if err := EncodeInterleaved(&buf, cfg, pcm); err != nil {
				t.Fatalf("EncodeInterleaved: %v", err)
			}

			got, info, err := DecodeInterleaved(bytes.NewReader(buf.Bytes()))
			if err != nil {
				t.Fatalf("DecodeInterleaved: %v", err)
			}
			if info.Codec != m4a.CodecOpus {
				t.Errorf("Codec = %v, want Opus", info.Codec)
			}
			if info.SampleRate != 48000 || info.Channels != channels {
				t.Errorf("format = %d Hz / %d ch, want 48000/%d", info.SampleRate, info.Channels, channels)
			}
			if info.EncoderDelay != 312 {
				t.Errorf("EncoderDelay = %d, want 312", info.EncoderDelay)
			}
			// The encoder emits ceil((content + pre-skip) / 960) full 20 ms packets:
			// enough to flush every content sample past the pre-skip delay.
			wantFrames := (samplesPerCh + int(info.EncoderDelay) + frameSamplesPerChannel - 1) / frameSamplesPerChannel
			if info.FrameCount != wantFrames {
				t.Errorf("FrameCount = %d, want %d", info.FrameCount, wantFrames)
			}

			// Opus is lossy, so trim the pre-skip priming and compare signal energy
			// rather than bytes. The decode has EncoderDelay leading priming samples
			// per channel; drop them, then keep the original content length.
			skip := int(info.EncoderDelay) * channels * 2
			if skip > len(got) {
				t.Fatalf("decoded %d bytes, fewer than the %d-byte pre-skip", len(got), skip)
			}
			content := got[skip:]
			wantBytes := samplesPerCh * channels * 2
			if len(content) < wantBytes {
				t.Fatalf("decoded content %d bytes, want at least %d", len(content), wantBytes)
			}
			content = content[:wantBytes]

			inRMS, outRMS := rms(pcm), rms(content)
			if outRMS < 0.5*inRMS || outRMS > 1.5*inRMS {
				t.Errorf("decoded RMS %.0f not within 50%% of input RMS %.0f (lossy but energy-preserving)", outRMS, inRMS)
			}
			t.Logf("ch=%d: input RMS %.0f, decoded RMS %.0f, %d frames", channels, inRMS, outRMS, info.FrameCount)
		})
	}
}

// genSineAt is genSine at an explicit source rate, so the tone stays a real 440 Hz
// sine at input rates other than 48 kHz.
func genSineAt(samplesPerCh, channels, rate int) []byte {
	out := make([]byte, 0, samplesPerCh*channels*2)
	for i := range samplesPerCh {
		v := int16(math.Round(18000 * math.Sin(2*math.Pi*440*float64(i)/float64(rate))))
		for range channels {
			out = binary.LittleEndian.AppendUint16(out, uint16(v))
		}
	}
	return out
}

// TestOpusRoundTripInputRates covers Opus source rates other than 48 kHz (issue
// #3). The container timescale stays 48 kHz, the edit list keeps its 312-sample
// pre-skip, the dOps InputSampleRate records the true source rate, and MediaLength
// (the presented duration) is scaled into the 48 kHz domain. Decode always runs at
// 48 kHz, so parity is checked on signal energy rather than byte length.
func TestOpusRoundTripInputRates(t *testing.T) {
	for _, rate := range []int{8000, 12000, 16000, 24000, 48000} {
		t.Run(fmt.Sprintf("%dHz", rate), func(t *testing.T) {
			const channels = 1
			samplesPerCh := rate / 2 // 0.5 s at the source rate
			pcm := genSineAt(samplesPerCh, channels, rate)

			var buf testutil.WriteSeeker
			if err := EncodeInterleaved(&buf, Config{SampleRate: rate, Channels: channels, Bitrate: 96000}, pcm); err != nil {
				t.Fatalf("EncodeInterleaved: %v", err)
			}
			got, info, err := DecodeInterleaved(bytes.NewReader(buf.Bytes()))
			if err != nil {
				t.Fatalf("DecodeInterleaved: %v", err)
			}
			// The container timescale is fixed at 48 kHz regardless of input rate.
			if info.SampleRate != 48000 {
				t.Errorf("SampleRate = %d, want 48000 (the Opus container rate)", info.SampleRate)
			}
			if info.EncoderDelay != 312 {
				t.Errorf("EncoderDelay = %d, want 312", info.EncoderDelay)
			}
			// dOps InputSampleRate carries the true source rate (bytes 4..8 of the body).
			if len(info.CodecConfig) < 8 {
				t.Fatalf("dOps body is %d bytes, too short to hold InputSampleRate", len(info.CodecConfig))
			}
			if isr := binary.BigEndian.Uint32(info.CodecConfig[4:8]); isr != uint32(rate) {
				t.Errorf("dOps InputSampleRate = %d, want the source rate %d", isr, rate)
			}
			// The presented duration is the source length. In the 48 kHz timescale that
			// is samplesPerCh*48000/rate ticks; samplesPerCh is rate/2, so it is 24000
			// ticks (0.5 s) at every accepted rate.
			if info.PresentedSamples != 24000 {
				t.Errorf("PresentedSamples = %d, want 24000 (source length presented)", info.PresentedSamples)
			}

			// Energy parity: trim the 48 kHz pre-skip, then compare RMS. A tone's
			// amplitude is rate-independent, so the source-rate input and the 48 kHz
			// decode carry the same energy even though their lengths differ.
			skip := int(info.EncoderDelay) * channels * 2
			if skip > len(got) {
				t.Fatalf("decoded %d bytes, fewer than the %d-byte pre-skip", len(got), skip)
			}
			content := got[skip:]
			inRMS, outRMS := rms(pcm), rms(content)
			if outRMS < 0.5*inRMS || outRMS > 1.5*inRMS {
				t.Errorf("decoded RMS %.0f not within 50%% of input RMS %.0f", outRMS, inRMS)
			}
			t.Logf("%dHz ch=%d: input RMS %.0f, decoded RMS %.0f, %d frames, dur %v", rate, channels, inRMS, outRMS, info.FrameCount, info.Duration)
		})
	}
}

// TestOpusEncodeErrors pins the input rejections that must fail before anything is
// written: a rate outside the five Opus source rates (rather than silently
// mis-framed), and empty PCM (which used to write one packet presenting 648 samples
// of silence).
func TestOpusEncodeErrors(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
		pcm  []byte
	}{
		{"unsupported input rate", Config{SampleRate: 44100, Channels: 1}, genSineAt(4410, 1, 44100)},
		// A non-nil empty slice, so a nil-only check would not pass.
		{"empty pcm", Config{SampleRate: 48000, Channels: 1}, []byte{}},
		{"bitrate go-opus rejects", Config{SampleRate: 48000, Channels: 1, Bitrate: -1}, genSine(960, 1)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf testutil.WriteSeeker
			err := EncodeInterleavedContext(&testutil.CancelAfter{}, &buf, tc.cfg, tc.pcm)
			if err == nil || errors.Is(err, context.Canceled) {
				t.Fatalf("EncodeInterleavedContext(%+v) = %v, want a rejection", tc.cfg, err)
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
	const frames = 11 // the input and one that flushes the encoder
	cfg := Config{SampleRate: 48000, Channels: 1, Bitrate: 64000}
	pcm := genSine((frames-1)*frameSamplesPerChannel, 1)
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
		got := ws.Bytes()
		got = got[min(start, len(got)):] // a cancel ahead of the header leaves nothing
		if len(got) >= len(want) || !bytes.HasPrefix(want, got) {
			t.Errorf("canceled after %d checks: %d bytes of frames on w, want a part of the full encode's %d", checks, len(got), len(want))
		}
	}
	t.Error("the encode never completed")
}
