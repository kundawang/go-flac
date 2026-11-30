package pcm

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"testing"

	flac "github.com/tphakala/go-flac"
	"github.com/tphakala/go-flac/internal/crc"
)

// The fixed sample set pinned by the channel-selection requirements: left channel
// [1, 2, 3], right channel [10, 20, 30], 16-bit, three inter-channel samples.
var (
	selectLeft  = []int32{1, 2, 3}
	selectRight = []int32{10, 20, 30}
)

// putSigned writes v as an n-bit two's-complement value, big-endian bit order as the
// FLAC frame body uses it. It is the write side of bitio.Reader.ReadSigned.
func putSigned(w *bitWriter, v int32, n uint) {
	w.put(uint64(uint32(v)), n)
}

// buildStereoStreamInfo is buildStreamInfo with totalSamples recorded (3) so the
// decoder's truncation and seek paths know the stream length. The MD5 stays zero,
// which skips MD5 verification for these hand-built streams.
func buildStereoStreamInfo() []byte {
	out := []byte("fLaC")
	out = append(out, 0x80, 0x00, 0x00, 0x22)
	body := make([]byte, 0, 34)
	put16 := func(v int) { body = append(body, byte(v>>8), byte(v)) }
	put24 := func(v int) { body = append(body, byte(v>>16), byte(v>>8), byte(v)) }
	put16(3)    // min block size
	put16(4096) // max block size
	put24(0)    // min frame size
	put24(0)    // max frame size
	var packed uint64
	packed = uint64(44100) << 44
	packed |= uint64(2-1) << 41 // 2 channels
	packed |= uint64(16-1) << 36
	packed |= 3 // total samples
	for i := 7; i >= 0; i-- {
		body = append(body, byte(packed>>(uint(i)*8)))
	}
	body = append(body, make([]byte, 16)...) // MD5 all zero
	return append(out, body...)
}

// buildStereoFrame builds a single-block (3 samples), 16-bit stereo frame from real
// left/right channels, coding it with the requested FLAC channel assignment:
// 1 independent, 8 left/side, 9 right/side or 10 mid/side. Both subframes are
// VERBATIM, so the coding is fully deterministic and independent of encoder mode
// selection. It lets the channel-selection tests prove that decorrelated streams are
// restored to real L/R before any selection happens.
func buildStereoFrame(t *testing.T, chAssign int, left, right []int32) []byte {
	t.Helper()
	const blockSize = 3
	// Frame header byte layout: sync (0xFFF8), then bsCode(4)|srCode(4),
	// chAssign(4)|bpsCode(3)|reserved(1), coded frame number, blocksize-1 (bsCode 7),
	// then CRC-8. srCode 0 = from STREAMINFO, bpsCode 0 = from STREAMINFO.
	hdrBody := []byte{
		0xFF, 0xF8,
		0x70,                      // bsCode 7 (16-bit blocksize-1 follows), srCode 0
		byte(chAssign) << 4,       // chAssign high nibble; bpsCode 0 and reserved 0
		0x00,                      // frame number 0 (single-byte coded number)
		0x00, byte(blockSize - 1), // 16-bit blocksize - 1
	}
	hdr := make([]byte, len(hdrBody)+1)
	copy(hdr, hdrBody)
	hdr[len(hdrBody)] = crc.Checksum8(hdrBody)

	w := &bitWriter{}
	verbatim := func(vals []int32, bits uint) {
		w.put(0, 1) // zero padding bit
		w.put(1, 6) // subframe type VERBATIM
		w.put(0, 1) // no wasted bits
		for _, v := range vals {
			putSigned(w, v, bits)
		}
	}
	switch chAssign {
	case 1: // independent channels
		verbatim(left, 16)
		verbatim(right, 16)
	case 8: // left/side: left at 16, side = left-right at 17
		side := make([]int32, len(left))
		for i := range left {
			side[i] = left[i] - right[i]
		}
		verbatim(left, 16)
		verbatim(side, 17)
	case 9: // right/side: side = left-right at 17, right at 16
		side := make([]int32, len(right))
		for i := range right {
			side[i] = left[i] - right[i]
		}
		verbatim(side, 17)
		verbatim(right, 16)
	case 10: // mid/side: mid = (left+right)>>1 at 16, side = left-right at 17
		mid := make([]int32, len(left))
		side := make([]int32, len(left))
		for i := range left {
			mid[i] = (left[i] + right[i]) >> 1
			side[i] = left[i] - right[i]
		}
		verbatim(mid, 16)
		verbatim(side, 17)
	default:
		t.Fatalf("unsupported test channel assignment %d", chAssign)
	}

	full := make([]byte, 0, len(hdr)+len(w.bytes())+2)
	full = append(full, hdr...)
	full = append(full, w.bytes()...)
	c16 := crc.Checksum16(full)
	return append(full, byte(c16>>8), byte(c16))
}

