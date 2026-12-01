package pcm

import (
	"bytes"
	"context"
	"os/exec"
	"testing"
	"time"

	"github.com/tphakala/go-flac/internal/bitio"
	"github.com/tphakala/go-flac/internal/frame"
	"github.com/tphakala/go-flac/internal/meta"
)

// TestEncodeCrossValidateFFmpeg decodes our encoder's output with ffmpeg and
// asserts the PCM matches the source exactly. It covers both fixed and adaptive
// framing: ffmpeg (libavcodec) accepts variable-blocksize streams and verifies the
// STREAMINFO MD5 and per-frame CRCs, so a mismatch in frame numbering, block
// sizes, or the MD5 would surface here. It skips when ffmpeg is unavailable.
//
// Byte-exact comparison is done only for 16-bit configs (s16le output needs no
// conversion); other depths still exercise ffmpeg's structural validation, and
// the byte-exact PCM check for every depth is covered by the in-process decoder
// round-trip tests. Skips when ffmpeg is unavailable.
func TestEncodeCrossValidateFFmpeg(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found; skipping ffmpeg cross-validation")
	}
	cfgs := []Config{
		{SampleRate: 44100, BitDepth: 16, Channels: 2, CompressionLevel: 5},
		{SampleRate: 44100, BitDepth: 16, Channels: 2, CompressionLevel: 5, BlockSizeMode: BlockSizeAdaptive},
		{SampleRate: 48000, BitDepth: 16, Channels: 1, CompressionLevel: 3, BlockSizeMode: BlockSizeAdaptive},
		{SampleRate: 48000, BitDepth: 24, Channels: 1, CompressionLevel: 3, BlockSizeMode: BlockSizeAdaptive},
	}
	for _, cfg := range cfgs {
		// A length that ends mid-frame exercises the short final block in both modes.
		pcmBytes := genPCM(cfg, 4096+999)
		out := encodeToFile(t, cfg, pcmBytes)

		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		cmd := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-i", out, "-f", "s16le", "-acodec", "pcm_s16le", "-")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		raw, runErr := cmd.Output()
		cancel()
		if runErr != nil {
			t.Fatalf("cfg %+v: ffmpeg decode failed: %v: %s", cfg, runErr, stderr.String())
		}
		if cfg.BitDepth != 16 {
			// Structural validation only: ffmpeg would convert the sample format here.
			continue
		}
		if !bytes.Equal(raw, pcmBytes) {
			t.Fatalf("cfg %+v: ffmpeg-decoded PCM differs from source (%d vs %d bytes)", cfg, len(raw), len(pcmBytes))
		}
	}
}

// TestAdaptiveMixedFrameLengths asserts the adaptive encoder on the mixed fixture
// actually emits both 1024- and 4096-sample frames (not just relabels a fixed
// stream). It decodes the frame headers with our own parser, so it needs no
// external tool. It is the in-process counterpart to a size comparison and proves
// the per-frame decision changes across the silence/step/noise boundaries.
func TestAdaptiveMixedFrameLengths(t *testing.T) {
	cfg := adaptiveCfg(2)
	mix := mixPCM(cfg.Channels, cfg.BitDepth)
	var sb seekBuffer
	enc, err := NewEncoder(&sb, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enc.Write(mix); err != nil {
		t.Fatal(err)
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	seen := map[int]int{}
	br := bitio.NewReader(bytes.NewReader(sb.Bytes()))
	sm, err := meta.ReadMetadata(br)
	if err != nil {
		t.Fatal(err)
	}
	for {
		var fr frame.Frame
		if err := frame.Decode(br, sm.Info, &fr); err != nil {
			break
		}
		seen[fr.BlockSize]++
		if fr.BlockSize != MinAdaptiveBlockSize && fr.BlockSize != MaxAdaptiveBlockSize {
			// Only the final frame may be a short tail.
			if seen[fr.BlockSize] > 1 {
				t.Fatalf("unexpected intermediate block size %d (seen %v)", fr.BlockSize, seen)
			}
		}
	}
	if seen[MinAdaptiveBlockSize] == 0 || seen[MaxAdaptiveBlockSize] == 0 {
		t.Fatalf("block size histogram = %v, want both %d and %d", seen, MinAdaptiveBlockSize, MaxAdaptiveBlockSize)
	}
	t.Logf("block size histogram: %v", seen)
}

// TestEncodeCrossValidateLibFLAC encodes PCM with our encoder, then asserts the
// reference flac binary both verifies the stream (flac -t) and decodes it back to
// the exact source PCM (flac -d). Skips when flac is unavailable.
func TestEncodeCrossValidateLibFLAC(t *testing.T) {
	flacBin, err := exec.LookPath("flac")
	if err != nil {
		t.Skip("flac binary not found; skipping encode cross-validation")
	}
	cfgs := []Config{
		{SampleRate: 44100, BitDepth: 16, Channels: 2, CompressionLevel: 2},
		{SampleRate: 44100, BitDepth: 16, Channels: 1, CompressionLevel: 0},
		{SampleRate: 48000, BitDepth: 24, Channels: 2, CompressionLevel: 8},
		{SampleRate: 8000, BitDepth: 8, Channels: 1, CompressionLevel: 5},
		// Adaptive (variable-blocksize) framing: the reference binary must accept the
		// variable frame headers and decode to the same PCM.
		{SampleRate: 44100, BitDepth: 16, Channels: 2, CompressionLevel: 5, BlockSizeMode: BlockSizeAdaptive},
		{SampleRate: 48000, BitDepth: 24, Channels: 1, CompressionLevel: 3, BlockSizeMode: BlockSizeAdaptive},
	}
	for _, cfg := range cfgs {
		pcmBytes := genPCM(cfg, 4096+999) // a full frame plus a short final frame
		path := encodeToFile(t, cfg, pcmBytes)

		// flac -t validates sync, CRC-8/16, MD5, and decodability.
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		tcmd := exec.CommandContext(ctx, flacBin, "-t", "--silent", path)
		var terr bytes.Buffer
		tcmd.Stderr = &terr
		runErr := tcmd.Run()
		cancel()
		if runErr != nil {
			t.Fatalf("cfg %+v: flac -t failed: %v: %s", cfg, runErr, terr.String())
		}

		// flac -d to raw, little-endian signed, must equal the source PCM.
		ctx2, cancel2 := context.WithTimeout(t.Context(), 30*time.Second)
		dcmd := exec.CommandContext(ctx2, flacBin, "-d", "--silent", "--force-raw-format",
			"--endian=little", "--sign=signed", "-c", path)
		var derr bytes.Buffer
		dcmd.Stderr = &derr
		ref, outErr := dcmd.Output()
		cancel2()
		if outErr != nil {
			t.Fatalf("cfg %+v: flac -d failed: %v: %s", cfg, outErr, derr.String())
		}
		if !bytes.Equal(ref, pcmBytes) {
			t.Fatalf("cfg %+v: flac decoded %d bytes != source %d", cfg, len(ref), len(pcmBytes))
		}
	}
}
