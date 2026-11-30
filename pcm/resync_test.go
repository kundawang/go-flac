package pcm

import (
	"bytes"
	"errors"
	"io"
	"testing"

	flac "github.com/tphakala/go-flac"
	"github.com/tphakala/go-flac/internal/bitio"
	"github.com/tphakala/go-flac/internal/frame"
	"github.com/tphakala/go-flac/internal/meta"
)

// splitFrames decodes the audio region of a valid FLAC stream into its individual
// frames, returning the metadata length and the byte offsets of each frame start
// (the last entry is one past the final frame). It uses the same frame finder the
// seek probe uses, so the offsets are CRC-verified frame boundaries.
func splitFrames(t *testing.T, data []byte) (metaLen int, starts []int) {
	t.Helper()
	br := bitio.NewReader(bytes.NewReader(data))
	sm, err := meta.ReadMetadata(br)
	if err != nil {
		t.Fatal(err)
	}
	metaLen = int(br.BytesRead())
	off := metaLen
	var fr frame.Frame
	var r bitio.Reader
	starts = append(starts, off)
	for off < len(data) {
		s, consumed, res := frame.FindNextFrame(&r, data[off:], sm.Info, &fr)
		if res != frame.FrameFound {
			break
		}
		off += s + consumed
		starts = append(starts, off)
	}
	return metaLen, starts
}

// corruptBetween rebuilds a stream as metadata + frames[:n] + junk + frames[n:],
// so the junk lands inside what was frame n and the decoder must skip it to reach
// frame n+1. The junk deliberately opens with several sync-looking pairs.
func corruptBetween(data []byte, metaLen int, starts []int, n int, junk []byte) []byte {
	out := make([]byte, 0, len(data)+len(junk))
	out = append(out, data[:starts[n]]...)
	out = append(out, junk...)
	out = append(out, data[starts[n+1]:]...)
	return out
}

func TestResyncRecoversAndReports(t *testing.T) {
	// 3 fixed-blocksize frames (2 x 4096 + short final), stereo 16-bit ramp.
	data, total := encodeRamp(t, 2, 16, 2*4096+100)
	metaLen, starts := splitFrames(t, data)
	if len(starts) != 4 { // 3 frame starts + one-past-end
		t.Fatalf("got %d frame boundaries, want 4", len(starts))
	}
	// Replace the middle frame with same-length junk that opens with a false sync.
	// Equal length keeps the surviving frame's offset identical to the original, so
	// the report offsets are exactly predictable.
	damaged := spliceDamage(t, data, starts, 0xA0, 1)

	var reports []ResyncReport
	dec, err := NewDecoder(bytes.NewReader(damaged), WithResync(ResyncConfig{}, func(rep ResyncReport) {
		reports = append(reports, rep)
	}))
	if err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(dec)
	if err != nil {
		t.Fatalf("resync decode: %v", err)
	}

	// Exactly one recovery, naming frame 1 as failed and frame 2 as recovered. The
	// report offsets are relative to the audio region (metadata excluded), and the
	// equal-length splice leaves frame 2 at its original offset.
	if len(reports) != 1 {
		t.Fatalf("got %d reports, want 1", len(reports))
	}
	rep := reports[0]
	if rep.RecoveredFrameOffset != int64(starts[2]-metaLen) {
		t.Fatalf("RecoveredFrameOffset=%d want %d", rep.RecoveredFrameOffset, starts[2]-metaLen)
	}
	if rep.FailedFrameOffset != int64(starts[1]-metaLen) {
		t.Fatalf("FailedFrameOffset=%d want %d", rep.FailedFrameOffset, starts[1]-metaLen)
	}
	// The junk is the same length as the damaged frame, so skipped bytes equal the
	// frame length exactly.
	if rep.SkippedBytes != rep.RecoveredFrameOffset-rep.FailedFrameOffset || rep.SkippedBytes <= 0 {
		t.Fatalf("SkippedBytes=%d inconsistent", rep.SkippedBytes)
	}
	if rep.FirstSample != 2*4096 {
		t.Fatalf("FirstSample=%d want %d", rep.FirstSample, 2*4096)
	}
	// FalseSyncs counts only sync candidates the forward scan itself rejects; the
	// damaged frame's own header is consumed by the failing decode rather than
	// re-scanned, so it is not counted here. False-sync accounting is pinned
	// deterministically by TestResyncFalseSyncLimit, where every rejected pair is in
	// the scan window.
	_ = rep.FalseSyncs

	// The output keeps frame 0 (delivered before the gap) then resumes at frame 2,
	// so it equals the original decode with frame 1's samples excised. Frame 2 is
	// the short final block of 100 samples; the ramp value equals its inter-channel
	// index, making the comparison exact.
	wantFull, _, err := DecodeInterleaved(bytes.NewReader(data), SkipMD5Verification())
	if err != nil {
		t.Fatal(err)
	}
	oneFrame := 4096 * 2 * 2 // one full block: 4096 samples * 2 channels * 2 bytes
	frame2Bytes := 2 * oneFrame
	wantTail := make([]byte, 0, oneFrame+(len(wantFull)-frame2Bytes))
	wantTail = append(wantTail, wantFull[:oneFrame]...)    // frame 0
	wantTail = append(wantTail, wantFull[frame2Bytes:]...) // frame 2 (frame 1 excised)
	if !bytes.Equal(out, wantTail) {
		t.Fatalf("recovered %d bytes, want %d", len(out), len(wantTail))
	}
	// The first delivered inter-channel sample is index 0 (frame 0), and the first
	// sample after the gap is index 2*4096, channel 0 value 8192.
	if len(out) <= oneFrame {
		t.Fatal("no post-recovery output")
	}
	v0 := int32(int16(uint16(out[0]) | uint16(out[1])<<8))
	if v0 != 0 {
		t.Fatalf("first sample ch0 = %d, want 0", v0)
	}
	vg := int32(int16(uint16(out[oneFrame]) | uint16(out[oneFrame+1])<<8))
	if vg != int32(2*4096) {
		t.Fatalf("first post-gap sample ch0 = %d, want %d", vg, 2*4096)
	}
	_ = total
}

