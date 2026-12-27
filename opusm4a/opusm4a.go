// SPDX-License-Identifier: MIT

// Package opusm4a is an optional convenience bridge that couples go-opus's Opus
// codec to the go-m4a container. EncodeInterleaved takes interleaved 16-bit PCM
// straight to a gapless Opus .mp4; DecodeInterleaved opens one and returns the
// decoded PCM, bounded at m4a.DefaultMaxDecodedBytes, and DecodeStream decodes a
// file of any length a packet at a time without accumulating it, which is the
// shape to reach for with input the caller did not produce. It is a thin seam
// over the two libraries: the core m4a package stays stdlib-only, and only this
// subpackage imports go-opus, so a consumer that merely muxes or demuxes never
// pulls the codec.
//
// Encoding is mono or stereo. Decoding follows the channel mapping family in the
// file's dOps box: family 0 (mono and stereo), and families 1 (surround) and 255
// (discrete channels) up to 8 channels. See DecodeInterleaved for the channel order.
// The output gain in the dOps box is not applied, so a file with a nonzero gain
// decodes at the wrong level.
package opusm4a

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/tphakala/go-opus/opus"

	m4a "github.com/tphakala/go-m4a"
	"github.com/tphakala/go-m4a/internal/box"
	"github.com/tphakala/go-m4a/internal/reservation"
)

// opusRate is the sample rate the Opus-in-ISOBMFF encapsulation fixes for the
// container timescale, and the rate this bridge encodes and decodes at.
const opusRate = 48000

// frameSamplesPerChannel is a 20 ms frame at 48 kHz, the per-packet estimate
// pcmReservation assumes on decode. A decode always runs at 48 kHz (go-opus
// decodes any Opus stream to that rate), so this stays fixed at the 48 kHz frame
// even though EncodeInterleaved now frames the encoder input at the source rate
// (cfg.SampleRate/50) for a non-48 kHz input. A foreign file may use any Opus
// frame size from 2.5 to 120 ms, so on the decode side this is a guess rather
// than a fact.
const frameSamplesPerChannel = opusRate / 50 // 960

// maxSamplesPerChannel is the most one packet can decode to: RFC 6716 section
// 3.2.5 requires that "the audio duration contained within a packet MUST NOT
// exceed 120 ms" (rule [R5], restated in section 3.4), which is 5760 samples at
// 48 kHz. It sizes the decoder's output buffer, so it is a correctness bound
// rather than a hint.
const maxSamplesPerChannel = 120 * opusRate / 1000 // 5760

// maxOpusChannels is the most channels this bridge decodes, counted twice: the
// output channels, and the channels the file's streams decode to (the stream count
// plus the coupled count). RFC 7845 section 5.1.1.2 defines mapping family 1 for 1 to
// 8 channels, and the layouts libopus writes for it decode as many channels as they
// output.
//
// Family 255 allows up to 255 of each, and both need the cap. A mapping table can
// route one stream to every output, so a two-byte packet would expand to 120 ms of
// 255 channels. It can also leave streams unused: the decoder runs every stream of a
// packet regardless, and m4a.DefaultMaxDecodedBytes counts only the output PCM, so
// the work spent on unused streams would have no bound.
//
// newPacketDecoder rejects more before it builds a decoder, so pcmReservation's clamp
// to this value is defence in depth rather than a reachable path.
const maxOpusChannels = 8

// The channel mapping families (RFC 7845 section 5.1.1) this bridge decodes.
const (
	familyMonoStereo = 0   // one stream, mono or stereo, with no mapping table
	familySurround   = 1   // Vorbis channel order
	familyDiscrete   = 255 // channels with no defined speaker positions
)

// The reservation ceiling (reservation.MaxPCMReservation) and the trim policy
// (reservation.ShouldTrim, reservation.MaxRetainedSlack) live in internal/
// reservation, shared with flacm4a; that package documents the general rule. The
// reservation here is derived from a file's own description, so it needs a bound
// that does not scale with what the file claims.

// Config configures Opus encoding. SampleRate is the input rate in Hz and must be
// one of the Opus source rates 8000, 12000, 16000, 24000 or 48000; the container
// timescale is fixed at 48000 regardless, and the source rate is recorded in the
// dOps InputSampleRate field. Channels is 1 or 2; Bitrate is the target bits per
// second (0 selects the go-opus automatic rate).
type Config struct {
	SampleRate int
	Channels   int
	Bitrate    int
}