// buildStereoStream assembles STREAMINFO plus one decorrelated stereo frame.
func buildStereoStream(t *testing.T, chAssign int, left, right []int32) []byte {
	t.Helper()
	return append(buildStereoStreamInfo(), buildStereoFrame(t, chAssign, left, right)...)
}

// unpackInt16s decodes a little-endian int16 byte slice into signed values.
func unpackInt16s(b []byte) []int16 {
	out := make([]int16, len(b)/2)
	for i := range out {
		out[i] = int16(uint16(b[2*i]) | uint16(b[2*i+1])<<8)
	}
	return out
}

// TestWithChannelsFixedSamples is the requirements' core check, run for every stereo
// channel assignment including the three decorrelated codings: with L=[1,2,3] and
// R=[10,20,30], WithChannels(1, 0) must emit [R,L] and WithChannels(0) (and (1)) the
// selected mono channel, whatever coding the frame used.
func TestWithChannelsFixedSamples(t *testing.T) {
	for _, chAssign := range []int{1, 8, 9, 10} {
		name := map[int]string{1: "independent", 8: "left-side", 9: "right-side", 10: "mid-side"}[chAssign]
		t.Run(name, func(t *testing.T) {
			stream := buildStereoStream(t, chAssign, selectLeft, selectRight)

			// Sanity: the default decode restores the true L/R channels. For the
			// decorrelated codings this already exercises the inverse transforms.
			nat, err := NewDecoder(bytes.NewReader(stream))
			if err != nil {
				t.Fatalf("NewDecoder: %v", err)
			}
			if nat.OutputChannels() != 2 {
				t.Fatalf("OutputChannels() = %d, want 2 by default", nat.OutputChannels())
			}
			gotNative, err := io.ReadAll(nat)
			if err != nil {
				t.Fatalf("native decode (%s): %v", name, err)
			}
			wantNative := []int16{1, 10, 2, 20, 3, 30}
			if got := unpackInt16s(gotNative); !equalInt16(got, wantNative) {
				t.Fatalf("native decode (%s) = %v, want %v", name, got, wantNative)
			}

			// [right, left]: WithChannels(1, 0).
			swapped, err := NewDecoder(bytes.NewReader(stream), WithChannels(1, 0))
			if err != nil {
				t.Fatalf("WithChannels(1,0): %v", err)
			}
			if swapped.OutputChannels() != 2 {
				t.Fatalf("OutputChannels() = %d, want 2", swapped.OutputChannels())
			}
			gotSwap, err := io.ReadAll(swapped)
			if err != nil {
				t.Fatalf("swapped decode (%s): %v", name, err)
			}
			wantSwap := []int16{10, 1, 20, 2, 30, 3}
			if got := unpackInt16s(gotSwap); !equalInt16(got, wantSwap) {
				t.Fatalf("WithChannels(1,0) (%s) = %v, want %v", name, got, wantSwap)
			}

			// Mono: left only and right only.
			for _, tc := range []struct {
				idx  int
				want []int16
			}{{0, selectLeftAs16()}, {1, int32sTo16(selectRight)}} {
				d, err := NewDecoder(bytes.NewReader(stream), WithChannels(tc.idx))
				if err != nil {
					t.Fatalf("WithChannels(%d): %v", tc.idx, err)
				}
				if d.OutputChannels() != 1 {
					t.Fatalf("OutputChannels() = %d, want 1", d.OutputChannels())
				}
				got, err := io.ReadAll(d)
				if err != nil {
					t.Fatalf("mono decode (%s, ch %d): %v", name, tc.idx, err)
				}
				if len(got) != 3*2 {
					t.Fatalf("mono output = %d bytes, want %d", len(got), 3*2)
				}
				if gotVals := unpackInt16s(got); !equalInt16(gotVals, tc.want) {
					t.Fatalf("WithChannels(%d) (%s) = %v, want %v", tc.idx, name, gotVals, tc.want)
				}
			}
		})
	}
}