func TestResyncStrictDefaultUnchanged(t *testing.T) {
	data, _ := encodeRamp(t, 2, 16, 2*4096+100)
	metaLen, starts := splitFrames(t, data)
	junk := []byte{0xFF, 0xF8, 0xAA, 0xBB, 0xCC}
	damaged := corruptBetween(data, metaLen, starts, 1, junk)

	// No WithResync: the damaged frame ends the decode with a real error, never
	// silent recovery.
	dec, err := NewDecoder(bytes.NewReader(damaged))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(dec); err == nil {
		t.Fatal("strict decoder must fail on a damaged frame, got nil")
	}
}

func TestResyncTruncatedTailDeterministic(t *testing.T) {
	data, _ := encodeRamp(t, 1, 16, 2*4096)
	_, starts := splitFrames(t, data)
	// Replace the final frame with a junk frame start and cut the stream there:
	// there is no successor, and the source physically ends mid-candidate.
	damaged := append(bytes.Clone(data[:starts[1]]), 0xFF, 0xF8, 0x11, 0x22, 0x33)
	dec, err := NewDecoder(bytes.NewReader(damaged), WithResync(ResyncConfig{}, nil))
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadAll(dec)
	if !errors.Is(err, flac.ErrTruncatedStream) {
		t.Fatalf("err=%v, want ErrTruncatedStream", err)
	}
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("err=%v, want it to wrap io.ErrUnexpectedEOF", err)
	}
}

func TestResyncNoSuccessorAtCleanEnd(t *testing.T) {
	data, _ := encodeRamp(t, 1, 16, 2*4096)
	_, starts := splitFrames(t, data)
	// Damage the final frame with junk that holds no sync pair at all, then a clean
	// end: no truncated candidate, so the verdict is the plain truncation sentinel.
	damaged := append(bytes.Clone(data[:starts[1]]), 0x01, 0x02, 0x03, 0x04, 0x05)
	dec, err := NewDecoder(bytes.NewReader(damaged), WithResync(ResyncConfig{}, nil))
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadAll(dec)
	if !errors.Is(err, flac.ErrTruncatedStream) {
		t.Fatalf("err=%v, want ErrTruncatedStream", err)
	}
}

func TestResyncScanByteLimit(t *testing.T) {
	data, _ := encodeRamp(t, 1, 16, 2*4096+100)
	metaLen, starts := splitFrames(t, data)
	// Junk longer than the tiny scan budget, so the successor frame is out of reach.
	junk := make([]byte, 64) // zero-filled, no sync word inside the scan budget
	damaged := corruptBetween(data, metaLen, starts, 1, junk)
	dec, err := NewDecoder(bytes.NewReader(damaged), WithResync(ResyncConfig{MaxScanBytes: 16}, nil))
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadAll(dec)
	if !errors.Is(err, flac.ErrResyncLimit) {
		t.Fatalf("err=%v, want ErrResyncLimit", err)
	}
}

