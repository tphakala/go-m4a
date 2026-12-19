// SPDX-License-Identifier: MIT

package opusm4a

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/tphakala/go-opus/opus"

	m4a "github.com/tphakala/go-m4a"
	"github.com/tphakala/go-m4a/internal/testutil"
)

// toneAmplitude returns the amplitude of the freq component of x, which is sampled
// at opusRate.
func toneAmplitude(x []float64, freq float64) float64 {
	var re, im float64
	for n, v := range x {
		s, c := math.Sincos(2 * math.Pi * freq * float64(n) / opusRate)
		re += v * c
		im += v * s
	}
	return 2 * math.Hypot(re, im) / float64(len(x))
}

// checkTones checks that channel i of the presented audio carries the tone want[i]
// at amp, and none of the other channels' tones. A want of 0 is a silent channel.
func checkTones(t *testing.T, pcm []byte, info *m4a.Info, want []float64, amp float64) {
	t.Helper()
	if info.Channels != len(want) {
		t.Fatalf("Channels = %d, want %d", info.Channels, len(want))
	}
	for ch, own := range want {
		x := testutil.ChannelS16(pcm, info.Channels, ch)[info.EncoderDelay:][:info.PresentedSamples]
		for _, freq := range want {
			got := toneAmplitude(x, freq)
			switch {
			case freq != own || own == 0:
				if got > 0.02*amp {
					t.Errorf("channel %d carries %v Hz at %.0f, want only %v Hz", ch, freq, got, own)
				}
			case got < 0.9*amp || got > 1.1*amp:
				t.Errorf("channel %d: %v Hz at %.0f, want about %.0f", ch, freq, got, amp)
			}
		}
	}
}

// TestDecodeSurroundChannelOrder decodes a 5.1 file ffmpeg wrote from a different
// tone per channel (FL 300, FR 500, FC 700, LFE 60, RL 1100, RR 1300 Hz). Its
// mapping family is 1, so the output is in Vorbis order: FL FC FR RL RR LFE.
func TestDecodeSurroundChannelOrder(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "testdata", "interop", "opus_surround51_48k.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	pcm, info, err := DecodeInterleaved(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("DecodeInterleaved: %v", err)
	}
	// The source amplitude is 0.125 of full scale.
	checkTones(t, pcm, &info, []float64{300, 700, 500, 1100, 1300, 60}, 4096)
}

// TestDecodeFollowsMappingTable decodes packets of two mono streams (300 and
// 500 Hz) through two mapping tables. The channel count alone does not tell the
// first file from a plain stereo one, whose packets hold a single coupled stream,
// and the second has more channels than its sample entry states (2, see
// buildOpusFile).
func TestDecodeFollowsMappingTable(t *testing.T) {
	const (
		frames    = 15
		amplitude = 8000
	)
	enc, err := opus.NewMultistreamEncoder(opus.MultistreamEncoderConfig{
		SampleRate: opusRate,
		Channels:   2,
		Streams:    2,
		Mapping:    []byte{0, 1},
		Bitrate:    128000,
	})
	if err != nil {
		t.Fatalf("NewMultistreamEncoder: %v", err)
	}
	packets := make([][]byte, frames)
	frame := make([]int16, frameSamplesPerChannel*2)
	for f := range packets {
		for i := range frameSamplesPerChannel {
			at := 2 * math.Pi * float64(f*frameSamplesPerChannel+i) / opusRate
			frame[2*i] = int16(amplitude * math.Sin(300*at))
			frame[2*i+1] = int16(amplitude * math.Sin(500*at))
		}
		buf := make([]byte, 4000)
		n, err := enc.Encode(frame, buf)
		if err != nil {
			t.Fatalf("Encode: %v", err)
		}
		packets[f] = buf[:n]
	}

	for _, tc := range []struct {
		name string
		dops []byte
		want []float64
	}{
		{"two mono streams as two channels", dopsBody(2, 255, 2, 0, 0, 1), []float64{300, 500}},
		{"swapped, with a muted third channel", dopsBody(3, 255, 2, 0, 1, 0, 255), []float64{500, 300, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := buildOpusFile(t, tc.dops, frameSamplesPerChannel, packets)
			pcm, info, err := DecodeInterleaved(bytes.NewReader(file))
			if err != nil {
				t.Fatalf("DecodeInterleaved: %v", err)
			}
			checkTones(t, pcm, &info, tc.want, amplitude)
		})
	}
}