// EncodeInterleaved encodes interleaved little-endian 16-bit PCM as a gapless Opus
// .mp4 to w. It splits the input into 20 ms frames (padding the final frame with
// silence), encodes each to one Opus packet, and writes an edit list that trims
// the encoder pre-skip and the trailing padding so a compliant player presents
// exactly the original audio. Empty pcm returns an error and nothing is written to w.
// Use EncodeInterleavedContext to be able to cancel.
func EncodeInterleaved(w io.WriteSeeker, cfg Config, pcm []byte) error {
	return EncodeInterleavedContext(context.Background(), w, cfg, pcm)
}

// EncodeInterleavedContext is EncodeInterleaved with cancellation. It checks ctx
// before writing anything and before each 20 ms frame, and on cancellation returns
// an error wrapping ctx.Err(). A call whose ctx is already done writes nothing to w.
// A later cancel leaves a partial, unfinalized file on w, which the caller should
// discard. A cancel after the last check is not reported: the file is then complete
// and the call returns nil.
//
// A nil ctx is an error. A bad cfg or pcm is reported even if ctx is done.
func EncodeInterleavedContext(ctx context.Context, w io.WriteSeeker, cfg Config, pcm []byte) error {
	// Opus accepts these five input rates; go-opus rejects anything else. The
	// container timescale stays 48 kHz regardless (set below), so the input rate
	// affects only the encoder framing and the dOps InputSampleRate field.
	switch cfg.SampleRate {
	case 8000, 12000, 16000, 24000, 48000:
	default:
		return fmt.Errorf("go-m4a/opusm4a: SampleRate %d unsupported, want one of 8000, 12000, 16000, 24000, 48000", cfg.SampleRate)
	}
	if cfg.Channels < 1 || cfg.Channels > 2 {
		return fmt.Errorf("go-m4a/opusm4a: channels %d out of range, want 1 or 2", cfg.Channels)
	}
	stride := 2 * cfg.Channels // bytes per interleaved sample (S16)
	if len(pcm)%stride != 0 {
		return fmt.Errorf("go-m4a/opusm4a: PCM length %d is not a whole number of %d-byte interleaved samples", len(pcm), stride)
	}
	if len(pcm) == 0 {
		return errors.New("go-m4a/opusm4a: empty PCM")
	}
	samplesPerChannel := len(pcm) / stride

	enc, err := opus.NewEncoder(opus.EncoderConfig{
		SampleRate: cfg.SampleRate,
		Channels:   cfg.Channels,
		Bitrate:    cfg.Bitrate,
	})
	if err != nil {
		return fmt.Errorf("go-m4a/opusm4a: new encoder: %w", err)
	}
	preSkip := enc.PreSkip()

	if ctx == nil {
		return errors.New("go-m4a/opusm4a: nil context")
	}
	// NewWriter writes the file header, so a ctx that is already done has to stop here.
	if err := ctx.Err(); err != nil {
		return encodeCanceled(err)
	}
	wr, err := m4a.NewWriter(w, m4a.WriterConfig{
		Codec:       m4a.CodecOpus,
		SampleRate:  opusRate, // the container timescale is fixed at 48 kHz
		Channels:    cfg.Channels,
		OpusPreSkip: preSkip, // 48 kHz-domain pre-skip (312), for the dOps box and edit list
		// Record the true source rate in dOps InputSampleRate (informational; Opus
		// still decodes at 48 kHz).
		OpusInputSampleRate: cfg.SampleRate,
		// MediaLength is the presented length in the 48 kHz media timescale, so scale
		// the source-rate sample count up. 48000 is an exact multiple of every accepted
		// input rate, so the division is exact; grouping it as (48000 / sourceRate)
		// makes that truncation-free by construction.
		MediaLength: int64(samplesPerChannel) * (opusRate / int64(cfg.SampleRate)),
	})
	if err != nil {
		return err
	}

	// The encoder has an algorithmic delay, so the last content samples only emerge
	// after that many more input samples are pushed in. That delay is Lookahead in
	// SOURCE samples (PreSkip is the same delay expressed in the 48 kHz domain, 312),
	// so flush samplesPerChannel+Lookahead source samples (zero-padding past the
	// input) to push every content sample out; the edit list trims the leading
	// pre-skip and the trailing padding.
	total := samplesPerChannel + enc.Lookahead()
	// Frame the encoder input at the source rate: a 20 ms frame is sourceRate/50
	// samples per channel (960 at 48 kHz, 480 at 24 kHz, and so on), each a legal
	// Opus frame duration. The container packet durations stay 48 kHz-domain because
	// opus.PacketDuration reports them there.
	frameSamples := cfg.SampleRate / 50
	frameLen := frameSamples * cfg.Channels // int16 values per frame
	frame := make([]int16, frameLen)
	pkt := make([]byte, 1276) // holds any single VBR Opus packet
	for off := 0; off < total; off += frameSamples {
		if err := ctx.Err(); err != nil {
			return encodeCanceled(err)
		}
		// Fill this frame's interleaved samples into the reused int16 buffer. A full
		// 20 ms frame (the common case) overwrites the whole buffer, so only a short
		// final frame and the trailing flush frames need the tail zeroed for padding.
		remaining := max(samplesPerChannel-off, 0)
		n := min(frameSamples, remaining) * cfg.Channels
		base := off * stride
		for i := range n {
			frame[i] = int16(binary.LittleEndian.Uint16(pcm[base+2*i:]))
		}
		for i := n; i < len(frame); i++ {
			frame[i] = 0
		}
		m, err := enc.Encode(frame, pkt)
		if err != nil {
			return fmt.Errorf("go-m4a/opusm4a: encode frame at sample %d: %w", off, err)
		}
		dur, err := opus.PacketDuration(pkt[:m])
		if err != nil {
			return fmt.Errorf("go-m4a/opusm4a: packet duration: %w", err)
		}
		if err := wr.WriteFrameDuration(pkt[:m], uint32(dur)); err != nil {
			return err
		}
	}
	return wr.Close()
}