func TestResyncFalseSyncLimit(t *testing.T) {
	data, _ := encodeRamp(t, 1, 16, 2*4096+100)
	metaLen, starts := splitFrames(t, data)
	// Many distinct sync-looking pairs; none decodes to a valid frame.
	junk := make([]byte, 0, 3*20)
	for i := range 20 {
		junk = append(junk, 0xFF, 0xF8, byte(i))
	}
	damaged := corruptBetween(data, metaLen, starts, 1, junk)
	dec, err := NewDecoder(bytes.NewReader(damaged), WithResync(ResyncConfig{MaxFalseSyncs: 3}, nil))
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadAll(dec)
	if !errors.Is(err, flac.ErrResyncLimit) {
		t.Fatalf("err=%v, want ErrResyncLimit", err)
	}
}

func TestResyncNegativeConfigRejected(t *testing.T) {
	data, _ := encodeRamp(t, 1, 16, 4096)
	if _, err := NewDecoder(bytes.NewReader(data), WithResync(ResyncConfig{MaxScanBytes: -1}, nil)); !errors.Is(err, flac.ErrUnsupported) {
		t.Fatalf("negative MaxScanBytes: err=%v, want ErrUnsupported", err)
	}
	if _, err := NewDecoder(bytes.NewReader(data), WithResync(ResyncConfig{MaxFalseSyncs: -2}, nil)); !errors.Is(err, flac.ErrUnsupported) {
		t.Fatalf("negative MaxFalseSyncs: err=%v, want ErrUnsupported", err)
	}
}

func TestResyncOnNonSeekableSource(t *testing.T) {
	// The network-recording case: the source exposes only io.Reader, so recovery
	// cannot rewind and must reuse the decoder's buffered bytes.
	data, _ := encodeRamp(t, 2, 16, 2*4096+100)
	_, starts := splitFrames(t, data)
	damaged := spliceDamage(t, data, starts, 0x77, 1)

	var rep ResyncReport
	dec, err := NewDecoder(readerOnly{bytes.NewReader(damaged)}, WithResync(ResyncConfig{}, func(r ResyncReport) { rep = r }))
	if err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(dec)
	if err != nil {
		t.Fatalf("non-seekable resync: %v", err)
	}
	if rep.FirstSample != 2*4096 {
		t.Fatalf("FirstSample=%d want %d", rep.FirstSample, 2*4096)
	}
	// Output keeps frame 0 then resumes at frame 2; compare against the original
	// decode with frame 1 excised, proving no source rewind was needed.
	wantFull, _, derr := DecodeInterleaved(bytes.NewReader(data), SkipMD5Verification())
	if derr != nil {
		t.Fatal(derr)
	}
	oneFrame := 4096 * 2 * 2
	frame2Bytes := 2 * oneFrame
	wantTail := make([]byte, 0, oneFrame+(len(wantFull)-frame2Bytes))
	wantTail = append(wantTail, wantFull[:oneFrame]...)
	wantTail = append(wantTail, wantFull[frame2Bytes:]...)
	if !bytes.Equal(out, wantTail) {
		t.Fatal("non-seekable recovered PCM differs from frame0+frame2 of the original")
	}
}

// spliceDamage replaces the frames at the given zero-based indices with junk of
// the same byte length as each frame, so the surviving frames stay byte-identical
// and every subsequent offset remains valid.
func spliceDamage(t *testing.T, data []byte, starts []int, junkByte byte, damageIdx ...int) []byte {
	t.Helper()
	drop := make(map[int]bool)
	for _, idx := range damageIdx {
		drop[idx] = true
	}
	out := make([]byte, 0, len(data))
	out = append(out, data[:starts[0]]...) // metadata
	for f := range len(starts) - 1 {
		if drop[f] {
			junk := bytes.Repeat([]byte{junkByte}, starts[f+1]-starts[f])
			// Give the junk a sync-looking opening so it exercises false-sync handling.
			if len(junk) >= 2 {
				junk[0], junk[1] = 0xFF, 0xF8
			}
			out = append(out, junk...)
			continue
		}
		out = append(out, data[starts[f]:starts[f+1]]...)
	}
	return out
}

