package frame

import (
	"bytes"
	"testing"

	flac "github.com/tphakala/go-flac"
	"github.com/tphakala/go-flac/internal/bitio"
	"github.com/tphakala/go-flac/internal/crc"
)

// writeVarFrameHeader writes a variable-blocksize frame header: the blocking bit
// is 1 and the coded number is the absolute first-sample index (not a frame
// number). It mirrors writeFrameHeader apart from those two fields.
//
//nolint:dupl // intentional: the variable header must track writeFrameHeader field by field, differing only in the blocking bit and coded number
func writeVarFrameHeader(bw *bitio.Writer, blockSize, chCode, sampleRate, bitDepth int, firstSample uint64) {
	start := len(bw.Bytes())
	bw.WriteBits(syncCode, 14)
	bw.WriteBits(0, 1) // reserved
	bw.WriteBits(1, 1) // blocking strategy: variable
	bsCode, bsExtN, bsExtV := blockSizeCode(blockSize)
	srCode, srExtN, srExtV := sampleRateCode(sampleRate)
	bw.WriteBits(uint64(bsCode), 4)
	bw.WriteBits(uint64(srCode), 4)
	bw.WriteBits(uint64(chCode), 4)
	bw.WriteBits(uint64(bitDepthCode(bitDepth)), 3)
	bw.WriteBits(0, 1) // reserved
	writeUTF8(bw, firstSample)
	if bsExtN > 0 {
		bw.WriteBits(uint64(bsExtV), uint(bsExtN))
	}
	if srExtN > 0 {
		bw.WriteBits(uint64(srExtV), uint(srExtN))
	}
	hdr := bw.Bytes()[start:]
	bw.WriteBits(uint64(crc.Checksum8(hdr)), 8)
}

// encodeVarFrame encodes one variable-blocksize frame with the given absolute
// first-sample number, reusing the fixed-blocksize subframe machinery.
func encodeVarFrame(t *testing.T, si flac.StreamInfo, ch [][]int32, firstSample uint64) []byte {
	t.Helper()
	bw := bitio.NewWriter()
	bs := len(ch[0])
	bw.Grow(frameByteBound(len(ch), bs, si.BitDepth))
	writeVarFrameHeader(bw, bs, len(ch)-1, si.SampleRate, si.BitDepth, firstSample)
	ws := NewWorkspace(bs, len(ch), 0) // LPC order 0 keeps the body deterministic
	for c := range ch {
		plan := planSubframe(ws, 0, ch[c], si.BitDepth, Params{}, nil)
		writeSubframe(bw, ws, ch[c], si.BitDepth, &plan, Params{})
	}
	finishFrame(bw)
	return bytes.Clone(bw.Bytes())
}

func rampChannels(block, nch, offset int) [][]int32 {
	ch := make([][]int32, nch)
	for c := range ch {
		ch[c] = make([]int32, block)
		for i := range block {
			ch[c][i] = int32(offset + i + c)
		}
	}
	return ch
}

// TestResyncVariableBlockSize proves the resync primitives (FindNextFrame plus
// the frame's coded number) recover a variable-blocksize successor and expose its
// absolute first-sample index, which is what pcm.ResyncReport.FirstSample reports
// for a variable stream. The encoder never emits variable frames, so the stream is
// built here by hand.
func TestResyncVariableBlockSize(t *testing.T) {
	si := flac.StreamInfo{SampleRate: 44100, Channels: 1, BitDepth: 16}
	// Two variable blocks of different lengths: 100 samples then 50 samples.
	f0 := encodeVarFrame(t, si, rampChannels(100, 1, 0), 0)
	f1 := encodeVarFrame(t, si, rampChannels(50, 1, 100), 100)
	// Sanity: a freshly encoded variable frame decodes on its own.
	var seed Frame
	var seedR bitio.Reader
	if _, _, res := FindNextFrame(&seedR, f0, si, &seed); res != FrameFound || !seed.VariableBlockSize {
		t.Fatalf("seed variable frame decode: res=%v var=%v", res, seed.VariableBlockSize)
	}

	// Damage the first frame and place a false sync in the junk, then frame 1.
	junk := []byte{0xFF, 0xF8, 0x42, 0x43, 0x44}
	damaged := make([]byte, 0, len(junk)+len(f1))
	damaged = append(damaged, junk...)
	damaged = append(damaged, f1...)

	var fr Frame
	var r bitio.Reader
	start, consumed, res := FindNextFrame(&r, damaged, si, &fr)
	if res != FrameFound {
		t.Fatalf("res = %v, want FrameFound", res)
	}
	if !fr.VariableBlockSize {
		t.Fatal("recovered frame must report VariableBlockSize")
	}
	if fr.Number != 100 {
		t.Fatalf("coded first sample = %d, want 100", fr.Number)
	}
	if fr.BlockSize != 50 {
		t.Fatalf("block size = %d, want 50", fr.BlockSize)
	}
	if start != len(junk) || consumed != len(f1) {
		t.Fatalf("start=%d consumed=%d, want %d %d", start, consumed, len(junk), len(f1))
	}
}

// TestResyncVariableTruncatedCandidate confirms a variable-blocksize candidate cut
// off mid-frame reports FrameTruncated rather than a false sync, so the pcm scan
// refills instead of skipping it.
func TestResyncVariableTruncatedCandidate(t *testing.T) {
	si := flac.StreamInfo{SampleRate: 44100, Channels: 1, BitDepth: 16}
	f0 := encodeVarFrame(t, si, rampChannels(100, 1, 0), 0)
	var fr Frame
	var r bitio.Reader
	_, _, res := FindNextFrame(&r, f0[:len(f0)-4], si, &fr)
	if res != FrameTruncated {
		t.Fatalf("res = %v, want FrameTruncated", res)
	}
	// A byte stream with no frame at all reports not-found, never an infinite scan.
	_, _, res = FindNextFrame(&r, []byte{0x01, 0x02, 0x03}, si, &fr)
	if res != FrameNotFound {
		t.Fatalf("res = %v, want FrameNotFound", res)
	}
}