func selectLeftAs16() []int16 { return int32sTo16(selectLeft) }

func int32sTo16(in []int32) []int16 {
	out := make([]int16, len(in))
	for i, v := range in {
		out[i] = int16(v)
	}
	return out
}

func equalInt16(a, b []int16) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestWithChannelsReadWriteAndOneShotAgree pins requirement 1: Read (including short
// reads), WriteTo and DecodeInterleaved all emit the same selected, reordered,
// interleaved bytes, on a multi-frame stream so frame boundaries are crossed.
func TestWithChannelsReadWriteAndOneShotAgree(t *testing.T) {
	cfg := Config{SampleRate: 44100, BitDepth: 16, Channels: 3, CompressionLevel: 5}
	stream := makeStream(t, cfg, 9000)
	opts := []DecoderOption{WithChannels(2, 0, 2)} // duplicate index: source channels 2, 0, then 2 again

	d, err := NewDecoder(bytes.NewReader(stream), opts...)
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	if d.OutputChannels() != 3 || d.Info().Channels != 3 || d.OutputBitDepth() != 16 {
		t.Fatalf("output shape = %d ch / %d bit, info channels = %d", d.OutputChannels(), d.OutputBitDepth(), d.Info().Channels)
	}
	short := readOddChunks(t, mustReopen(t, stream, opts...), 7) // unaligned short Reads across frames

	var wt bytes.Buffer
	if _, err := mustReopen(t, stream, opts...).WriteTo(&wt); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	one, info, err := DecodeInterleaved(bytes.NewReader(stream), opts...)
	if err != nil {
		t.Fatalf("DecodeInterleaved: %v", err)
	}
	if !bytes.Equal(short, wt.Bytes()) || !bytes.Equal(short, one) {
		t.Fatalf("Read / WriteTo / DecodeInterleaved disagree: %d / %d / %d bytes", len(short), wt.Len(), len(one))
	}
	// The returned StreamInfo still describes the source, including its channel count.
	if info.Channels != 3 || info.BitDepth != 16 {
		t.Fatalf("one-shot info = %+v, want source 3ch/16bit", info)
	}
	// Length follows the selected channel count: 9000 inter-channel samples * 3 output
	// channels * 2 bytes.
	if want := 9000 * 3 * 2; len(one) != want {
		t.Fatalf("one-shot output = %d bytes, want %d", len(one), want)
	}
	// And the bytes are exactly the selected/reordered channels of a native decode.
	_, native := decodeAll(t, bytes.NewReader(stream))
	if !bytes.Equal(one, selectFromNative(native, 3, 2, []int{2, 0, 2})) {
		t.Fatal("selected output is not the [2,0,2] reorder of the native interleaved PCM")
	}
}

// mustReopen builds a fresh decoder over stream with opts.
func mustReopen(t *testing.T, stream []byte, opts ...DecoderOption) *Decoder {
	t.Helper()
	d, err := NewDecoder(bytes.NewReader(stream), opts...)
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	return d
}

// selectFromNative reorders native interleaved PCM (sourceCh channels, 16-bit)
// following mapping, returning the exact bytes the decoder should emit.
func selectFromNative(native []byte, sourceCh int, bytesPS int, mapping []int) []byte {
	samples := len(native) / (sourceCh * bytesPS)
	out := make([]byte, samples*len(mapping)*bytesPS)
	for i := range samples {
		for k, ch := range mapping {
			srcOff := (i*sourceCh + ch) * bytesPS
			dstOff := (i*len(mapping) + k) * bytesPS
			copy(out[dstOff:dstOff+bytesPS], native[srcOff:srcOff+bytesPS])
		}
	}
	return out
}

// TestWithChannelsDefaultIsByteIdentical pins the default path: without WithChannels
// every output is byte-identical to a plain decoder, across shapes and bit depths.
func TestWithChannelsDefaultIsByteIdentical(t *testing.T) {
	for _, cfg := range []Config{
		{SampleRate: 44100, BitDepth: 16, Channels: 1, CompressionLevel: 5},
		{SampleRate: 44100, BitDepth: 16, Channels: 2, CompressionLevel: 2},
		{SampleRate: 48000, BitDepth: 24, Channels: 4, CompressionLevel: 8},
		{SampleRate: 44100, BitDepth: 8, Channels: 8, CompressionLevel: 3},
	} {
		stream := makeStream(t, cfg, 6000)
		_, want := decodeAll(t, bytes.NewReader(stream))
		d, err := NewDecoder(bytes.NewReader(stream))
		if err != nil {
			t.Fatalf("NewDecoder: %v", err)
		}
		if d.OutputChannels() != cfg.Channels {
			t.Fatalf("%dch: OutputChannels() = %d, want %d", cfg.Channels, d.OutputChannels(), cfg.Channels)
		}
		got, err := io.ReadAll(d)
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("%dch/%dbit default decode changed bytes", cfg.Channels, cfg.BitDepth)
		}
	}
}

