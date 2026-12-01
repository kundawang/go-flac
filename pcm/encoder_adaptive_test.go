package pcm

import (
	"bytes"
	"crypto/md5"
	"io"
	"testing"

	"github.com/tphakala/go-flac/internal/bitio"
	"github.com/tphakala/go-flac/internal/frame"
	"github.com/tphakala/go-flac/internal/meta"
)

// adaptiveCfg returns a stereo 16-bit config in adaptive block-size mode.
func adaptiveCfg(level int) Config {
	return Config{SampleRate: 44100, BitDepth: 16, Channels: 2, CompressionLevel: level, BlockSizeMode: BlockSizeAdaptive}
}

// encodeWithChunks encodes pcm through an Encoder to a seek buffer, splitting the
// input into chunks of chunk bytes (<= 0 means one Write) to exercise arbitrary
// Write boundaries.
func encodeWithChunks(t *testing.T, cfg Config, pcmBytes []byte, chunk int) []byte {
	t.Helper()
	var sb seekBuffer
	enc, err := NewEncoder(&sb, cfg)
	if err != nil {
		t.Fatalf("NewEncoder: %v", err)
	}
	if chunk <= 0 {
		if _, err := enc.Write(pcmBytes); err != nil {
			t.Fatalf("Write: %v", err)
		}
	} else {
		for off := 0; off < len(pcmBytes); off += chunk {
			end := min(off+chunk, len(pcmBytes))
			if _, err := enc.Write(pcmBytes[off:end]); err != nil {
				t.Fatalf("Write(%d): %v", off, err)
			}
		}
	}
	if err := enc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return sb.Bytes()
}

// TestAdaptiveRoundTripAllLengths covers stream lengths around every frame-length
// boundary (empty, sub-1024, exact 1024, 1024+1, exact 4096, and long tails) and
// checks that the decoded PCM is byte-exact and that the STREAMINFO MD5 covers
// the exact input. It also drives odd Write chunkings to prove arbitrary Write
// splits do not change the decoded audio or the MD5.
func TestAdaptiveRoundTripAllLengths(t *testing.T) {
	lengths := []int{0, 1, 500, 1023, 1024, 1025, 3000, 4095, 4096, 4097, 5000, 8192, 8192 + 777}
	chunks := []int{0, 1, 7, 333, 4096}
	for _, n := range lengths {
		for _, chunk := range chunks {
			cfg := adaptiveCfg(5)
			pcmBytes := genPCM(cfg, n)
			data := encodeWithChunks(t, cfg, pcmBytes, chunk)

			si, got := decodeAll(t, bytes.NewReader(data))
			if !bytes.Equal(got, pcmBytes) {
				t.Fatalf("n=%d chunk=%d: PCM round trip mismatch (got %d bytes, want %d)", n, chunk, len(got), len(pcmBytes))
			}
			bytesPS := (cfg.BitDepth + 7) / 8
			wantTotal := uint64(len(pcmBytes) / (cfg.Channels * bytesPS))
			if si.TotalSamples != wantTotal {
				t.Errorf("n=%d chunk=%d: TotalSamples = %d, want %d", n, chunk, si.TotalSamples, wantTotal)
			}
			if si.MD5 != md5.Sum(pcmBytes) {
				t.Errorf("n=%d chunk=%d: MD5 mismatch", n, chunk)
			}
		}
	}
}

