# Formats and limits

A file written by go-m4a holds one audio track. The reader takes the first AAC,
Opus or FLAC track of a file and ignores the others, video included. A file with no
such track returns an error wrapping `m4a.ErrUnsupported`.

| | AAC-LC | Opus | FLAC |
|---|---|---|---|
| Boxes | `mp4a` + `esds` | `Opus` + `dOps` | `fLaC` + `dfLa` |
| Channels, written | 1 or 2 | 1 or 2 | 1 to 8 |
| Channels, decoded by the bridge | 1 or 2 | 1 to 8 | 1 to 8 |
| Sample rates, core writer | eleven, 7350 to 64000 Hz | 8, 12, 16, 24, 48 kHz | up to 1048575 Hz |
| Edit list by default | yes | yes | no |

All three share the same `ftyp | mdat | moov` layout, sample tables and edit list
code. The reader also takes fragmented (CMAF) input, and detects it by itself.

## AAC-LC

The writer takes the eleven MPEG-4 table rates that fit the 16-bit sample-entry
field: 7350, 8000, 11025, 12000, 16000, 22050, 24000, 32000, 44100, 48000 and
64000 Hz. 88.2 and 96 kHz are in the MPEG-4 table but do not fit, so they are
rejected rather than written wrong. `aacm4a.EncodeInterleaved` is narrower, because
go-aac's encoder takes only 44100 and 48000 Hz.

The reader tolerates the extra boxes real encoders emit (`free`, `udta`, `meta`,
`sgpd`, `sbgp`) and reads files from ffmpeg and Apple `afconvert`.

HE-AAC is not decoded. The reader reports such a track as AAC-LC, because the
container names the MPEG-4 Audio family and not the profile. The `aacm4a` decoders
reject it with `pcm.ErrUnsupportedSBR` for HE-AAC and `pcm.ErrUnsupportedPS` for
HE-AACv2, so a caller can send the stream to another decoder. Both match
`pcm.ErrUnsupported`.

## Opus

Each MP4 sample is one Opus packet. The container timescale is always 48 kHz, and
the source rate is recorded in `dOps`. The `dOps` pre-skip sets how much priming
the edit list trims.

`opusm4a` decodes channel mapping family 0, and families 1 (surround) and 255
(discrete channels) up to 8 channels. Families 2 and 3 (ambisonics), and files whose
streams decode to more than 8 channels in total, return `ErrUnsupported`; the core
reader still demuxes them. Writing more than two channels is open in
[#5](https://github.com/tphakala/go-m4a/issues/5).

`opusm4a` does not apply the `dOps` output gain, so a file with a nonzero gain
decodes at the wrong level
([#106](https://github.com/tphakala/go-m4a/issues/106)). The reader reports the
signed Q7.8 dB value in `Info.OpusOutputGain`. Both writers store
`WriterConfig.OpusOutputGain` in `dOps`, with a default of 0.

Opus in MP4 is a niche format. Browsers and hardware players prefer Ogg Opus or
WebM.

## FLAC

Each MP4 sample is one native FLAC frame, with the STREAMINFO block in `dfLa`. A
sample rate that does not fit the 16-bit sample-entry field gets a reduced hint
there, and the true rate is in STREAMINFO, as the FLAC in ISOBMFF specification
describes. `flacm4a` encodes 16-bit and 24-bit PCM, and the round trip is bit-exact.

FLAC in MP4 has no advantage over a native `.flac` file, other than sharing a
container and an API with the other codecs.

## Audio quality

go-m4a never touches the audio, so quality is set by the codec:
[go-aac](https://github.com/tphakala/go-aac),
[go-opus](https://github.com/tphakala/go-opus) or
[go-flac](https://github.com/tphakala/go-flac). What go-m4a guarantees is the
container: round trips are sample-accurate once trimmed, and FLAC is bit-exact.
CI checks this for every codec against a committed baseline and against ffmpeg.

## Building without SIMD

`-tags noasm` selects go-aac's scalar code path, and CI tests that build. The
binary still contains assembly, because go-flac and go-opus use
`github.com/tphakala/simd` with no opt-out.