// TestWithChannelsDuplicatesAndReorders checks repeated indices and arbitrary orders
// against an oracle built from a native decode, including a 2-channel source expanded
// to 8 output slots (the FLAC maximum).
func TestWithChannelsDuplicatesAndReorders(t *testing.T) {
	cfg := Config{SampleRate: 44100, BitDepth: 24, Channels: 2, CompressionLevel: 5}
	stream := makeStream(t, cfg, 7000)
	_, native := decodeAll(t, bytes.NewReader(stream))
	cases := [][]int{
		{0, 0},
		{1, 1},
		{1, 0},
		{0, 1, 0, 1, 1, 0, 0, 1}, // 8 entries, all duplicates
	}
	for _, mapping := range cases {
		t.Run(fmt.Sprintf("map%v", mapping), func(t *testing.T) {
			got := decodeOpts(t, stream, WithChannels(mapping...))
			want := selectFromNative(native, 2, 3, mapping)
			if !bytes.Equal(got, want) {
				t.Fatalf("mapping %v: got %d bytes, want %d byte-identical", mapping, len(got), len(want))
			}
		})
	}
}

// TestWithChannelsInvalid exercises every rejection path and the poisoned-decoder
// contract, mirroring TestWithConvertToInvalid.
func TestWithChannelsInvalid(t *testing.T) {
	cfg := Config{SampleRate: 44100, BitDepth: 16, Channels: 2, CompressionLevel: 5}
	stream := makeStream(t, cfg, 6000)
	bad := [][]int{
		nil,
		{},
		{-1},
		{0, -1},
		{2},    // out of range for a 2-channel stream
		{0, 2}, // second index out of range
		{1, 9},
	}
	for _, idx := range bad {
		d, err := NewDecoder(bytes.NewReader(stream), WithChannels(idx...))
		if d != nil {
			t.Errorf("WithChannels(%v): decoder = %v, want nil", idx, d)
		}
		if !errors.Is(err, flac.ErrInvalidChannels) {
			t.Errorf("WithChannels(%v): err = %v, want ErrInvalidChannels", idx, err)
		} else if !bytes.Contains([]byte(err.Error()), []byte("WithChannels")) {
			t.Errorf("WithChannels(%v): error %q does not name WithChannels", idx, err)
		}
	}
	// More than 8 indices is rejected even though each individual index is valid here.
	mono := makeStream(t, Config{SampleRate: 44100, BitDepth: 16, Channels: 1}, 6000)
	if _, err := NewDecoder(bytes.NewReader(mono), WithChannels(0, 0, 0, 0, 0, 0, 0, 0, 0)); !errors.Is(err, flac.ErrInvalidChannels) {
		t.Fatalf("9-entry WithChannels: err = %v, want ErrInvalidChannels", err)
	}

	// The same failures poison Reset and leave the decoder recoverable, with Info zeroed.
	d, err := NewDecoder(bytes.NewReader(stream))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, d); err != nil {
		t.Fatal(err)
	}
	rerr := d.Reset(bytes.NewReader(stream), WithChannels(7))
	if !errors.Is(rerr, flac.ErrInvalidChannels) {
		t.Fatalf("Reset err = %v, want ErrInvalidChannels", rerr)
	}
	if d.Info() != (flac.StreamInfo{}) || d.OutputChannels() != 0 || d.OutputBitDepth() != 0 {
		t.Fatalf("after failed Reset: info=%+v outCh=%d outBits=%d; want zeroed", d.Info(), d.OutputChannels(), d.OutputBitDepth())
	}
	if _, err := d.Read(make([]byte, 8)); !errors.Is(err, flac.ErrInvalidChannels) {
		t.Fatalf("Read after failed Reset = %v, want the sticky Reset error", err)
	}
	if _, err := d.SeekToSample(0); err == nil {
		t.Fatal("SeekToSample(0) on a poisoned decoder must not revive it")
	}
	if err := d.Reset(bytes.NewReader(stream)); err != nil {
		t.Fatalf("recovery Reset: %v", err)
	}
	if d.OutputChannels() != 2 {
		t.Fatalf("after recovery OutputChannels() = %d, want 2", d.OutputChannels())
	}
	if _, err := io.Copy(io.Discard, d); err != nil {
		t.Fatalf("decode after recovery: %v", err)
	}

	if _, _, err := DecodeInterleaved(bytes.NewReader(stream), WithChannels(3)); !errors.Is(err, flac.ErrInvalidChannels) {
		t.Fatalf("DecodeInterleaved(WithChannels(3)): err = %v, want ErrInvalidChannels", err)
	}
}

