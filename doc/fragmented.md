# Fragmented output for HLS and DASH

`Writer` produces `ftyp | mdat | moov` and needs an `io.WriteSeeker`, because the
`mdat` size is patched at `Close`. A live HLS or DASH stream cannot seek, so it uses
the fragmented path instead: one initialization segment, then a media segment every
couple of seconds, each appended to a buffer the caller owns.

```go
cfg := m4a.WriterConfig{SampleRate: 48000, Channels: 1, ASC: asc}

// Built once, served as the playlist's EXT-X-MAP target.
initSeg, err := m4a.InitSegment(cfg)
if err != nil {
    return err
}
publishInit(initSeg)

fw, err := m4a.NewFragmentWriter(cfg)
if err != nil {
    return err
}

var segment []byte // reused across segments
for _, au := range accessUnits {
    if err := fw.WriteFrame(au); err != nil { // copies au, so reuse it freely
        return err
    }
    // Cut on an access-unit boundary once the target duration is reached.
    if fw.PendingDuration() >= 2*48000 {
        extinf := float64(fw.PendingDuration()) / 48000 // seconds, for the playlist
        segment, err = fw.AppendSegment(segment[:0])
        if err != nil {
            return err
        }
        publish(segment, extinf)
    }
}
```

`WriteFrame` copies each access unit into an internal buffer, so an encoder may keep
reusing one scratch slice. Both that buffer and the segment assembly are retained
across segments: once they have grown, a segment allocates nothing at all. Opus and
FLAC use `WriteFrameDuration` here too, and a segment whose frames do not share a
duration automatically carries per-sample durations.

The segments use 64-bit `tfdt` decode times, because a 32-bit one at 48 kHz wraps
after about 24.8 hours of continuous streaming. `Reset` rebinds a writer to a new
stream while keeping its buffers, for pooling across sessions; an arena grown to an
outlier size by one pathological segment is released on `Reset` rather than pinning
that peak for the life of the pool.

Those buffers grow on the first segment. For a deployment that churns writers, or
that wants the very first segment allocation-free too, `Grow(samples, bytes)`
pre-reserves the arena for a segment of about `samples` access units totalling
about `bytes` of payload. It is a capacity hint only: it never changes the bytes a
segment emits, over-large values are clamped to the per-segment caps, and a wrong
estimate costs a regrow rather than correctness.
