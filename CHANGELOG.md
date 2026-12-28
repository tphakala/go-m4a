# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- `Info.OpusOutputGain` and `WriterConfig.OpusOutputGain`: copy the signed Q7.8 dB gain when remuxing Opus packets with `Writer` or `FragmentWriter`. The default is 0.

- `EncodeInterleavedContext` in `aacm4a`, `opusm4a` and `flacm4a`: `EncodeInterleaved` with cancellation. It checks the context once per frame and returns an error wrapping `ctx.Err()`. A canceled `aacm4a` call writes nothing. A canceled `opusm4a` or `flacm4a` call writes nothing if the context was already done, and can leave a partial, unfinalized file otherwise.
- `aacm4a.Decoder.ReadContext`: `Read` with cancellation, for the first read after a seek, which does the work of the seek. A cancel keeps the work done so far, so a later read goes on from there and the output is unchanged.

## [0.10.0] - 2026-12-19

### Added

- `Info.PresentedSamples`: the number of decoded samples per channel to keep after skipping `Info.EncoderDelay`. Use it to trim decoded audio instead of rescaling `Info.Duration`, which loses a sample on many lengths when the product is truncated.
- `opusm4a` decodes Opus with channel mapping family 1 (surround) or 255 (discrete channels), up to 8 channels, in the file's mapping order. A file whose streams decode to more than 8 channels in total, unused ones included, returns `ErrUnsupported`. Files of more than two channels returned `ErrUnsupported` before, so check `Info.Channels` if the code assumes stereo.

### Changed