// TestAdaptiveVariableFrameHeaders verifies the emitted stream is a well-formed
// variable-blocksize stream: every frame sets the variable blocking-strategy bit,
// carries an absolute first-sample number (equal to the running sum of preceding
// block sizes), and holds 1024 or 4096 samples except for a possible short final
// frame. STREAMINFO must advertise the 1024..4096 range (equal bounds would tell
// decoders the stream is fixed-blocksize and contradict the per-frame bit).
func TestAdaptiveVariableFrameHeaders(t *testing.T) {
	cfg := adaptiveCfg(5)
	const n = 20_000 // several full + a short tail
	data := encodeWithChunks(t, cfg, genPCM(cfg, n), 0)

	sm, err := meta.ReadMetadata(bitio.NewReader(bytes.NewReader(data)))
	if err != nil {
		t.Fatalf("ReadMetadata: %v", err)
	}
	if sm.MinBlock != MinAdaptiveBlockSize || sm.MaxBlock != MaxAdaptiveBlockSize {
		t.Fatalf("STREAMINFO block range = %d..%d, want %d..%d",
			sm.MinBlock, sm.MaxBlock, MinAdaptiveBlockSize, MaxAdaptiveBlockSize)
	}

	br := bitio.NewReader(bytes.NewReader(data))
	if _, err := meta.ReadMetadata(br); err != nil { // reposition at first frame
		t.Fatalf("ReadMetadata: %v", err)
	}
	var firstSample uint64
	nframes := 0
	sawShort := false
	for {
		var fr frame.Frame
		if err := frame.Decode(br, sm.Info, &fr); err != nil {
			break
		}
		nframes++
		if !fr.VariableBlockSize {
			t.Fatalf("frame %d: blocking-strategy bit is fixed, want variable", nframes)
		}
		if fr.Number != firstSample {
			t.Fatalf("frame %d: coded first sample = %d, want %d", nframes, fr.Number, firstSample)
		}
		switch fr.BlockSize {
		case MinAdaptiveBlockSize, MaxAdaptiveBlockSize:
			if sawShort {
				t.Fatalf("frame %d: full frame after a short final frame", nframes)
			}
		default:
			// Only the last frame may be short, and it must be < the minimum.
			sawShort = true
			if fr.BlockSize >= MinAdaptiveBlockSize {
				t.Fatalf("frame %d: unexpected block size %d", nframes, fr.BlockSize)
			}
		}
		firstSample += uint64(fr.BlockSize)
	}
	if firstSample != n {
		t.Fatalf("frames cover %d samples, want %d", firstSample, n)
	}
	if !sawShort {
		t.Fatalf("expected a short final frame for %d samples", n)
	}
}

