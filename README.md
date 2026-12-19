# go-m4a

[![CI](https://github.com/tphakala/go-m4a/actions/workflows/ci.yml/badge.svg)](https://github.com/tphakala/go-m4a/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/tphakala/go-m4a.svg)](https://pkg.go.dev/github.com/tphakala/go-m4a)
[![codecov](https://codecov.io/gh/tphakala/go-m4a/branch/main/graph/badge.svg)](https://codecov.io/gh/tphakala/go-m4a)
[![Go Version](https://img.shields.io/github/go-mod/go-version/tphakala/go-m4a)](go.mod)
[![Latest tag](https://img.shields.io/github/v/tag/tphakala/go-m4a?sort=semver&label=release)](https://github.com/tphakala/go-m4a/tags)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/tphakala/go-m4a/badge)](https://scorecard.dev/viewer/?uri=github.com/tphakala/go-m4a)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
[![Sponsor](https://img.shields.io/github/sponsors/tphakala?logo=githubsponsors&color=ea4aaa&label=Sponsor)](https://github.com/sponsors/tphakala)

Pure-Go MP4/M4A muxer and demuxer for AAC-LC, Opus and FLAC audio. No cgo and no
external binaries.

Codec libraries such as [go-aac](https://github.com/tphakala/go-aac) produce
compressed frames, not files. A lossy encoder also adds priming at the start and
padding at the end, and only a container with an edit list can tell a player to
trim them. go-m4a is that container: it writes gapless, sample-accurate files and
reads them back, along with files from ffmpeg and Apple `afconvert`.

- The core `m4a` package uses only the standard library. The `aacm4a`, `opusm4a`
  and `flacm4a` subpackages connect it to
  [go-aac](https://github.com/tphakala/go-aac),
  [go-opus](https://github.com/tphakala/go-opus) and
  [go-flac](https://github.com/tphakala/go-flac), so you pull in only the codecs
  you use.
- It seeks by access unit or by time, and AAC seeks are sample-exact.
- It writes fragmented MP4 (CMAF) for live HLS and DASH, reusing its buffers
  between segments, and reads it too.
- It is built for untrusted files: malformed input returns a typed error, and
  memory use is bounded.

## Status

| Codec | Write | Read and decode |
|---|---|---|
| AAC-LC | mono, stereo | mono, stereo |
| Opus | mono, stereo | up to 8 channels |
| FLAC | 1 to 8 channels | 1 to 8 channels |

HE-AAC decoding, video and writing metadata tags are not supported. The API can
still change before v1.0.0; the [changelog](CHANGELOG.md) lists what changed.
[Formats and limits](doc/formats.md) has the details.

## Install

```sh
go get github.com/tphakala/go-m4a
```

## Example

```go
import (
    aacpcm "github.com/tphakala/go-aac/pcm"
    "github.com/tphakala/go-m4a/aacm4a"
)

// Encode interleaved 16-bit PCM to a gapless AAC-LC .m4a.
cfg := aacpcm.Config{SampleRate: 48000, BitDepth: 16, Channels: 1, Bitrate: 96000}
err := aacm4a.EncodeInterleaved(f, cfg, pcmBytes)

// Decode an .m4a back to interleaved 16-bit PCM.
dec, info, err := aacm4a.NewDecoder(r)
_, err = io.Copy(out, dec)
```

The decoder returns the priming and padding too; `info` says
[how much to trim](doc/usage.md#trimming-decoded-audio).

## Documentation

- [Usage](doc/usage.md): writing and reading files, the codec bridges, trimming
  decoded audio, decoding files you did not produce.
- [Seeking](doc/seeking.md): seeking by access unit and by time, and the AAC
  decoder that handles the pre-roll.
- [Fragmented output](doc/fragmented.md): live HLS and DASH.
- [Edit lists](doc/edit-lists.md): how gapless playback works, and how edit lists
  from other tools are read.
- [Formats and limits](doc/formats.md): channels, sample rates and what is
  not supported for each codec, and `-tags noasm`.
- [API reference](https://pkg.go.dev/github.com/tphakala/go-m4a) on pkg.go.dev.

## Sponsor

go-m4a is maintained in my own time. If it is useful to you or your project, you
can support continued maintenance through GitHub Sponsors; sponsorship is
entirely optional and never gates any feature.

[![Sponsor on GitHub](https://img.shields.io/github/sponsors/tphakala?logo=githubsponsors&color=ea4aaa&label=Sponsor%20%40tphakala)](https://github.com/sponsors/tphakala)

## License

MIT. See [LICENSE](LICENSE). go-m4a is clean-room container code and does not
include any code ported from FFmpeg, so it is not bound by go-aac's LGPL.
