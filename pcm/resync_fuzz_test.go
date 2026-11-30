package pcm

import (
	"bytes"
	"errors"
	"io"
	"testing"

	flac "github.com/tphakala/go-flac"
)

// FuzzResyncNoPanic drives the WithResync scanner over arbitrary damage spliced
// into a valid multi-frame stream. It asserts the scanner always terminates with
// a definite result (recovered PCM or a wrapped sentinel), never panics, and
// never writes past the configured bounds. Tight MaxScanBytes/MaxFalseSyncs make
// every bound reachable so the bounded-exit paths, not just recovery, are
// exercised. The damaged region is placed at a frame boundary using the fuzz bytes
// directly, so this target needs no untrusted-header parsing of its own.
func FuzzResyncNoPanic(f *testing.F) {
	base, _ := buildRamp(1, 16, 4*4096) // 4 fixed frames
	f.Add([]byte{0xFF, 0xF8, 0x00, 0x01}, uint8(0), uint8(8), uint8(4))
	f.Add([]byte{0x00}, uint8(1), uint8(64), uint8(1))
	f.Add(bytes.Repeat([]byte{0xFF, 0xF8}, 16), uint8(2), uint8(4), uint8(2))
	f.Add([]byte{}, uint8(0), uint8(1), uint8(16))

	f.Fuzz(func(t *testing.T, junk []byte, frameSel, maxScan, maxFalse uint8) {
		// Splice the junk over one of the four frames by rebuilding through the
		// deterministic frame splitter; a bad selector simply damages frame 0.
		_, starts := splitFrames(t, base)
		idx := int(frameSel) % (len(starts) - 1)
		damaged := make([]byte, 0, len(base)+len(junk))
		damaged = append(damaged, base[:starts[idx]]...)
		damaged = append(damaged, junk...)
		damaged = append(damaged, base[starts[idx+1]:]...)

		// Bounds of 1..256 bytes and 1..255 false syncs keep every exit reachable.
		cfg := ResyncConfig{
			MaxScanBytes:  int64(maxScan) + 1,
			MaxFalseSyncs: int(maxFalse) + 1,
		}
		dec, err := NewDecoder(bytes.NewReader(damaged), SkipMD5Verification(), WithResync(cfg, func(ResyncReport) {}))
		if err != nil {
			return
		}
		out, rerr := io.ReadAll(dec)
		if rerr == nil {
			// A fully recovered decode must not produce more PCM than the undamaged
			// source: skipped frames only remove samples.
			if full, _, ferr := DecodeInterleaved(bytes.NewReader(base), SkipMD5Verification()); ferr == nil && len(out) > len(full) {
				t.Fatalf("recovered %d bytes > original %d", len(out), len(full))
			}
			return
		}
		// Every failure must wrap one of the documented sentinels or an I/O error,
		// never a bare panic type or an unwrapped string.
		switch {
		case errors.Is(rerr, flac.ErrResyncLimit),
			errors.Is(rerr, flac.ErrTruncatedStream),
			errors.Is(rerr, flac.ErrCRCMismatch),
			errors.Is(rerr, flac.ErrSampleOutOfRange),
			errors.Is(rerr, io.ErrUnexpectedEOF),
			errors.Is(rerr, io.ErrNoProgress):
		default:
			t.Fatalf("unexpected error type: %v", rerr)
		}
	})
}