// encodeCanceled wraps a context error with the package prefix.
func encodeCanceled(err error) error {
	return fmt.Errorf("go-m4a/opusm4a: encode canceled: %w", err)
}

// DecodeInterleaved opens an Opus .mp4 and decodes it to interleaved little-endian
// 16-bit PCM at 48 kHz, returning the PCM together with the container Info. The
// returned PCM includes the leading pre-skip priming and the trailing final-frame
// padding: for sample-accurate output, skip Info.EncoderDelay leading samples per
// channel, then keep Info.PresentedSamples per channel and discard the rest. The
// recipe does not hold for a file whose edit list m4a.Reader.SeekTime rejects with
// m4a.ErrUnsupported (several non-empty edits, for one), or one that declares no
// media timescale or length, see m4a.Info.
//
// The PCM has Info.Channels interleaved channels, up to 8, in the order the file's
// channel mapping table gives. For mapping family 1 that is Vorbis order (RFC 7845
// section 5.1.1.2), which at 3 channels and at 5 or more is not the WAV order
// flacm4a returns:
//
//	1  mono
//	2  L R
//	3  L C R
//	4  FL FR RL RR
//	5  FL FC FR RL RR
//	6  FL FC FR RL RR LFE
//	7  FL FC FR SL SR RC LFE
//	8  FL FC FR SL SR RL RR LFE
//
// Family 255 gives its channels no speaker meaning. The family is byte 10 of
// Info.CodecConfig.
//
// A file with another mapping family (2 and 3 are ambisonics), with more channels, or
// with streams that decode to more than 8 channels in total, unused ones included,
// returns an error wrapping m4a.ErrUnsupported. One whose mapping table is truncated,
// or describes no valid layout within those limits, returns an error wrapping
// m4a.ErrCorrupt.
//
// The decode is bounded at m4a.DefaultMaxDecodedBytes: a stream that decodes to
// more stops with an error wrapping m4a.ErrDecodeLimit instead of growing the
// buffer to fit. That bound is what makes this safe to point at a file the caller
// did not produce, because a packet's decoded size is not proportional to its
// encoded size: a two-byte packet of zero-length DTX frames decodes to the 120 ms
// maximum. Use DecodeInterleavedLimit to choose the ceiling, or DecodeStream to
// decode a stream of any length without accumulating it.
func DecodeInterleaved(r io.ReadSeeker) ([]byte, m4a.Info, error) {
	return DecodeInterleavedLimit(r, int(defaultMaxDecodedBytes.Load()))
}