// TestWithChannelsNotRememberedAcrossReset pins that, like WithConvertTo, the option
// applies per NewDecoder/Reset call: a later Reset without it restores all-channel
// output, and a Reset with a different mapping honors the new one.
func TestWithChannelsNotRememberedAcrossReset(t *testing.T) {
	cfg := Config{SampleRate: 44100, BitDepth: 16, Channels: 2, CompressionLevel: 5}
	stream := makeStream(t, cfg, 9000)
	_, native := decodeAll(t, bytes.NewReader(stream))

	d, err := NewDecoder(bytes.NewReader(stream), WithChannels(1))
	if err != nil {
		t.Fatal(err)
	}
	if d.OutputChannels() != 1 {
		t.Fatalf("OutputChannels() = %d, want 1", d.OutputChannels())
	}
	if _, err := io.Copy(io.Discard, d); err != nil {
		t.Fatal(err)
	}

	// Reset without the option: full stereo again.
	if err := d.Reset(bytes.NewReader(stream)); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if d.OutputChannels() != 2 {
		t.Fatalf("after plain Reset OutputChannels() = %d, want 2", d.OutputChannels())
	}
	got, err := io.ReadAll(d)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, native) {
		t.Fatal("plain Reset did not restore all-channel output")
	}

	// Reset with another mapping: it takes effect.
	if err := d.Reset(bytes.NewReader(stream), WithChannels(1, 0)); err != nil {
		t.Fatalf("Reset(mapping): %v", err)
	}
	if d.OutputChannels() != 2 {
		t.Fatalf("OutputChannels() = %d, want 2", d.OutputChannels())
	}
	got, err = io.ReadAll(d)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, selectFromNative(native, 2, 2, []int{1, 0})) {
		t.Fatal("Reset mapping was not honored")
	}
}

// TestWithChannelsDefensiveCopy proves the decoder keeps its own copy of the index
// slice: mutating the caller's slice after construction cannot change the mapping.
func TestWithChannelsDefensiveCopy(t *testing.T) {
	cfg := Config{SampleRate: 44100, BitDepth: 16, Channels: 2, CompressionLevel: 5}
	stream := makeStream(t, cfg, 4096)
	idx := []int{1, 0}
	d, err := NewDecoder(bytes.NewReader(stream), WithChannels(idx...))
	if err != nil {
		t.Fatal(err)
	}
	idx[0], idx[1] = 0, 0 // mutate after construction
	got, err := io.ReadAll(d)
	if err != nil {
		t.Fatal(err)
	}
	_, native := decodeAll(t, bytes.NewReader(stream))
	if !bytes.Equal(got, selectFromNative(native, 2, 2, []int{1, 0})) {
		t.Fatal("decoder output followed a post-construction mutation of the index slice")
	}
}

