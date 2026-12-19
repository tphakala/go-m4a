// SPDX-License-Identifier: MIT

package aacm4a

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	aac "github.com/tphakala/go-aac"
	aacpcm "github.com/tphakala/go-aac/pcm"

	m4a "github.com/tphakala/go-m4a"
)

// FuzzSeekableDecoder hands attacker-controlled container bytes and seek targets
// to the seekable decoder. The contract asserted is the bridge's own: no panic,
// no more output after the last seek than the track can decode to, every error is
// a typed sentinel, and the output after a seek equals a linear read's from the
// same position and a fresh decoder's after the same seek. Seeds are small go-aac
// encodes generated here.
func FuzzSeekableDecoder(f *testing.F) {
	for _, ch := range []int{1, 2} {
		fx := encodeFixture(f, 44100, ch, 32000, false, true)
		f.Add(fx.data, 5, int64(300*time.Millisecond))
	}
	pns := encodeFixture(f, 44100, 1, 32000, true, false)
	f.Add(pns.data, 50, int64(2*time.Second))
	f.Add(pns.remux(f, pns.withEmptyUnits(4, 12, 13)[:30]), 20, int64(100*time.Millisecond))

	f.Fuzz(func(t *testing.T, data []byte, sample int, nanos int64) {
		defer func() {
			if p := recover(); p != nil {
				t.Fatalf("panic on %d-byte input: %v", len(data), p)
			}
		}()
		typed := func(what string, err error) {
			if err == nil || errors.Is(err, io.EOF) {
				return
			}
			sentinels := []error{
				m4a.ErrCorrupt, m4a.ErrUnsupported, m4a.ErrOutOfRange, m4a.ErrBoxTooLarge,
				aacpcm.ErrCorruptStream, aacpcm.ErrUnsupported,
			}
			for _, s := range sentinels {
				if errors.Is(err, s) {
					return
				}
			}
			t.Fatalf("%s error on %d-byte input is not a typed sentinel: %v", what, len(data), err)
		}

		d, info, err := NewSeekableDecoder(bytes.NewReader(data))
		if err != nil {
			typed("open", err)
			return
		}
		open := func() *Decoder {
			d, _, err := NewSeekableDecoder(bytes.NewReader(data))
			if err != nil {
				t.Fatalf("second open: %v", err)
			}
			return d
		}
		// A unit of one byte decodes to a full frame of silence, so a long track is
		// held to the basic contract only and its output is not kept.
		compare := info.FrameCount <= 1024
		unit := aac.FrameSize * d.stride
		var whole []byte
		var wholeErr error
		if compare {
			whole, wholeErr = io.ReadAll(open())
			typed("linear read", wholeErr)
		}

		err = d.SeekSample(sample)
		typed("SeekSample", err)
		sought := err == nil
		const headLen = 64 << 10
		head, err := io.ReadAll(io.LimitReader(d, headLen))
		typed("read", err)
		if compare && sought && sample*unit <= len(whole) {
			if want := whole[sample*unit:]; !bytes.Equal(head, want[:min(len(want), headLen)]) {
				t.Fatalf("SeekSample(%d): the output differs from the linear read", sample)
			}
		}

		err = d.SeekTime(time.Duration(nanos))
		typed("SeekTime", err)
		compare = compare && err == nil
		pos := d.target*unit + int(d.skip)*d.stride
		var tail bytes.Buffer
		w := io.Discard
		if compare {
			w = &tail
		}
		n, err := io.Copy(w, d)
		typed("read", err)
		if limit := int64(info.FrameCount) * int64(unit); n > limit {
			t.Fatalf("read %d bytes after the last seek, above the track's %d", n, limit)
		}
		if !compare {
			return
		}
		same := func(what string, want []byte, wantErr error) {
			if !bytes.Equal(tail.Bytes(), want) || fmt.Sprint(err) != fmt.Sprint(wantErr) {
				t.Fatalf("SeekTime(%d): read %d bytes, %v; %s has %d, %v", nanos, n, err, what, len(want), wantErr)
			}
		}
		fresh := open()
		if err := fresh.SeekTime(time.Duration(nanos)); err != nil {
			t.Fatalf("SeekTime(%d) on a fresh decoder: %v", nanos, err)
		}
		want, wantErr := io.ReadAll(fresh)
		same("a fresh decoder", want, wantErr)
		if pos <= len(whole) {
			same("the linear read", whole[pos:], wholeErr)
		}
	})
}