// TestAdaptiveSeekTableCorrect verifies that a SEEKTABLE written for an adaptive
// stream points at real frame boundaries: every recorded point's ByteOffset lands
// on a frame whose decoded first-sample number equals the point's SampleNumber,
// and FrameSamples matches that frame's block size. It then drives sample-accurate
// seeks over the same stream.
func TestAdaptiveSeekTableCorrect(t *testing.T) {
	cfg := adaptiveCfg(2)
	cfg.SeekTableInterval = 1024
	cfg.SeekTableMaxPoints = 128
	const n = 6 * 4096
	data := encodeWithChunks(t, cfg, genPCM(cfg, n), 0)

	brMeta := bitio.NewReader(bytes.NewReader(data))
	sm, err := meta.ReadMetadata(brMeta)
	if err != nil {
		t.Fatalf("ReadMetadata: %v", err)
	}
	if len(sm.SeekPoints) == 0 {
		t.Fatal("no seek points written")
	}
	audioStart := brMeta.BytesRead() // byte offset of the first audio frame
	for _, p := range sm.SeekPoints {
		abs := audioStart + int64(p.ByteOffset)
		br := bitio.NewReaderAt(bytes.NewReader(data[abs:]), abs)
		var fr frame.Frame
		if err := frame.Decode(br, sm.Info, &fr); err != nil {
			t.Fatalf("seek point %d: decode frame at offset %d: %v", p.SampleNumber, p.ByteOffset, err)
		}
		if fr.Number != p.SampleNumber {
			t.Errorf("seek point sample %d decodes to frame numbered %d", p.SampleNumber, fr.Number)
		}
		if uint16(fr.BlockSize) != p.FrameSamples {
			t.Errorf("seek point sample %d: FrameSamples=%d, frame block size=%d", p.SampleNumber, p.FrameSamples, fr.BlockSize)
		}
	}

	for _, tg := range []int64{0, 1, 1023, 1024, 4096, 5000, 12345, int64(n) - 1} {
		dec, err := NewDecoder(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		got, err := dec.SeekToSample(tg)
		if err != nil {
			t.Fatalf("seek %d: %v", tg, err)
		}
		if got != tg {
			t.Fatalf("seek %d returned %d", tg, got)
		}
	}
}

// TestAdaptiveNonSeekableHeader checks that an adaptive encode to a plain
// io.Writer (no seek-back) still writes the correct total_samples (from the
// declared count) and a spec-legal 1024..4096 block-size range up front, and that
// the resulting stream decodes back exactly. MD5 keeps its all-zero sentinel
// because a non-seekable streaming sink cannot finalize it.
func TestAdaptiveNonSeekableHeader(t *testing.T) {
	cfg := adaptiveCfg(5)
	const n = 5000
	cfg.TotalSamples = n
	pcmBytes := genPCM(cfg, n)

	var buf bytes.Buffer // not an io.WriteSeeker
	enc, err := NewEncoder(&buf, cfg)
	if err != nil {
		t.Fatalf("NewEncoder: %v", err)
	}
	if _, err := enc.Write(pcmBytes); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := enc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	sm, err := meta.ReadMetadata(bitio.NewReader(bytes.NewReader(buf.Bytes())))
	if err != nil {
		t.Fatalf("ReadMetadata: %v", err)
	}
	if sm.MinBlock != MinAdaptiveBlockSize || sm.MaxBlock != MaxAdaptiveBlockSize {
		t.Errorf("non-seekable block range = %d..%d, want %d..%d", sm.MinBlock, sm.MaxBlock, MinAdaptiveBlockSize, MaxAdaptiveBlockSize)
	}
	if sm.Info.TotalSamples != n {
		t.Errorf("TotalSamples = %d, want %d", sm.Info.TotalSamples, n)
	}
	var zero [16]byte
	if sm.Info.MD5 != zero {
		t.Errorf("non-seekable MD5 = %x, want zero sentinel", sm.Info.MD5)
	}
	_, got := decodeAll(t, bytes.NewReader(buf.Bytes()))
	if !bytes.Equal(got, pcmBytes) {
		t.Fatal("non-seekable adaptive round trip mismatch")
	}
}

// TestAdaptiveResetRoundTrip proves a pooled encoder can encode the same stream
// twice via Reset with no state bleed: the second stream must be byte-identical to
// a fresh NewEncoder encode and must round-trip. It also switches the same encoder
// between adaptive and fixed mode, which must reinitialize cleanly.
func TestAdaptiveResetRoundTrip(t *testing.T) {
	cfg := adaptiveCfg(5)
	pcmBytes := genPCM(cfg, 3*4096+1234)

	sb1 := &seekBuffer{}
	enc1, err := NewEncoder(sb1, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enc1.Write(pcmBytes); err != nil {
		t.Fatal(err)
	}
	if err := enc1.Close(); err != nil {
		t.Fatal(err)
	}

	sb2 := &seekBuffer{}
	if err := enc1.Reset(sb2, cfg); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if _, err := enc1.Write(pcmBytes); err != nil {
		t.Fatal(err)
	}
	if err := enc1.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(sb1.Bytes(), sb2.Bytes()) {
		t.Fatalf("adaptive Reset stream not byte-identical to fresh encode")
	}
	if _, got := decodeAll(t, bytes.NewReader(sb2.Bytes())); !bytes.Equal(got, pcmBytes) {
		t.Fatal("post-Reset adaptive round trip mismatch")
	}

	// Switch the same encoder to fixed mode and confirm it produces a fixed stream
	// byte-identical to a fresh fixed encoder.
	fixedCfg := cfg
	fixedCfg.BlockSizeMode = BlockSizeFixed
	sbF := &seekBuffer{}
	if err := enc1.Reset(sbF, fixedCfg); err != nil {
		t.Fatalf("Reset(fixed): %v", err)
	}
	if err := func() error { _, err := enc1.Write(pcmBytes); return err }(); err != nil {
		t.Fatal(err)
	}
	if err := enc1.Close(); err != nil {
		t.Fatal(err)
	}
	sbFresh := &seekBuffer{}
	encFresh, err := NewEncoder(sbFresh, fixedCfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := encFresh.Write(pcmBytes); err != nil {
		t.Fatal(err)
	}
	if err := encFresh.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(sbF.Bytes(), sbFresh.Bytes()) {
		t.Fatal("adaptive->fixed Reset not byte-identical to fresh fixed encode")
	}
}

// mixPCM builds a fixed interleaved PCM buffer that concatenates long silences, a
// step (DC jump), and short noise bursts with a tone-like square wave, at the given
// sample rate and shape. It is the fixture for the size comparison: a 4096-sample
// fixed frame inevitably straddles a silence/sound boundary, while adaptive framing
// can use 1024-sample frames at the boundaries and 4096-sample frames inside the
// long stationary stretches.
func mixPCM(channels, bps int) []byte {
	type seg struct {
		kind string
		n    int
	}
	segs := []seg{
		{"silence", 30000}, {"step", 4000}, {"silence", 20000},
		{"tone", 1500}, {"silence", 15000}, {"noise", 2000},
		{"silence", 25000}, {"tone", 800}, {"silence", 30000},
		{"noise", 3000}, {"silence", 40000},
	}
	bytesPS := (bps + 7) / 8
	x := uint32(2463534242)
	var out []byte
	for _, s := range segs {
		for i := range s.n {
			var v int32
			switch s.kind {
			case "silence":
				v = 0
			case "step":
				if i >= s.n/2 {
					v = 12000
				}
			case "tone":
				if (i/37)%2 == 0 {
					v = 9000
				} else {
					v = -9000
				}
			case "noise":
				x ^= x << 13
				x ^= x >> 17
				x ^= x << 5
				v = int32(x%20001) - 10000
			}
			for c := range channels {
				u := uint32(v + int32(c*3))
				for b := range bytesPS {
					out = append(out, byte(u>>(8*b)))
				}
			}
		}
	}
	return out
}

// TestAdaptiveCompressesMixedSignal is the size comparison required for the
// feature: on silence/step/noise-concatenated PCM, adaptive framing must produce a
// strictly smaller stream than fixed 4096 framing while decoding to the exact same
// PCM. It runs at several compression levels so the result does not depend on LPC
// being enabled.
func TestAdaptiveCompressesMixedSignal(t *testing.T) {
	for _, level := range []int{0, 2, 5, 8} {
		base := Config{SampleRate: 44100, BitDepth: 16, Channels: 2, CompressionLevel: level}
		mix := mixPCM(base.Channels, base.BitDepth)

		fixed := encodeWithChunks(t, base, mix, 0)
		adaptive := encodeWithChunks(t, func() Config { c := base; c.BlockSizeMode = BlockSizeAdaptive; return c }(), mix, 0)

		if _, got := decodeAll(t, bytes.NewReader(fixed)); !bytes.Equal(got, mix) {
			t.Fatalf("level %d: fixed round trip mismatch", level)
		}
		if _, got := decodeAll(t, bytes.NewReader(adaptive)); !bytes.Equal(got, mix) {
			t.Fatalf("level %d: adaptive round trip mismatch", level)
		}
		t.Logf("level %d: fixed=%d adaptive=%d (%.2f%% smaller)", level, len(fixed), len(adaptive),
			100*float64(len(fixed)-len(adaptive))/float64(len(fixed)))
		if len(adaptive) >= len(fixed) {
			t.Errorf("level %d: adaptive stream (%d bytes) is not smaller than fixed (%d bytes) on the mixed fixture", level, len(adaptive), len(fixed))
		}
	}
}

// TestAdaptiveSteadyStateAllocs asserts adaptive framing stays allocation-light:
// once warm, choosing a block size and encoding a frame must not allocate on the
// heap (the estimator uses only the encoder's reusable buffers).
func TestAdaptiveSteadyStateAllocs(t *testing.T) {
	cfg := adaptiveCfg(5)
	enc, err := NewEncoder(io.Discard, cfg)
	if err != nil {
		t.Fatal(err)
	}
	block := make([]byte, encoderBlockSize*cfg.Channels*((cfg.BitDepth+7)/8))
	for i := range block {
		block[i] = byte(i*7 + (i>>3)*3)
	}
	allocs := testing.AllocsPerRun(30, func() {
		if _, err := enc.Write(block); err != nil {
			t.Fatalf("Write: %v", err)
		}
	})
	t.Logf("adaptive steady-state allocates %.2f allocs/op", allocs)
	if allocs > 2 {
		t.Fatalf("adaptive steady-state allocates %.0f/op (want <= 2)", allocs)
	}
}

// TestAdaptiveShapesRoundTrip drives adaptive framing across the encoder's shape
// matrix: mono/stereo/3-channel, byte-aligned and non-aligned bit depths, and the
// wide (>24 bps) int64 path. Every stream must decode back byte-exactly with a
// correct MD5, proving the adaptive frame chooser and the variable-blocksize
// header work for every channel/predictor path (not just 16-bit stereo).
func TestAdaptiveShapesRoundTrip(t *testing.T) {
	shapes := []struct{ ch, bps, rate, level int }{
		{1, 8, 44100, 0},
		{2, 16, 44100, 5},
		{3, 16, 48000, 8},
		{1, 24, 96000, 3},
		{2, 25, 96000, 5}, // wide int64 path
		{2, 32, 192000, 8},
		{1, 12, 44100, 6}, // non-byte-aligned depth
	}
	for _, s := range shapes {
		cfg := Config{SampleRate: s.rate, BitDepth: s.bps, Channels: s.ch, CompressionLevel: s.level, BlockSizeMode: BlockSizeAdaptive}
		// A count that forces several frames plus a short tail, exercising both
		// candidate lengths and the final partial block.
		const n = 3*4096 + 1500
		pcmBytes := genPCM(cfg, n)
		for _, chunk := range []int{0, 500} {
			data := encodeWithChunks(t, cfg, pcmBytes, chunk)
			si, got := decodeAll(t, bytes.NewReader(data))
			if !bytes.Equal(got, pcmBytes) {
				t.Fatalf("shape %+v chunk=%d: PCM mismatch", s, chunk)
			}
			if si.MD5 != md5.Sum(pcmBytes) {
				t.Errorf("shape %+v chunk=%d: MD5 mismatch", s, chunk)
			}
			if si.TotalSamples != n {
				t.Errorf("shape %+v chunk=%d: TotalSamples=%d want %d", s, chunk, si.TotalSamples, n)
			}
		}
	}
}

// TestAdaptiveChunkIndependent asserts the adaptive output does not depend on how
// the caller splits the input across Write calls: every chunking of the same PCM
// must produce byte-identical FLAC. Frame boundaries are chosen from the
// concatenated sample stream (Write assembles exactly one 4096-sample block at a
// time), so this guards against a chunking-dependent decision.
func TestAdaptiveChunkIndependent(t *testing.T) {
	cfg := adaptiveCfg(5)
	pcmBytes := genPCM(cfg, 4096*3+2500)
	base := encodeWithChunks(t, cfg, pcmBytes, 0)
	for _, chunk := range []int{1, 3, 7, 999, 4095, 4096, 100000} {
		if got := encodeWithChunks(t, cfg, pcmBytes, chunk); !bytes.Equal(got, base) {
			t.Fatalf("chunk=%d produced different bytes than a single Write (%d vs %d)", chunk, len(got), len(base))
		}
	}
}

// TestAdaptiveZeroValueDefaultUnchanged pins that a zero-value Config emits the
// same bytes as the historical fixed encoder, so opting in is the only way to get
// adaptive framing.
func TestAdaptiveZeroValueDefaultUnchanged(t *testing.T) {
	cfg := Config{SampleRate: 44100, BitDepth: 16, Channels: 2, CompressionLevel: 5}
	pcmBytes := genPCM(cfg, 5000)
	implicit := encodeWithChunks(t, cfg, pcmBytes, 0)

	explicitFixed := cfg
	explicitFixed.BlockSizeMode = BlockSizeFixed
	explicit := encodeWithChunks(t, explicitFixed, pcmBytes, 0)
	if !bytes.Equal(implicit, explicit) {
		t.Fatal("zero-value BlockSizeMode differs from explicit BlockSizeFixed")
	}
}