// defaultMaxDecodedBytes is the ceiling DecodeInterleaved delegates with, held
// as a tunable atomic so a test can lower it without a decode past the real
// default. See reservation.NewLimit for why it is a var, atomic, and built there.
var defaultMaxDecodedBytes = reservation.NewLimit(m4a.DefaultMaxDecodedBytes)

// DecodeInterleavedLimit is DecodeInterleaved with an explicit ceiling on the
// decoded size, returning an error wrapping m4a.ErrDecodeLimit as soon as the
// audio decodes past it. A maxBytes of zero or less means no limit, which
// restores the unbounded behaviour and is for input the caller produced or
// otherwise trusts.
//
// The buffer is sized up front from the packet count the container holds, on the
// assumption of the 20 ms packetization this bridge writes, bounded by a fixed
// reservation ceiling and by maxBytes. A file of longer packets is fully
// supported and simply grows past the estimate, up to maxBytes; a file of shorter
// ones decodes to less than was reserved, and the returned slice is then a
// right-sized copy rather than the whole reservation.
func DecodeInterleavedLimit(r io.ReadSeeker, maxBytes int) ([]byte, m4a.Info, error) {
	rd, dec, info, err := openStream(r)
	if err != nil {
		return nil, info, err
	}

	out := make([]byte, 0, pcmReservation(info.FrameCount, info.Channels, maxBytes))
	err = forEachPacket(rd, dec, info.Channels, func(pcm []byte) error {
		// Written as a subtraction so the test cannot overflow int on a 32-bit
		// build. len(out) never exceeds maxBytes, so the difference is non-negative,
		// and a packet that lands exactly on the limit is a fit rather than an excess.
		if maxBytes > 0 && len(pcm) > maxBytes-len(out) {
			return fmt.Errorf("go-m4a/opusm4a: decoded output exceeds the %d-byte limit: %w", maxBytes, m4a.ErrDecodeLimit)
		}
		out = append(out, pcm...)
		return nil
	})
	if err != nil {
		return nil, info, err
	}

	// An empty decode hands back nil rather than the non-nil zero-length slice the
	// pre-sized make produced, so a caller's pcm == nil check and a JSON marshal
	// both read the absent case as absent (null, not ""). This package's own writer
	// refuses to close a track with no frames, so it is only reachable from a
	// foreign or crafted file.
	if len(out) == 0 {
		return nil, info, nil
	}
	// Hand back a right-sized copy when the reservation ran well ahead of the audio
	// that actually decoded, which happens when a file's packets are shorter than
	// the 20 ms the reservation assumes. A returned slice pins its entire backing
	// array, so the caller would otherwise keep that reservation for as long as it
	// keeps the PCM.
	if reservation.ShouldTrim(len(out), cap(out)) {
		out = bytes.Clone(out)
	}
	return out, info, nil
}

// DecodeStream opens an Opus .mp4 and decodes it one packet at a time, handing
// each packet's interleaved little-endian 16-bit PCM to fn. It accumulates
// no audio: it holds a single packet, the decoder state and the sample tables of the
// m4a.Reader (a few bytes per packet), which is what makes it the shape to reach for
// with input the caller did not produce. The state depends on the file's streams, not
// on its length: about 0.1 MB for stereo, about 0.3 MB for 5.1, and about 0.5 MB for
// the most a file can ask for, 8 mono streams. The PCM has the same channel order,
// priming and padding DecodeInterleaved returns, so the same Info.EncoderDelay and
// Info.PresentedSamples trimming described there applies.
//
// fn gets only PCM, and m4a.Info is returned after the last call. A caller that needs
// the format before the first one, to refuse a layout it cannot write or to set up an
// output, opens r with m4a.NewReader first and reads Info; r can then be passed here as
// it is, without rewinding it.
//
// The slice handed to fn aliases a buffer reused across packets and is valid only
// until fn returns; fn copies whatever it needs to keep. An error from fn stops
// the decode and is returned as-is, so a caller can break out early on its own
// sentinel, or cancel the decode by returning ctx.Err(). A nil fn is rejected with
// an error rather than panicking partway through a file.
func DecodeStream(r io.ReadSeeker, fn func(pcm []byte) error) (m4a.Info, error) {
	if fn == nil {
		return m4a.Info{}, errors.New("go-m4a/opusm4a: DecodeStream: nil callback")
	}
	rd, dec, info, err := openStream(r)
	if err != nil {
		return info, err
	}
	return info, forEachPacket(rd, dec, info.Channels, fn)
}

