# Seeking

## m4a: the reader

`Reader.SeekSample(n)` moves the cursor to access unit `n` (0-based, below
`Info().FrameCount`) so the next read returns it, computing the position from the
sample tables instead of reading the units in between. Take a fresh `RawStream`
and a fresh decoder after seeking. An index outside the track wraps
`m4a.ErrOutOfRange`.

`Reader.SeekTime(d)` does the same for a presentation time: it returns the
access unit that holds `d`, moves the cursor there, and reports `skip`, the
number of decoded samples per channel to drop from that unit's output to land on
`d` (at `Info().SampleRate`; `int64`, like `EncoderDelay`).

```go
sample, skip, err := rd.SeekTime(90 * time.Second)
```

Time 0 is the first presented sample, decoded sample `Info().EncoderDelay`, the
priming the edit list skips, so `SeekTime(d)` selects the same sample as
decoding from the start and dropping `EncoderDelay` plus `d`'s worth of samples
(exactly so when the media timescale equals the sample rate, which holds for
every file this package writes; see [Trimming decoded
audio](usage.md#trimming-decoded-audio)). Leading empty edits are skipped: their
length is `Info().StartOffset` and is not part of this time axis. `d` rounds to
the nearest media tick. The valid range is `[0, Info().Duration)`, the window
the edit list presents, so trailing padding is excluded when the edit list
excludes it; a time within half a media tick of `Duration` rounds to the end and
is refused. A time outside it wraps `m4a.ErrOutOfRange` and leaves the cursor
unchanged, so a player that wants to clamp can match it. A track with no sample
timing, or an edit list that does not reduce to one presented window (several
non-empty edits, a trailing empty edit, a media rate other than 1.0, no
non-empty edit, a `media_time` below -1), wraps `m4a.ErrUnsupported`. A lossy
decoder started cold at the returned unit has no overlap state from the unit
before it, so its first output is degraded; for clean audio seek a few units
earlier with `SeekSample` and discard that output as well as `skip` samples. For
AAC-LC, `aacm4a.NewSeekableDecoder` handles this for you.

## aacm4a: the seekable decoder

To read a window from the middle of a long file without a full decode of what comes
before it, use `NewSeekableDecoder`. It returns an `*aacm4a.Decoder` that streams
S16 PCM and adds `SeekSample` and `SeekTime`; it decodes and discards the
codec pre-roll itself and starts the output exactly at the requested sample:

```go
dec, info, err := aacm4a.NewSeekableDecoder(f, m4a.WithMaxBoxBuffer(1<<20))
if err != nil {
    return err
}
if err := dec.SeekTime(90 * time.Second); err != nil {
    return err // errors.Is(err, m4a.ErrOutOfRange) for a time outside the track
}
window := 3 * info.SampleRate * info.Channels * 2 // three seconds of bytes
_, err = io.CopyN(pcmOut, dec, int64(window))
```

After `SeekSample(i)` the next byte is byte `i*1024*channels*2` of the decoder's own
linear output. After `SeekTime(t)` it is the sample at presentation
time `t`, that is sample `EncoderDelay + round(t * SampleRate)` of that output for
every file this package writes. The output is still not edit-list aware at the
tail: it runs to the end of the decoded track, trailing padding included, so keep
`info.PresentedSamples - round(t * SampleRate)` samples per channel. Seeks are
lazy: the next `Read` does the work and returns a failed read of the source, or an
error in the target or the access unit before it. A successful seek clears a
latched error.

After a seek the output is byte for byte what a linear read has from there, unless
an access unit before the target is damaged.

An access unit with no audio element decodes to 1024 samples of silence per
channel, where `NewDecoder` emits nothing.

### What a seek costs

To be exact, the decoder has to parse every access unit between the current
position and the target. A seek back past the access unit last read starts over
from the beginning of the file. Per hour of 48 kHz audio that takes 0.3 to 0.9 s on
an i7-1260P and 0.9 to 2.4 s on a Raspberry Pi 5. The work runs inside the next
`Read`, so:

- In an untrusted file, check `Info().FrameCount` before seeking. It bounds the
  work; the file size does not, because access units can share bytes.
- A source on a network is read all the way to the target.
- To read overlapping windows, keep the overlap from the previous window instead of
  seeking back for it.

To be able to cancel that work, call `ReadContext(ctx, buf)` instead of `Read`. It
checks `ctx` before each access unit and returns an error wrapping `ctx.Err()`. A
cancel keeps the work done so far: a later read goes on from there, and the output is
the same. Once the first read after a seek has returned data, each further `Read`
decodes at most one access unit, so checking `ctx` between reads is enough.