- `Writer.Close` returns an error wrapping `ErrOutOfRange` when the edit list would end past the media written, instead of writing an edit list that runs past the end of the track: when `WriterConfig.EncoderDelay` exceeds the media (the codec's default delay is exempt, so a clip shorter than its priming can still be written), or when `EncoderDelay` plus `WriterConfig.MediaLength` does.
- `NewWriter` rejects a `WriterConfig` that sets `MediaLength` together with `EncoderDelay: NoEdit`. The length was ignored, because it is stored only in the edit list that `NoEdit` omits.
- `NewWriter` and `Writer.SetSTREAMINFO` reject an all-zero FLAC STREAMINFO. It was accepted as a placeholder, and a file closed without replacing it could not be decoded. To supply the block later, leave `WriterConfig.STREAMINFO` empty.
- `NewWriter`, `Writer.SetSTREAMINFO`, `InitSegment`, `NewFragmentWriter` and `FragmentWriter.Reset` reject a FLAC STREAMINFO that declares fewer than 4 bits per sample, the FLAC minimum. A block with the bit depth left unset was written, and the file could not be decoded.
- `Writer` writes no edit list for FLAC unless `EncoderDelay` or `MediaLength` trims something, as the fragmented writers already did. Before, it wrote one that presented the whole track unless the caller passed `NoEdit`. What `Reader` reports is unchanged.
- `ErrOutOfRange` now also covers these `Writer.Close` refusals, and its message is now "go-m4a: out of range".
- `aacm4a.EncodeInterleaved` and `flacm4a.EncodeInterleaved` return an error for empty PCM and write nothing. Before, `aacm4a` wrote a file of one priming frame that presents nothing, and `flacm4a` failed at `Close` after writing the file header.
- Seeks in `aacm4a.Decoder` are byte-exact on streams that use perceptual noise substitution: the output after a seek equals a linear read from that position, unless an access unit before it is damaged. A seek now reads and parses every access unit between the current position and the target, where it used to jump there, and a seek back past the unit last read starts over from the beginning of the file. On an i7-1260P that takes 0.3 to 0.9 s per hour of 48 kHz audio, inside the next `Read`. A seek to two access units after a damaged one now succeeds.
- `aacm4a.Decoder` decodes an access unit with no audio element as 1024 samples per channel of silence and resets the codec, where `Read` used to fail. `NewDecoder` still emits nothing for such a unit, so the two outputs differ after one.
- The bridges now build against go-aac v0.8.0, go-flac v1.5.0 and go-opus v1.5.0, and `github.com/tphakala/simd` moves to v1.19.0. Encoded output is unchanged.
- `opusm4a` returns `ErrUnsupported` for Opus mapping families 2, 3 and the reserved ones at 1 and 2 channels as well. They were decoded as plain mono or stereo, which was right only for a one-channel file holding a single mono stream.

### Fixed

- `Writer.Close` closed the writer before checking that it could finish the file, so after "call SetSTREAMINFO before Close" `SetSTREAMINFO` returned `ErrClosed` and the written frames were lost. A `Close` refused for a missing STREAMINFO, no frames, or an edit past the media now leaves the writer open, and it can be called again once that is corrected.
- For an Opus file without an edit list whose media timescale is not 48000, `Info.Duration` and `Reader.SeekTime` took the 48 kHz pre-skip as media ticks and trimmed the wrong length. The pre-skip is now converted, rounding up to a whole tick.
- `Info.EncoderDelay` reported raw ticks for an edit list in a file with no media timescale (an `mdhd` timescale of 0, or no `mdhd`). It now reads 0, as `Info.Duration` already did.
- A FLAC track's `fLaC` sample entry declared a `samplesize` of 16 at every bit depth. It now carries the bits per sample from STREAMINFO, as the FLAC in ISOBMFF encapsulation requires and ffmpeg writes, in `Writer` output and in `InitSegment`. Output for 16-bit FLAC, AAC-LC and Opus is unchanged.
- `opusm4a.EncodeInterleaved` with empty PCM wrote one packet and an edit list that presented 648 samples of silence. It now returns an error and writes nothing.
- A one- or two-channel Opus file whose mapping family is not 0 was decoded as a single stream. A stereo file holding two mono streams came out as noise with no error. `opusm4a` now follows the file's mapping table.

## [0.9.0] - 2026-11-15

### Changed

- `Info.EncoderDelay` is a count of decoded samples per channel at `Info.SampleRate`, as its documentation and the trim recipe already treated it. It is unchanged when the media timescale equals the sample rate, which holds for every file this package writes; otherwise an edit-list media_time is rescaled, rounding down like `SeekTime`'s skip. An edit-list media_time past the end of the media is now clamped to the media length instead of being reported as written (up to `math.MaxInt64`). The Opus pre-skip fallback is reported as written. An edit-list media_time reads 0 when the file declares no media length (sample durations sum to zero and a zero mdhd duration).
- The bridges now build against go-aac v0.7.2 and go-opus v1.4.0, and `github.com/tphakala/simd` moves to v1.16.0. Encoded output is unchanged.

## [0.8.0] - 2026-10-20

### Changed

- A frame read that fails in `Reader.ReadFrame`, `Reader.ReadFrameInto` or `Reader.RawStream`, and in the bridges that read through them, no longer reports `ErrCorrupt`. An error from the underlying reader is wrapped with its cause, so `errors.Is` and `errors.As` reach it (for example an `*fs.PathError`). A stream that ends before a frame the sample table places inside it is a wrapped `io.ErrUnexpectedEOF`, and no read failure matches `io.EOF`. Through `aacm4a.NewDecoder`, go-aac reports that case as `aacpcm.ErrCorruptStream` with `io.ErrUnexpectedEOF` still in the chain. `NewReader` follows the same rule for its own reads: a stream that ends before the length its `Seek` from the end reported, such as a file cut short after that `Seek`, is a wrapped `io.ErrUnexpectedEOF` instead of an error matching `io.EOF`. Frame errors in the container itself (a zero length, an extent outside the stream) are still `ErrCorrupt`. Code that matched `ErrCorrupt` to catch I/O failures during frame reads should check for the cause instead.
- `Reader` reads access units through a 64 KiB read-ahead window instead of one `Seek` and one `Read` per access unit (a frame larger than half the window is still read on its own), and so do the `aacm4a`, `opusm4a` and `flacm4a` decoders that read through it. A forward decode of an 833 KiB AAC file of 1414 frames now makes about 13 `Seek` and 13 `Read` calls on the source instead of 1414 of each. Each `Reader` holds one buffer of up to 64 KiB, allocated on the first frame read, and an in-memory source such as a `bytes.Reader` pays one extra copy per frame. Frames already in the window are still served after the underlying reader starts failing; the first frame read that needs the source and fails reports it, with the same error classification. After `SeekSample` or `SeekTime`, the next read fetches up to 64 KiB from the target, or just the frame when it is larger than half the window, unless it already lies in the window.
- `NewReader` reads box headers, the `ftyp` and `moov` bodies and each fragment's `moof` body through a 4 KiB read-ahead window instead of one `Seek` and one `Read` per box, so opening a fragmented stream makes about two `Seek` and two `Read` calls per media segment instead of three or four (segments shorter than 4 KiB share a refill). Opening a stream of 1800 segments makes about 3600 of each instead of about 7200, and reads about 15 MB from the source instead of about 1 MB. A box body larger than 2 KiB, such as a large `moov`, is still read on its own. The window exists only while `NewReader` runs, and an in-memory source pays one 4 KiB copy per refill.
- The bridges now build against go-aac v0.7.1, go-flac v1.4.0 and go-opus v1.3.0.

## [0.7.0] - 2026-10-14

### Added

- `aacm4a.NewSeekableDecoder` and `aacm4a.Decoder` stream the same S16 PCM as `NewDecoder` and add `SeekSample` and `SeekTime`. The decoder handles the codec pre-roll itself, so the output after a seek starts at the exact requested sample. On a stream that uses perceptual noise substitution the noise bands after a seek differ from a linear decode, which go-aac cannot avoid; the position and length stay exact.

### Changed

- `aacm4a.NewDecoder` accepts `m4a.ReaderOption`s, for example `m4a.WithMaxBoxBuffer`. Existing calls compile unchanged.

## [0.6.0] - 2026-10-13

### Added

- `Reader.SeekSample` positions the reader at any access unit without reading the ones before it, for plain and fragmented input. It does no I/O itself, so a jump costs one seek on the next read. An index outside the track returns the new `ErrOutOfRange` sentinel. By @vst93 (#69).

- `Reader.SeekTime` seeks to a presentation time instead of a sample index. It maps the time (measured from the end of the encoder priming, `Info.EncoderDelay`) to the access unit that holds it using timing the reader now keeps from `stts` or the fragment `trun` durations, moves the cursor there, and returns the number of decoded samples per channel to drop from that unit. A time outside the presented range returns `ErrOutOfRange` with the cursor unchanged; a track with no sample timing, or whose edit list is not one presented window (several non-empty edits, a trailing empty edit, a media rate other than 1.0, no non-empty edit, a `media_time` below -1), returns `ErrUnsupported`.

- `Info.StartOffset` reports the length of the leading empty edits of the edit list, the presentation time of the first presented sample (ffprobe's `start_time`).

### Changed

- `Info.Duration`, `Info.EncoderDelay` and `Reader.SeekTime` now come from one presented window resolved from the edit list. For the same file this changes some reported values: a fragmented stream excludes its priming (a stream of 48 AAC frames at 48 kHz reports 1.002667 s, not 1.024 s); an Opus file without an edit list excludes the `dOps` pre-skip; a file without an edit list uses the exact media length instead of the rounded movie header duration; a segment duration longer than the media is clipped to the media; a leading empty edit no longer zeroes `EncoderDelay` or becomes the `Duration`; an edit list with several non-empty edits reports the summed presented edits; a plain file whose edit has `segment_duration` 0 presents nothing. `Duration` is now computed in integer arithmetic, rounding down to the nanosecond.
- An `elst` whose entry count overruns its body is now rejected as `ErrCorrupt`.
- The `ErrOutOfRange` message is now "go-m4a: seek position out of range", since it covers a seek time as well as a sample index.
- The minimum Go version is now 1.27.
- The `aacm4a` bridge now builds against go-aac v0.7.0.

Releases up to and including v0.5.0 predate this file; see the [GitHub releases](https://github.com/tphakala/go-m4a/releases) and the git tags for their history.

[Unreleased]: https://github.com/tphakala/go-m4a/compare/v0.10.0...HEAD
[0.10.0]: https://github.com/tphakala/go-m4a/compare/v0.9.0...v0.10.0
[0.9.0]: https://github.com/tphakala/go-m4a/compare/v0.8.0...v0.9.0
[0.8.0]: https://github.com/tphakala/go-m4a/compare/v0.7.0...v0.8.0
[0.7.0]: https://github.com/tphakala/go-m4a/compare/v0.6.0...v0.7.0
[0.6.0]: https://github.com/tphakala/go-m4a/compare/v0.5.0...v0.6.0