// TestDecodeSurroundLayouts decodes every channel layout RFC 7845 section 5.1.1.2
// defines for mapping family 1, from packets of the longest duration. The last one
// decodes exactly maxOpusChannels channels.
func TestDecodeSurroundLayouts(t *testing.T) {
	for i, table := range [][]byte{
		{1, 0, 0},
		{1, 1, 0, 1},
		{2, 1, 0, 2, 1},
		{2, 2, 0, 1, 2, 3},
		{3, 2, 0, 4, 1, 2, 3},
		{4, 2, 0, 4, 1, 2, 3, 5},
		{4, 3, 0, 4, 1, 2, 3, 5, 6},
		{5, 3, 0, 6, 1, 2, 3, 4, 5, 7},
	} {
		channels := i + 1
		t.Run(fmt.Sprintf("%d channels", channels), func(t *testing.T) {
			// Each stream's packet is a TOC byte for two zero-length 60 ms frames. All
			// but the last stream's are self-delimited, which adds a length byte of 0.
			packet := bytes.Repeat([]byte{0x19, 0}, int(table[0]))
			packet = packet[:len(packet)-1]
			file := buildOpusFile(t, dopsBody(byte(channels), 1, table...), maxSamplesPerChannel, [][]byte{packet})
			pcm, _, err := DecodeInterleaved(bytes.NewReader(file))
			if err != nil {
				t.Fatalf("DecodeInterleaved: %v", err)
			}
			if want := 5760 * channels * 2; len(pcm) != want {
				t.Errorf("decoded %d bytes, want %d", len(pcm), want)
			}
		})
	}
}

// TestDecodeChannelLayoutVerdicts pins which sentinel a channel layout that does not
// decode returns. NewReader opens every one of them: the layout
// matters to a decoder, not to demuxing.
func TestDecodeChannelLayoutVerdicts(t *testing.T) {
	// One mono packet of two zero-length 60 ms frames: 120 ms from two bytes.
	packets := [][]byte{{0x1B, 0x02}}
	for _, tc := range []struct {
		name string
		dops []byte
		more []uint16 // channel counts of further stsd boxes, see buildOpusFile
		want error
	}{
		{name: "family 0, 3 channels", dops: dopsBody(3, 0), want: m4a.ErrUnsupported},
		{name: "family 255, 9 channels and no table", dops: dopsBody(9, 255), want: m4a.ErrUnsupported},
		{name: "family 2", dops: dopsBody(1, 2, 1, 0, 0), want: m4a.ErrUnsupported},
		{name: "family 3", dops: dopsBody(1, 3, 1, 0, 0), want: m4a.ErrUnsupported},
		{name: "family 254", dops: dopsBody(1, 254, 1, 0, 0), want: m4a.ErrUnsupported},
		{name: "8 channels of 9 decoded", dops: dopsBody(8, 1, 5, 4, 0, 1, 2, 3, 4, 5, 6, 7), want: m4a.ErrUnsupported},
		{name: "1 channel of 255 decoded", dops: dopsBody(1, 255, 255, 0, 0), want: m4a.ErrUnsupported},
		{name: "more decoded channels than a table can index", dops: dopsBody(1, 255, 128, 128, 0), want: m4a.ErrUnsupported},

		{name: "no streams", dops: dopsBody(1, 1, 0, 0, 255), want: m4a.ErrCorrupt},
		{name: "more coupled streams than streams", dops: dopsBody(2, 1, 1, 2, 0, 1), want: m4a.ErrCorrupt},
		{name: "entry one past the decoded channels", dops: dopsBody(2, 1, 1, 1, 0, 2), want: m4a.ErrCorrupt},
		{name: "table one entry short", dops: dopsBody(2, 1, 1, 1, 0), want: m4a.ErrCorrupt},
		{name: "dOps declares no channels", dops: dopsBody(0, 1, 1, 1, 0, 1), want: m4a.ErrCorrupt},
		{name: "a second stsd overrides the channel count", dops: dopsBody(2, 255, 1, 0, 0, 0), more: []uint16{4}, want: m4a.ErrCorrupt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := buildOpusFile(t, tc.dops, maxSamplesPerChannel, packets, tc.more...)
			if _, err := m4a.NewReader(bytes.NewReader(file)); err != nil {
				t.Fatalf("NewReader: %v", err)
			}
			if _, _, err := DecodeInterleaved(bytes.NewReader(file)); !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
		})
	}
}