// TestWithChannelsSeek checks sample-accurate seeking with a selection active: after
// SeekToSample the selected, reordered tail must match a fresh decoder's tail, and a
// seek past the end still yields a clean EOF with zero bytes.
func TestWithChannelsSeek(t *testing.T) {
	const block = encoderBlockSize
	cfg := Config{SampleRate: 44100, BitDepth: 16, Channels: 2, CompressionLevel: 5}
	total := 3*block + 123
	stream := makeStream(t, cfg, total)
	_, native := decodeAll(t, bytes.NewReader(stream))
	mapping := []int{1, 0}
	selected := selectFromNative(native, 2, 2, mapping)

	open := func() *Decoder {
		d, err := NewDecoder(bytes.NewReader(stream), WithChannels(mapping...))
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	for _, tg := range []int{0, 1, block - 1, block, block + 1, total - 1} {
		d := open()
		landed, err := d.SeekToSample(int64(tg))
		if err != nil || landed != int64(tg) {
			t.Fatalf("SeekToSample(%d) = %d, %v", tg, landed, err)
		}
		got, err := io.ReadAll(d)
		if err != nil {
			t.Fatalf("read after seek %d: %v", tg, err)
		}
		want := selected[tg*2*2:] // 2 output channels * 2 bytes per inter-channel sample
		if !bytes.Equal(got, want) {
			t.Fatalf("seek %d: got %d bytes, want %d byte-identical tail", tg, len(got), len(want))
		}
	}
	// Past end: EOF, no selected bytes.
	d := open()
	if landed, err := d.SeekToSample(int64(total) + 5); err != nil || landed != int64(total) {
		t.Fatalf("past-end seek = %d, %v; want %d, nil", landed, err, total)
	}
	if n, err := d.Read(make([]byte, 16)); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("read past end = (%d, %v), want (0, EOF)", n, err)
	}
	// Backward seek after a partial read still lands exactly.
	d = open()
	if _, err := d.SeekToSample(block + 10); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(d, make([]byte, 50*2*2)); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SeekToSample(5); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(d)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, selected[5*2*2:]) {
		t.Fatal("output after backward seek differs from the selected tail")
	}
}

// TestWithChannelsShortReads verifies odd-sized reads drain frame-packed selections
// without losing or duplicating bytes, including reads smaller than one output sample.
func TestWithChannelsShortReads(t *testing.T) {
	stream := buildStereoStream(t, 10, selectLeft, selectRight) // mid/side, one 3-sample frame
	for _, chunk := range []int{1, 2, 3, 5, 7} {
		d, err := NewDecoder(bytes.NewReader(stream), WithChannels(1, 0))
		if err != nil {
			t.Fatal(err)
		}
		got := readOddChunks(t, d, chunk)
		want := []int16{10, 1, 20, 2, 30, 3}
		if vals := unpackInt16s(got); !equalInt16(vals, want) {
			t.Fatalf("chunk=%d: got %v, want %v", chunk, vals, want)
		}
	}
}

// TestWithChannelsComposesWithConvertTo checks the two options together: the
// selection applies to converted samples, at the output width, with the converted
// output length and a result equal to converting then selecting from a native decode.
func TestWithChannelsComposesWithConvertTo(t *testing.T) {
	for _, tc := range []struct {
		src, dst, ch int
	}{
		{16, 32, 2},
		{24, 16, 3},
		{12, 8, 2},
		{8, 24, 2},
	} {
		t.Run(fmt.Sprintf("%dto%d/%dch", tc.src, tc.dst, tc.ch), func(t *testing.T) {
			stream, vals := convStream(t, tc.src, tc.ch, 6000)
			mapping := []int{tc.ch - 1, 0}
			if tc.ch == 1 {
				mapping = []int{0}
			}
			d, err := NewDecoder(bytes.NewReader(stream), WithConvertTo(tc.dst), WithChannels(mapping...))
			if err != nil {
				t.Fatal(err)
			}
			if d.OutputBitDepth() != tc.dst || d.OutputChannels() != len(mapping) ||
				d.Info().BitDepth != tc.src || d.Info().Channels != tc.ch {
				t.Fatalf("reported shape: out %dbit/%dch, info %dbit/%dch", d.OutputBitDepth(), d.OutputChannels(), d.Info().BitDepth, d.Info().Channels)
			}
			got, err := io.ReadAll(d)
			if err != nil {
				t.Fatal(err)
			}
			// Oracle: convert every native sample, then reorder.
			converted := make([]int32, len(vals))
			for i, v := range vals {
				converted[i] = refConvert(v, tc.src, tc.dst)
			}
			oracle := make([]int32, 0, 6000*len(mapping))
			for i := range 6000 {
				for _, ch := range mapping {
					oracle = append(oracle, converted[i*tc.ch+ch])
				}
			}
			if gotVals := unpackLE(got, (tc.dst+7)/8); !equalInt32(gotVals, oracle) {
				t.Fatalf("converted+selected output mismatches oracle (got %d samples, want %d)", len(gotVals), len(oracle))
			}
			if want := 6000 * len(mapping) * ((tc.dst + 7) / 8); len(got) != want {
				t.Fatalf("output %d bytes, want %d", len(got), want)
			}
		})
	}
}

