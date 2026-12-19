# Gapless playback and the edit list

A lossy encoder emits priming before the first real sample and pads the final
frame: AAC-LC primes 1024 samples (go-aac), Opus 312 at 48 kHz (`dOps`
pre-skip). go-m4a writes an `elst` edit list whose `media_time` skips the
priming and whose `segment_duration` (set from `WriterConfig.MediaLength`)
excludes the trailing padding, so a compliant player presents exactly the
original audio. The reader surfaces the edit list as `Info.EncoderDelay`,
`Info.PresentedSamples`, `Info.Duration` and `Info.StartOffset`. FLAC is
lossless and has no priming, so no edit list is written for it unless
`EncoderDelay` or `MediaLength` trims something.

The reader resolves a foreign edit list once into one presented window. Leading
empty edits become `StartOffset` rather than part of `Duration`. A segment
duration of 0 presents nothing in a plain file and runs to the end of the
fragments in a fragmented stream, as ffmpeg reads them, and a segment longer than
the media is clipped to the media end.

The fragmented writer trims the priming the same way, with `segment_duration` 0,
the open-ended form used by fragmented-MP4 packagers for a stream whose length is
not yet known (`MediaLength` has no meaning there and is rejected).

`TestFragmentedEditListTrimsPriming` writes the same access units with and
without the edit list and decodes both with ffmpeg, asserting the difference is
exactly the 1024 priming samples; the same comparison in hls.js on Chromium
reports media durations 0.021332 s apart, which is that same frame. ffmpeg's HLS
fMP4 packager emits an edit list that trims nothing (`media_time` 0) and its
`-movflags +empty_moov` path emits none at all, so players differ in how much
they exercise this. Set `EncoderDelay: m4a.NoEdit` to opt out and accept the
priming as a constant offset of about 21 ms.