// openStream opens r as an Opus .mp4 and builds the decoder for its channel
// layout. It is the shared prologue of the decode entry points.
func openStream(r io.ReadSeeker) (*m4a.Reader, packetDecoder, m4a.Info, error) {
	rd, err := m4a.NewReader(r)
	if err != nil {
		return nil, nil, m4a.Info{}, err
	}
	info := rd.Info()
	if info.Codec != m4a.CodecOpus {
		return nil, nil, info, fmt.Errorf("go-m4a/opusm4a: track codec is %v, not Opus: %w", info.Codec, m4a.ErrUnsupported)
	}
	dec, err := newPacketDecoder(info.CodecConfig, info.Channels)
	if err != nil {
		return nil, nil, info, err
	}
	return rd, dec, info, nil
}

// packetDecoder is what *opus.Decoder and *opus.MultistreamDecoder have in common:
// decode one packet into interleaved pcm and return the samples per channel.
type packetDecoder interface {
	Decode(pkt []byte, pcm []int16) (int, error)
}

// newPacketDecoder builds the decoder for a dOps body and the track's channel
// count. The mapping family picks the decoder, never the channel count: a
// two-channel file can hold two mono streams, whose packets the plain decoder does
// not reject but misreads as noise.
//
// channels is Info.Channels rather than the dOps count, because the caller's PCM
// stride is Info.Channels. The two agree except in a malformed file (a dOps count of
// 0, or a second stsd box that overrides the first one's count). A family with a
// mapping table then fails, because the decoder requires one entry per channel.
func newPacketDecoder(dopsBody []byte, channels int) (packetDecoder, error) {
	dops, err := box.ParseDops(dopsBody)
	if err != nil {
		// NewReader parsed the same bytes, so this is practically unreachable; it is
		// typed anyway, like every other error here.
		return nil, fmt.Errorf("go-m4a/opusm4a: %w: %w", err, m4a.ErrCorrupt)
	}
	switch dops.MappingFamily {
	case familyMonoStereo:
		if channels < 1 || channels > 2 {
			return nil, fmt.Errorf("go-m4a/opusm4a: unsupported channel count %d, want 1 or 2 for mapping family 0: %w", channels, m4a.ErrUnsupported)
		}
		dec, err := opus.NewDecoder(opusRate, channels)
		if err != nil {
			// Practically unreachable: the rate is constant and the channel count was
			// validated just above.
			return nil, fmt.Errorf("go-m4a/opusm4a: new decoder: %w: %w", err, m4a.ErrCorrupt)
		}
		return dec, nil
	case familySurround, familyDiscrete:
		if channels > maxOpusChannels {
			return nil, fmt.Errorf("go-m4a/opusm4a: unsupported channel count %d, want at most %d: %w", channels, maxOpusChannels, m4a.ErrUnsupported)
		}
		streams, coupled, mapping, err := dops.ChannelMapping()
		if err != nil {
			return nil, fmt.Errorf("go-m4a/opusm4a: %w: %w", err, m4a.ErrCorrupt)
		}
		if decoded := streams + coupled; decoded > maxOpusChannels {
			return nil, fmt.Errorf("go-m4a/opusm4a: unsupported layout of %d decoded channels, want at most %d: %w", decoded, maxOpusChannels, m4a.ErrUnsupported)
		}
		// NewMultistreamDecoder validates the counts, the mapping length and every
		// entry before it allocates, and all of those come from the file.
		dec, err := opus.NewMultistreamDecoder(opusRate, channels, streams, coupled, mapping)
		if err != nil {
			return nil, fmt.Errorf("go-m4a/opusm4a: new multistream decoder: %w: %w", err, m4a.ErrCorrupt)
		}
		return dec, nil
	default:
		return nil, fmt.Errorf("go-m4a/opusm4a: unsupported channel mapping family %d: %w", dops.MappingFamily, m4a.ErrUnsupported)
	}
}