func equalInt32(a, b []int32) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestWithChannelsMD5VerifiedOnNativeSamples pins requirement 2's MD5 behavior: the
// signature still covers the full native all-channel PCM, so a corrupted STREAMINFO
// MD5 is detected even when only one channel is emitted, and SkipMD5Verification
// keeps the identical selected output.
func TestWithChannelsMD5VerifiedOnNativeSamples(t *testing.T) {
	cfg := Config{SampleRate: 44100, BitDepth: 16, Channels: 2, CompressionLevel: 5}
	stream := makeStream(t, cfg, 6000) // EncodeInterleaved writes a real nonzero MD5
	good := decodeOpts(t, stream, WithChannels(0))

	bad := corruptMD5(stream)
	d, err := NewDecoder(bytes.NewReader(bad), WithChannels(0))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, d); !errors.Is(err, flac.ErrMD5Mismatch) {
		t.Fatalf("corrupt MD5 with mono selection: err = %v, want ErrMD5Mismatch", err)
	}
	skipped := decodeOpts(t, bad, WithChannels(0), SkipMD5Verification())
	if !bytes.Equal(skipped, good) {
		t.Fatal("skip-MD5 selected output differs from the good stream's selected output")
	}
	// And under WithConvertTo too: hashing stays on the native samples.
	d2, err := NewDecoder(bytes.NewReader(bad), WithChannels(1, 0), WithConvertTo(24))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, d2); !errors.Is(err, flac.ErrMD5Mismatch) {
		t.Fatalf("corrupt MD5 with selection+conversion: err = %v, want ErrMD5Mismatch", err)
	}
}

// TestWithChannelsOneShotLimit checks the byte ceiling against selected output:
// selecting fewer channels fits more inter-channel samples under the same limit.
func TestWithChannelsOneShotLimit(t *testing.T) {
	cfg := Config{SampleRate: 44100, BitDepth: 16, Channels: 2, CompressionLevel: 5}
	stream := makeStream(t, cfg, 6000)
	full := decodeOpts(t, stream)
	mono := decodeOpts(t, stream, WithChannels(0))
	if len(mono) != len(full)/2 {
		t.Fatalf("mono output %d bytes, want half of %d", len(mono), len(full))
	}
	// A limit between mono and stereo output sizes: mono fits, stereo does not.
	if _, _, err := DecodeInterleavedLimit(bytes.NewReader(stream), len(mono), WithChannels(0)); err != nil {
		t.Fatalf("mono decode within limit: %v", err)
	}
	if _, _, err := DecodeInterleavedLimit(bytes.NewReader(stream), len(mono), WithChannels(1, 0)); !errors.Is(err, ErrDecodeLimit) {
		t.Fatalf("stereo decode at mono-sized limit: err = %v, want ErrDecodeLimit", err)
	}
}

// TestWithChannelsMultiChannelMapping uses an 8-channel stream to cover mappings on
// the maximum channel count, including picking interior channels in reverse order.
func TestWithChannelsMultiChannelMapping(t *testing.T) {
	cfg := Config{SampleRate: 44100, BitDepth: 16, Channels: 8, CompressionLevel: 3}
	stream := makeStream(t, cfg, 5000)
	_, native := decodeAll(t, bytes.NewReader(stream))
	for _, mapping := range [][]int{
		{7, 6, 5, 4, 3, 2, 1, 0},
		{3},
		{0, 7},
		{2, 2, 4},
	} {
		got := decodeOpts(t, stream, WithChannels(mapping...))
		want := selectFromNative(native, 8, 2, mapping)
		if !bytes.Equal(got, want) {
			t.Fatalf("mapping %v mismatch (%d vs %d bytes)", mapping, len(got), len(want))
		}
	}
}