func TestResyncMultipleGaps(t *testing.T) {
	// Four frames; damage frame 1 and the final frame 3. The first gap recovers to
	// frame 2, the second gap has no successor and ends with ErrTruncatedStream,
	// proving the second resync chains correctly and still delivers frame 2's PCM.
	data, _ := encodeRamp(t, 1, 16, 4*4096)
	_, starts := splitFrames(t, data)
	if len(starts) != 5 {
		t.Fatalf("got %d boundaries, want 5", len(starts))
	}
	damaged := spliceDamage(t, data, starts, 0x5A, 1, 3)

	var reports []ResyncReport
	dec, err := NewDecoder(bytes.NewReader(damaged), WithResync(ResyncConfig{}, func(r ResyncReport) {
		reports = append(reports, r)
	}))
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(dec)
	if !errors.Is(err, flac.ErrTruncatedStream) {
		t.Fatalf("end err=%v, want ErrTruncatedStream", err)
	}
	// One successful recovery (frame 2); the second gap ends the stream without one.
	if len(reports) != 1 {
		t.Fatalf("recoveries=%d want 1", len(reports))
	}
	if reports[0].FirstSample != 2*4096 {
		t.Fatalf("recovery FirstSample=%d want %d", reports[0].FirstSample, 2*4096)
	}
	// Frames 0 and 2 survive (4096 mono 16-bit samples each); frames 1 and 3 lost.
	if len(got) != 2*4096*2 {
		t.Fatalf("recovered %d PCM bytes, want %d", len(got), 2*4096*2)
	}
	// Frame 2's ramp begins at inter-channel index 2*4096, so its first sample is 8192.
	frame2Start := 4096 * 2 // PCM byte offset of frame 2
	v := int16(uint16(got[frame2Start]) | uint16(got[frame2Start+1])<<8)
	if int32(v) != 2*4096 {
		t.Fatalf("frame 2 first sample=%d want %d", v, 2*4096)
	}
}

func TestResyncResetClearsPolicy(t *testing.T) {
	data, _ := encodeRamp(t, 1, 16, 2*4096+100)
	_, starts := splitFrames(t, data)
	damaged := spliceDamage(t, data, starts, 0x55, 1)

	dec, err := NewDecoder(bytes.NewReader(damaged), WithResync(ResyncConfig{}, nil))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(dec); err != nil {
		t.Fatalf("resync enabled: %v", err)
	}
	// Reset onto the same damaged stream without the option: strict behaviour must
	// return, proving the policy is not remembered across Reset.
	if err := dec.Reset(bytes.NewReader(damaged)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(dec); err == nil {
		t.Fatal("strict behaviour must return after Reset without WithResync")
	}
}

func TestResyncStickyAfterBoundFailure(t *testing.T) {
	data, _ := encodeRamp(t, 1, 16, 2*4096+100)
	_, starts := splitFrames(t, data)
	junk := make([]byte, 64) // zero-filled, no sync word inside the scan budget
	damaged := corruptBetween(data, 0, starts, 1, junk)
	dec, err := NewDecoder(bytes.NewReader(damaged), WithResync(ResyncConfig{MaxScanBytes: 16}, nil))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(dec); !errors.Is(err, flac.ErrResyncLimit) {
		t.Fatalf("first read err=%v", err)
	}
	// The failure is sticky: a later Read reports the same error rather than
	// resuming from an indeterminate position.
	if _, err := dec.Read(make([]byte, 16)); !errors.Is(err, flac.ErrResyncLimit) {
		t.Fatalf("second read err=%v, want sticky ErrResyncLimit", err)
	}
}

func TestResyncAfterSeekKeepsAudioRelativeOffsets(t *testing.T) {
	// Seek into the stream, then hit a damaged frame: the resync report must still
	// express offsets relative to the audio region, not the seek landing offset.
	data, _ := encodeRamp(t, 1, 16, 4*4096)
	_, starts := splitFrames(t, data)
	damaged := spliceDamage(t, data, starts, 0x66, 2) // damage frame 2

	var rep ResyncReport
	dec, err := NewDecoder(bytes.NewReader(damaged), WithResync(ResyncConfig{}, func(r ResyncReport) { rep = r }))
	if err != nil {
		t.Fatal(err)
	}
	// Land in frame 0, then read forward into the damage and recovery.
	if _, err := dec.SeekToSample(0); err != nil {
		t.Fatalf("seek: %v", err)
	}
	if _, err := io.ReadAll(dec); err != nil {
		t.Fatalf("resync after seek: %v", err)
	}
	// Frame 2's audio-relative offset is unchanged by the equal-length splice.
	if rep.RecoveredFrameOffset != int64(starts[3]-starts[0]) {
		t.Fatalf("RecoveredFrameOffset=%d want %d", rep.RecoveredFrameOffset, starts[3]-starts[0])
	}
	if rep.FailedFrameOffset != int64(starts[2]-starts[0]) {
		t.Fatalf("FailedFrameOffset=%d want %d", rep.FailedFrameOffset, starts[2]-starts[0])
	}
	if rep.FirstSample != 3*4096 {
		t.Fatalf("FirstSample=%d want %d", rep.FirstSample, 3*4096)
	}
}