// forEachPacket decodes every remaining access unit and hands the PCM to fn.
//
// Three buffers are reused for the whole stream: the access unit, the decoder's
// int16 output, and the little-endian bytes fn sees. The access-unit buffer grows
// only when a packet needs more room, which ReadFrameInto reports without
// consuming the packet, so the retry reads the same one; that is an allocation
// per new largest packet, a handful over a whole stream, rather than the one per
// packet ReadFrame costs. The byte buffer replaces the two-bytes-at-a-time append
// this loop used to grow from nil.
func forEachPacket(rd *m4a.Reader, dec packetDecoder, channels int, fn func(pcm []byte) error) error {
	var au []byte
	samples := make([]int16, maxSamplesPerChannel*channels)
	pcm := make([]byte, len(samples)*2)
	for {
		n, err := rd.ReadFrameInto(au)
		if errors.Is(err, io.ErrShortBuffer) {
			// Grow geometrically rather than to exactly this frame. A stream whose
			// frames grow monotonically would otherwise reallocate once per frame;
			// doubling caps that at a handful for any stream. An oversized buffer is
			// fine, since ReadFrameInto reads only the frame and reports its size.
			au = make([]byte, max(n, 2*len(au)))
			n, err = rd.ReadFrameInto(au)
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		got, err := dec.Decode(au[:n], samples)
		if err != nil {
			// The container framed this access unit but its Opus payload will not
			// decode: corrupt input. Wrap ErrCorrupt to match the demuxer's contract.
			return fmt.Errorf("go-m4a/opusm4a: decode packet: %w: %w", err, m4a.ErrCorrupt)
		}
		// Defensive: the decoder cannot return more than the buffer it was given, so
		// this never fires today. It costs one comparison per packet and turns a
		// future upstream change from a panic into an error. Compared per channel
		// rather than as got*channels, which would overflow int for a large enough
		// got and let exactly the panic this guards against through.
		if got < 0 || got > maxSamplesPerChannel {
			// Unreachable today (the decoder cannot exceed the buffer it was handed),
			// but wrap ErrCorrupt so every decode-path error honors the same typed
			// contract as the frame/packet decode failures above.
			return fmt.Errorf("go-m4a/opusm4a: decoder returned %d samples per channel, more than the %d it was given room for: %w", got, maxSamplesPerChannel, m4a.ErrCorrupt)
		}
		for i := range got * channels {
			binary.LittleEndian.PutUint16(pcm[2*i:], uint16(samples[i]))
		}
		if err := fn(pcm[:got*channels*2]); err != nil {
			return err
		}
	}
}

// pcmReservation returns the byte capacity to reserve for a decoded stream of
// frameCount packets. It mirrors flacm4a.pcmReservation: believe the container
// only as far as it has paid for, then pin the result under a fixed ceiling and
// under the caller's limit.
//
// The per-packet estimate is the 20 ms packetization this bridge writes and
// ffmpeg emits, not the 120 ms a packet may hold, because a reservation is a
// guess that costs memory when it is high and a regrow when it is low: the
// standard case should be exact rather than six times too large. A stream of
// longer packets simply grows past it.
//
// Overflow safety is by construction: frameCount is pinned to the ceiling before
// it is multiplied and the running total is pinned again after, so the largest
// product is the ceiling against 960 samples of maxOpusChannels channels (about
// 5.2e11), comfortably inside uint64, and the result is under
// reservation.MaxPCMReservation before the int conversion, so it fits a 32-bit int too.
func pcmReservation(frameCount, channels, limit int) int {
	if frameCount <= 0 || channels <= 0 {
		return 0
	}
	samples := min(uint64(frameCount), reservation.MaxPCMReservation) * frameSamplesPerChannel
	n := min(samples*uint64(min(channels, maxOpusChannels)), reservation.MaxPCMReservation)
	n = min(n*2, reservation.MaxPCMReservation) // 16-bit samples
	if limit > 0 {
		n = min(n, uint64(limit))
	}
	return int(n)
}