// TestWithChannelsSteadyStateAllocs is the memory-bound guard: once the decoder's
// packed-PCM buffer is warmed, selecting/reordering channels must add no per-frame
// allocation, mirroring the WithConvertTo allocation contract. A regression that
// re-allocated per frame would push this above the plain-decode baseline.
func TestWithChannelsSteadyStateAllocs(t *testing.T) {
	cfg := Config{SampleRate: 44100, BitDepth: 16, Channels: 4, CompressionLevel: 5}
	stream := makeStream(t, cfg, 12000)
	measure := func(opts ...DecoderOption) float64 {
		d, err := NewDecoder(bytes.NewReader(stream), opts...)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, d); err != nil {
			t.Fatal(err)
		}
		sr := bytes.NewReader(stream)
		return testing.AllocsPerRun(30, func() {
			sr.Reset(stream)
			if err := d.Reset(sr, opts...); err != nil {
				t.Fatalf("Reset: %v", err)
			}
			if _, err := io.Copy(io.Discard, d); err != nil {
				t.Fatalf("decode: %v", err)
			}
		})
	}
	base := measure()
	sel := measure(WithChannels(3, 1, 3, 0))
	t.Logf("Reset-and-decode: baseline %.1f allocs/op, channel-selected %.1f", base, sel)
	if sel > base {
		t.Fatalf("channel-selected decode allocates %.0f/op, %.0f/op without it", sel, base)
	}
}

// fuzzMappings covers representative selections, including duplicates and reorders.
var fuzzMappings = [][]int{
	{0},
	{1},
	{1, 0},
	{0, 0},
	{2, 0, 1},
	{7, 6, 5, 4, 3, 2, 1, 0},
}

// TestWithChannelsTruncationStillDetected pins requirement 2's truncation semantics
// with a selection active: both an inter-frame cut (zero-MD5 stream) and a mid-frame
// cut must surface the same errors as a full-channel decode, since the selection only
// changes packing after the frame is decoded.
func TestWithChannelsTruncationStillDetected(t *testing.T) {
	// Inter-frame truncation: keep metadata plus the first two of three frames.
	data, _ := encodeRamp(t, 2, 16, 3*4096)
	zeroStreamInfoMD5(data)
	cut := truncateAtFrameBoundary(t, data, 2)
	dec, err := NewDecoder(bytes.NewReader(cut), WithChannels(0))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, dec); !errors.Is(err, flac.ErrTruncatedStream) {
		t.Fatalf("inter-frame cut with mono selection: err = %v, want ErrTruncatedStream", err)
	}

	// Mid-frame truncation: chop into the last frame's body, swapped output.
	data2, _ := encodeRamp(t, 2, 16, 2*4096)
	zeroStreamInfoMD5(data2)
	dec2, err := NewDecoder(bytes.NewReader(data2[:len(data2)-5]), WithChannels(1, 0))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, dec2); !errors.Is(err, flac.ErrTruncatedStream) || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("mid-frame cut: err = %v, want ErrTruncatedStream wrapping ErrUnexpectedEOF", err)
	}
}

// FuzzDecodeWithChannels mirrors FuzzDecodeConvert for the selection path: arbitrary
// bytes may fail construction or decoding, but must never panic, and every byte the
// decoder does emit must form whole inter-channel samples at the selected channel
// count and output width.
func FuzzDecodeWithChannels(f *testing.F) {
	base, _ := buildRamp(2, 16, 4096*3+50)
	for sel := range uint8(len(fuzzMappings)) {
		f.Add(base, sel)
	}
	f.Fuzz(func(t *testing.T, data []byte, sel uint8) {
		mapping := fuzzMappings[int(sel)%len(fuzzMappings)]
		d, err := NewDecoder(bytes.NewReader(data), WithChannels(mapping...))
		if err != nil {
			return // an invalid option for this stream's shape is a clean rejection
		}
		var buf bytes.Buffer
		_, _ = d.WriteTo(&buf) // a decode error is fine; a panic is not
		frameBytes := d.OutputChannels() * ((d.OutputBitDepth() + 7) / 8)
		if frameBytes > 0 && buf.Len()%frameBytes != 0 {
			t.Fatalf("output length %d is not a whole number of %d-byte inter-channel samples", buf.Len(), frameBytes)
		}
	})
}
