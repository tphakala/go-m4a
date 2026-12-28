# Usage

The core `m4a` package writes and reads the container. The `aacm4a`, `opusm4a` and
`flacm4a` subpackages add one-call paths between PCM and a file.

## m4a: the container

`WriterConfig.Codec` selects the codec; the zero value is `CodecAACLC`. AAC-LC
access units are a fixed 1024 samples each, so `WriteFrame` suffices; Opus
packets and FLAC frames vary in length, so those use `WriteFrameDuration(au,
sampleDuration)`. The reader reports `Info.Codec` and a generic
`Info.CodecConfig` (the ASC, the `dOps` body, or the STREAMINFO).

Write AAC-LC access units (from any source) into an `.m4a`:

```go
import "github.com/tphakala/go-m4a"

w, err := m4a.NewWriter(f, m4a.WriterConfig{
    SampleRate:  48000,
    Channels:    1,
    ASC:         asc,   // 2-byte AudioSpecificConfig, e.g. aac.Encoder.AudioSpecificConfig()
    MediaLength: nSamples, // source samples per channel, for a sample-accurate edit list
})
for _, au := range accessUnits {
    if err := w.WriteFrame(au); err != nil { /* ... */ }
}
err = w.Close() // patches the mdat size and writes moov
```

`NewWriter` needs an `io.WriteSeeker` because the streamed `mdat` size is
patched once at `Close`. The edit list trims `WriterConfig.EncoderDelay` priming
samples (default 1024, go-aac's measured value); set `EncoderDelay: m4a.NoEdit`
to omit the edit list, which also rules out setting `MediaLength`. `Close`
refuses, with an error wrapping `m4a.ErrOutOfRange`, a delay longer than the
media written unless it is the codec's default, and a `MediaLength` that ends
past the media once the delay is skipped. A refused `Close` leaves the writer
open, so you can write more frames or supply a missing FLAC STREAMINFO and call
it again.

Read an `.m4a` back into access units:

```go
r, err := m4a.NewReader(f) // io.ReadSeeker
info := r.Info()           // SampleRate, Channels, ASC, FrameCount, EncoderDelay, PresentedSamples, Duration, StartOffset
for {
    au, err := r.ReadFrame()
    if err == io.EOF { break }
    if err != nil { /* ... */ }
    // hand au to your AAC decoder
}
```

`NewReader` reads a fragmented (CMAF) stream the same way: pass an `io.ReadSeeker`
over the initialization segment concatenated with its `moof`/`mdat` media segments
and `ReadFrame` yields the access units across every fragment in order. Detection
is automatic, so the same code path reads plain and fragmented input alike.

`Reader.RawStream()` returns an `io.Reader` that frames each access unit exactly
as go-aac's `pcm.WithRawStream` expects, so the two libraries plug together with
no glue, allocation-free per frame. For callers that want the bytes directly
without the `io.Reader` framing, `Reader.ReadFrameInto(dst)` fills a reused
buffer instead of allocating one per frame like `ReadFrame` does (it returns the
required length with `io.ErrShortBuffer` if `dst` is too small).

Frames are read through a 64 KiB read-ahead window, so a forward decode makes a
seek and a large read per window rather than per access unit (a frame larger
than half the window is read on its own), and a plain `*os.File` needs no extra
buffering. `NewReader` reads box headers and small box bodies the same way
through a 4 KiB window, so opening a fragmented stream costs about two seeks and
reads per media segment rather than one per box. Every refill seeks first, so the
reader does not rely on where the stream was left, but the file must not change
after `NewReader`.

[Seeking](seeking.md) covers `Reader.SeekSample` and `Reader.SeekTime`.

## aacm4a: the go-aac bridge

The `aacm4a` subpackage is the one-call path for callers that have interleaved
integer PCM and want an `.m4a`, or have an `.m4a` and want PCM:

```go
import (
    aacpcm "github.com/tphakala/go-aac/pcm"
    "github.com/tphakala/go-m4a/aacm4a"
)

// Encode interleaved little-endian PCM to a gapless AAC-LC .m4a.
err := aacm4a.EncodeInterleaved(f, aacpcm.Config{
    SampleRate: 48000, BitDepth: 16, Channels: 1, Bitrate: 96000,
}, pcmBytes)

// Decode an .m4a to interleaved S16 PCM with go-aac.
dec, info, err := aacm4a.NewDecoder(f) // *aacpcm.Decoder, m4a.Info, error
_, err = io.Copy(pcmOut, dec)
```

To read from the middle of a file, use `NewSeekableDecoder`; see
[Seeking](seeking.md#aacm4a-the-seekable-decoder).

## opusm4a and flacm4a: the go-opus and go-flac bridges

The same one-call shape wraps Opus (interleaved S16 at 8, 12, 16, 24, or 48 kHz,
mono or stereo, with up to 8 channels on decode) and FLAC (interleaved 16- or
24-bit, 1 to 8 channels):

```go
import (
    "github.com/tphakala/go-m4a/opusm4a"
    "github.com/tphakala/go-m4a/flacm4a"
)

// Opus: gapless (the pre-skip and trailing padding are trimmed by the edit list).
err := opusm4a.EncodeInterleaved(f, opusm4a.Config{SampleRate: 48000, Channels: 2, Bitrate: 96000}, pcm)
pcmOut, info, err := opusm4a.DecodeInterleaved(r) // []byte, m4a.Info, error

// FLAC: lossless, so the decode is bit-identical to the input.
err = flacm4a.EncodeInterleaved(f, flacm4a.Config{SampleRate: 44100, Channels: 1, BitDepth: 16, CompressionLevel: 5}, pcm)
pcmOut, info, err = flacm4a.DecodeInterleaved(r)
```

Each `EncodeInterleaved`, `aacm4a`'s included, returns an error for empty PCM
without writing anything.

To be able to cancel an encode, call `EncodeInterleavedContext(ctx, ...)` instead. It
checks `ctx` once per frame and returns an error wrapping `ctx.Err()`. A canceled
`aacm4a` call writes nothing; a canceled `opusm4a` or `flacm4a` call can leave a
partial file, which you should discard.

Opus output includes the pre-skip priming and the trailing padding, so
[trim it](#trimming-decoded-audio). FLAC has neither.

`opusm4a` returns channels in the file's mapping order. For mapping family 1
(surround) that is Vorbis order, which at 3 channels and at 5 or more is not the WAV
order `flacm4a` returns; the `opusm4a.DecodeInterleaved` documentation lists it.

`opusm4a` does not apply the output gain of the `dOps` box
([#106](https://github.com/tphakala/go-m4a/issues/106)), so a file with a
nonzero gain decodes at the wrong level. `opusm4a.EncodeInterleaved` writes a gain of 0.
When remuxing Opus packets, copy `Info.OpusOutputGain` into `WriterConfig.OpusOutputGain`
to preserve the source gain in both regular and fragmented files.

## Trimming decoded audio

The decoders are not edit-list aware. `aacm4a` and `opusm4a` return every decoded
sample, including the leading priming and the trailing final-frame padding.
For sample-accurate output, skip `info.EncoderDelay` leading samples per channel
(a sample count at `info.SampleRate`; an edit-list value is clamped to the media
length and rescaled, rounding down, when the media timescale differs from the
sample rate), then keep `info.PresentedSamples` samples per channel and discard
the rest. Without an edit list that is the media length less `EncoderDelay` (so
the Opus pre-skip is excluded), and for a fragmented stream it runs to the end of
the fragments, less the priming. The recipe does not apply when `SeekTime`
reports `ErrUnsupported` for the edit list itself ([Seeking](seeking.md) lists
the shapes): `Duration` is then the sum of the presented edits,
`PresentedSamples` is that sum taken from the start of the first one and cut at
the end of the media, and skipping and keeping does not reproduce the splice. Nor
does it apply to a file that declares no media timescale or no media length,
where `PresentedSamples` is 0, or to an AAC file with an access unit that has
no audio element, for which `aacm4a.NewDecoder` emits nothing.

## Decoding files you did not produce

Parsing is bounds-checked throughout and never panics on malformed input, and the
accumulating decodes are bounded too. The decoded size of an audio file is not
proportional to the file: a FLAC constant subframe encodes a whole 65535-sample
block in a handful of bytes, so a crafted file of tens of kilobytes decodes to
something on the order of a gigabyte, and a two-byte Opus packet of zero-length
DTX frames decodes to 120 ms. Sixty seconds of ordinary digital silence encodes
to about 14 kB and decodes back to 11.5 MB, a ratio of 831:1, so this is not only
an adversarial concern.

`flacm4a.DecodeInterleaved` and `opusm4a.DecodeInterleaved` therefore stop at
`m4a.DefaultMaxDecodedBytes` (1 GiB, about 101 minutes of CD-quality stereo) and
return an error wrapping `m4a.ErrDecodeLimit`; see that constant for how the
value was chosen. `DecodeInterleavedLimit` takes the ceiling as an argument
(zero or less for none), and `DecodeStream` hands each frame's PCM to a callback
without accumulating any audio: it holds a single frame, the decoder state and
the file's sample tables (a few bytes per frame). What those decodes reserve up
front is bounded separately, by what the container corroborates, by a fixed
ceiling and by the limit itself, so a file that declares an implausible length
cannot make the decoder allocate for the claim before decoding anything.

`aacm4a` has no such limit, because `NewDecoder` and `NewSeekableDecoder` return
streaming decoders. A caller that accumulates their output owns the bound, and
should size it against the audio rather than against the file. A seek in an
untrusted file has a cost of its own; see
[Seeking](seeking.md#what-a-seek-costs).

For a file the caller did not produce, or one longer than the ceiling, decode it
a frame at a time and let nothing accumulate. To cancel such a decode, return
`ctx.Err()` from the callback. Both bridges expose the same pair, so the `flacm4a`
calls below have `opusm4a` counterparts that behave the same way:

```go
info, err := flacm4a.DecodeStream(r, func(pcm []byte) error {
    // pcm aliases a reused buffer: copy whatever outlives this call.
    _, werr := w.Write(pcm)
    return werr
})

// Or keep the one-call shape with a ceiling of your own:
pcmOut, info, err := flacm4a.DecodeInterleavedLimit(r, 8<<20)
if errors.Is(err, m4a.ErrDecodeLimit) {
    // The stream decodes to more than 8 MiB.
}
```
