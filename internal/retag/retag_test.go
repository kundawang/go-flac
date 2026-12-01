package retag

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

// blockHeaderAt decodes the 4-byte metadata block header at off and returns the
// absolute offset just past the block.
func blockHeaderAt(t *testing.T, stream []byte, off int) (last bool, btype, length, next int) {
	t.Helper()
	if off+4 > len(stream) {
		t.Fatalf("metadata header overrun at %d", off)
	}
	last = stream[off]&0x80 != 0
	btype = int(stream[off] & 0x7F)
	length = int(stream[off+1])<<16 | int(stream[off+2])<<8 | int(stream[off+3])
	next = off + 4 + length
	return last, btype, length, next
}

// walkBlocks returns (type, last, body) for every metadata block in order.
func walkBlocks(t *testing.T, stream []byte) []struct {
	btype  int
	last   bool
	body   []byte
	header []byte
} {
	t.Helper()
	if string(stream[:4]) != "fLaC" {
		t.Fatalf("missing fLaC marker")
	}
	var out []struct {
		btype  int
		last   bool
		body   []byte
		header []byte
	}
	off := 4
	for {
		last, btype, length, next := blockHeaderAt(t, stream, off)
		if next > len(stream) {
			t.Fatalf("block %d overruns stream: off=%d length=%d len=%d", btype, off, length, len(stream))
		}
		out = append(out, struct {
			btype  int
			last   bool
			body   []byte
			header []byte
		}{btype, last, stream[off+4 : next], stream[off : off+4]})
		off = next
		if last {
			break
		}
	}
	return out
}

const (
	appBlockType = 2  // APPLICATION
	padBlockType = 1  // PADDING
	unkBlockType = 42 // unregistered but legal block type
)

// streamInfoBlock builds a minimal 34-byte STREAMINFO body (44.1 kHz stereo 16-bit,
// 16 samples, zero MD5) plus its header.
func streamInfoBlock(last bool) []byte {
	body := make([]byte, 34)
	// min/max block size = 16 (16-bit big-endian fields).
	body[0], body[1] = 0, 0
	body[2], body[3] = 0, 16
	// Bit-packed fields in bytes 10..17: sample rate (20 bits), channels-1 (3),
	// bps-1 (5), total samples (36).
	rate, ch, bps, total := uint64(44100), uint64(1), uint64(15), uint64(16)
	var packed [8]byte
	packed[0] = byte(rate >> 12)
	packed[1] = byte(rate >> 4)
	packed[2] = byte(rate<<4) | byte(ch<<1) | byte(bps>>4)
	packed[3] = byte(bps<<4) | byte(total>>32)
	packed[4] = byte(total >> 24)
	packed[5] = byte(total >> 16)
	packed[6] = byte(total >> 8)
	packed[7] = byte(total)
	copy(body[10:18], packed[:])
	hdr := encodeBlockHeader(last, typeStreamInfo, 34)
	return append(hdr[:], body...)
}

func unknownBlock(btype int, body []byte, last bool) []byte {
	hdr := encodeBlockHeader(last, btype, len(body))
	return append(hdr[:], body...)
}

func vcBlock(t *testing.T, vendor string, comments []string, last bool) []byte {
	t.Helper()
	body := encodeVorbisComment(vendor, comments)
	hdr := encodeBlockHeader(last, typeVorbisComment, len(body))
	return append(hdr[:], body...)
}

// fakeFrames renders two distinct "audio frame" byte regions. They are not real
// FLAC frames; the rewrite never parses them, they only need to survive the copy.
// Each starts with the 0xFFF8 sync word so tests can count frames afterwards.
func fakeFrames() []byte {
	f1 := append([]byte{0xFF, 0xF8, 0x01}, bytes.Repeat([]byte{0x11}, 40)...)
	f2 := append([]byte{0xFF, 0xF8, 0x02}, bytes.Repeat([]byte{0x22}, 27)...)
	return append(f1, f2...)
}

func countSyncWords(b []byte) int {
	n := 0
	for i := 0; i+1 < len(b); i++ {
		if b[i] == 0xFF && b[i+1]&0xFC == 0xF8 {
			n++
		}
	}
	return n
}

// buildSampleStream assembles: fLaC, STREAMINFO, VORBIS_COMMENT (two tags), an
// unknown block, two fake frames. The unknown block is last in metadata; VC and
// STREAMINFO therefore carry last=0.
func buildSampleStream(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	buf.WriteString("fLaC")
	buf.Write(streamInfoBlock(false))
	buf.Write(vcBlock(t, "test-vendor", []string{"TITLE=old title", "ARTIST=old artist"}, false))
	buf.Write(unknownBlock(unkBlockType, []byte{0xDE, 0xAD, 0xBE, 0xEF, 0x42}, true))
	buf.Write(fakeFrames())
	return buf.Bytes()
}

func mustRewrite(t *testing.T, src []byte, opts Options) []byte {
	t.Helper()
	var out bytes.Buffer
	n, err := Rewrite(&out, bytes.NewReader(src), opts)
	if err != nil {
		t.Fatalf("Rewrite: %v", err)
	}
	if n != int64(out.Len()) {
		t.Fatalf("reported %d bytes, wrote %d", n, out.Len())
	}
	return out.Bytes()
}

func TestRewriteReplacesCommentAndKeepsEverythingElse(t *testing.T) {
	src := buildSampleStream(t)
	blocksBefore := walkBlocks(t, src)
	if len(blocksBefore) != 3 {
		t.Fatalf("setup: want 3 blocks, got %d", len(blocksBefore))
	}

	// A deliberately much longer and much shorter replacement, exercised in two
	// passes to cover both growth and shrink of the block length.
	newTagsLong := []Tag{
		{Name: "TITLE", Value: strings.Repeat("a long title ", 20)},
		{Name: "ARTIST", Value: "Brand New Artist"},
		{Name: "GENRE", Value: "field recording"},
	}
	newTagsShort := []Tag{{Name: "TITLE", Value: "x"}}

	for _, tags := range [][]Tag{newTagsLong, newTagsShort} {
		out := mustRewrite(t, src, Options{Vendor: "new-vendor", Tags: tags})

		blocks := walkBlocks(t, out)
		if len(blocks) != 3 {
			t.Fatalf("block count = %d, want 3", len(blocks))
		}
		if blocks[0].btype != typeStreamInfo || blocks[1].btype != typeVorbisComment || blocks[2].btype != unkBlockType {
			t.Fatalf("block types = %d,%d,%d", blocks[0].btype, blocks[1].btype, blocks[2].btype)
		}
		// Last-block flag sits only on the final metadata block.
		if blocks[0].last || blocks[1].last || !blocks[2].last {
			t.Fatalf("last flags wrong: %v,%v,%v", blocks[0].last, blocks[1].last, blocks[2].last)
		}
		// STREAMINFO and the unknown block are byte-identical (header included).
		if !bytes.Equal(blocks[0].header, blocksBefore[0].header) || !bytes.Equal(blocks[0].body, blocksBefore[0].body) {
			t.Error("STREAMINFO changed")
		}
		if !bytes.Equal(blocks[2].header, blocksBefore[2].header) || !bytes.Equal(blocks[2].body, blocksBefore[2].body) {
			t.Error("unknown block changed")
		}
		// The replacement block carries the new tags and vendor, framed correctly.
		wantBody := encodeVorbisComment("new-vendor", commentsOf(tags))
		if !bytes.Equal(blocks[1].body, wantBody) {
			t.Error("VORBIS_COMMENT body mismatch")
		}
		if _, _, declaredLen, _ := blockHeaderAt(t, out, 4); declaredLen != 34 {
			t.Fatalf("STREAMINFO header length = %d", declaredLen)
		}
		// Audio region is byte-for-byte the original and still holds two frames.
		audioStart := 4
		for _, b := range blocks {
			audioStart += 4 + len(b.body)
		}
		srcAudio := src[len(src)-len(fakeFrames()):]
		if !bytes.Equal(out[audioStart:], srcAudio) {
			t.Error("audio bytes changed")
		}
		if countSyncWords(out[audioStart:]) != 2 {
			t.Error("frame count changed")
		}
	}
}

func commentsOf(tags []Tag) []string {
	out := make([]string, len(tags))
	for i, tg := range tags {
		out[i] = tg.Name + "=" + tg.Value
	}
	return out
}

func TestRewriteInsertsWhenCommentAbsent(t *testing.T) {
	var src bytes.Buffer
	src.WriteString("fLaC")
	src.Write(streamInfoBlock(false))
	// SEEKTABLE-like APPLICATION block and a PADDING block follow, neither last-aware yet.
	src.Write(unknownBlock(appBlockType, []byte("app-data-here"), false))
	src.Write(unknownBlock(padBlockType, make([]byte, 16), true))
	src.Write(fakeFrames())

	out := mustRewrite(t, src.Bytes(), Options{
		DefaultVendor: "default-v",
		Tags:          []Tag{{Name: "TITLE", Value: "inserted"}},
	})
	blocks := walkBlocks(t, out)
	want := []int{typeStreamInfo, typeVorbisComment, appBlockType, padBlockType}
	if len(blocks) != len(want) {
		t.Fatalf("blocks = %d, want %d", len(blocks), len(want))
	}
	for i, b := range blocks {
		if b.btype != want[i] {
			t.Fatalf("block %d type = %d, want %d", i, b.btype, want[i])
		}
		if b.last != (i == len(blocks)-1) {
			t.Errorf("block %d last = %v", i, b.last)
		}
	}
	if got, _, err := parseVorbisComment(blocks[1].body); err != nil || got != "default-v" {
		t.Errorf("vendor = %q (err=%v), want default-v", got, err)
	}
	// The two original non-STREAMINFO blocks keep their bodies.
	if string(blocks[2].body) != "app-data-here" || len(blocks[3].body) != 16 {
		t.Error("preserved block bodies changed after insertion")
	}
}

func TestRewriteInsertsAfterSoleStreamInfo(t *testing.T) {
	var src bytes.Buffer
	src.WriteString("fLaC")
	src.Write(streamInfoBlock(true)) // STREAMINFO is the only, last, block
	src.Write(fakeFrames())

	out := mustRewrite(t, src.Bytes(), Options{
		DefaultVendor: "dv",
		Tags:          []Tag{{Name: "A", Value: "1"}, {Name: "A", Value: "2"}}, // duplicate keys
	})
	blocks := walkBlocks(t, out)
	if len(blocks) != 2 || blocks[0].btype != typeStreamInfo || blocks[1].btype != typeVorbisComment {
		t.Fatalf("blocks = %+v", blocks)
	}
	if blocks[0].last || !blocks[1].last {
		t.Fatal("last-block flags wrong after insertion into single-block stream")
	}
	_, comments, err := parseVorbisComment(blocks[1].body)
	if err != nil || len(comments) != 2 || comments[0] != "A=1" || comments[1] != "A=2" {
		t.Fatalf("comments = %v err=%v", comments, err)
	}
}

func TestRewriteInheritsVendorWhenUnpinned(t *testing.T) {
	src := buildSampleStream(t)
	out := mustRewrite(t, src, Options{Tags: []Tag{{Name: "TITLE", Value: "new"}}})
	blocks := walkBlocks(t, out)
	vendor, comments, err := parseVorbisComment(blocks[1].body)
	if err != nil {
		t.Fatal(err)
	}
	if vendor != "test-vendor" {
		t.Errorf("vendor = %q, want inherited test-vendor", vendor)
	}
	if len(comments) != 1 || comments[0] != "TITLE=new" {
		t.Errorf("comments = %v", comments)
	}

	// No source comment -> DefaultVendor, then the hard-coded fallback.
	var bare bytes.Buffer
	bare.WriteString("fLaC")
	bare.Write(streamInfoBlock(true))
	bare.Write(fakeFrames())
	out2 := mustRewrite(t, bare.Bytes(), Options{DefaultVendor: "explicit-default", Tags: []Tag{{Name: "T", Value: "v"}}})
	if v, _, _ := parseVorbisComment(walkBlocks(t, out2)[1].body); v != "explicit-default" {
		t.Errorf("vendor = %q, want explicit-default", v)
	}
	out3 := mustRewrite(t, bare.Bytes(), Options{Tags: []Tag{{Name: "T", Value: "v"}}})
	if v, _, _ := parseVorbisComment(walkBlocks(t, out3)[1].body); v != "go-flac" {
		t.Errorf("vendor = %q, want go-flac fallback", v)
	}
}

func TestRewriteDropsDuplicateCommentBlocks(t *testing.T) {
	var src bytes.Buffer
	src.WriteString("fLaC")
	src.Write(streamInfoBlock(false))
	src.Write(vcBlock(t, "v1", []string{"T=one"}, false))
	src.Write(unknownBlock(unkBlockType, []byte("keep-me"), false))
	src.Write(vcBlock(t, "v2", []string{"T=two"}, true)) // spec-illegal second VC, last block
	src.Write(fakeFrames())

	out := mustRewrite(t, src.Bytes(), Options{Vendor: "vn", Tags: []Tag{{Name: "T", Value: "fresh"}}})
	blocks := walkBlocks(t, out)
	want := []int{typeStreamInfo, typeVorbisComment, unkBlockType}
	if len(blocks) != len(want) {
		t.Fatalf("blocks = %d, want %d: %+v", len(blocks), len(want), blocks)
	}
	for i, b := range blocks {
		if b.btype != want[i] {
			t.Fatalf("block %d type %d want %d", i, b.btype, want[i])
		}
		if b.last != (i == len(want)-1) {
			t.Errorf("block %d last = %v", i, b.last)
		}
	}
	if string(blocks[2].body) != "keep-me" {
		t.Error("unknown block body lost while dropping duplicate VC")
	}
	v, comments, _ := parseVorbisComment(blocks[1].body)
	if v != "vn" || len(comments) != 1 || comments[0] != "T=fresh" {
		t.Errorf("surviving comment = %q %v", v, comments)
	}
}

func TestRewriteRejectsInvalidInputsBeforeAnyWrite(t *testing.T) {
	src := buildSampleStream(t)
	cases := []struct {
		name string
		opts Options
		want string
	}{
		{"bad name equals", Options{Tags: []Tag{{Name: "A=B", Value: "x"}}}, "tag name"},
		{"empty name", Options{Tags: []Tag{{Name: "", Value: "x"}}}, "tag name"},
		{"non-utf8 value", Options{Tags: []Tag{{Name: "T", Value: "\xff\xfe"}}}, "UTF-8"},
		{"non-utf8 vendor", Options{Vendor: "\xff", Tags: []Tag{{Name: "T", Value: "v"}}}, "UTF-8"},
		{"oversized", Options{Tags: []Tag{{Name: "BIG", Value: strings.Repeat("x", MaxMetadataBodyLen)}}}, "limit"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sink := &recordingWriter{}
			n, err := Rewrite(sink, bytes.NewReader(src), tc.opts)
			if err == nil {
				t.Fatal("want error, got nil")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not mention %q", err, tc.want)
			}
			if n != 0 || sink.writes != 0 {
				t.Errorf("sink received bytes before validation failed: n=%d writes=%d", n, sink.writes)
			}
		})
	}
}

type recordingWriter struct{ writes int }

func (r *recordingWriter) Write(p []byte) (int, error) {
	r.writes++
	return len(p), nil
}

type failAfterWriter struct{ failAt, written int }

func (f *failAfterWriter) Write(p []byte) (int, error) {
	if f.written+len(p) >= f.failAt {
		return 0, errors.New("disk full")
	}
	f.written += len(p)
	return len(p), nil
}

func TestRewritePropagatesSinkFailure(t *testing.T) {
	src := buildSampleStream(t)
	// Fail inside the metadata region; the error must surface wrapped, not be swallowed.
	_, err := Rewrite(&failAfterWriter{failAt: 30}, bytes.NewReader(src), Options{
		Tags: []Tag{{Name: "T", Value: "v"}},
	})
	if err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("err = %v, want disk full", err)
	}
}

func TestRewriteTruncatedInputs(t *testing.T) {
	src := buildSampleStream(t)
	// Find where the audio region begins: every cut at or before this point lands in
	// the marker/metadata section, whose full structure is validated, so a short read
	// must be reported rather than silently emitted.
	blocks := walkBlocks(t, src)
	audioStart := 4
	for _, b := range blocks {
		audioStart += 4 + len(b.body)
	}
	var cuts []int
	for c := 0; c < audioStart; c += 7 {
		cuts = append(cuts, c)
	}
	cuts = append(cuts, audioStart-1)
	for _, cut := range cuts {
		trunc := src[:cut]
		var out bytes.Buffer
		_, err := Rewrite(&out, bytes.NewReader(trunc), Options{Tags: []Tag{{Name: "T", Value: "v"}}})
		if err == nil {
			t.Errorf("cut=%d (metadata region): want error for truncated input, got nil", cut)
			continue
		}
		if !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, ErrUnsupported) && !errors.Is(err, ErrMissingStreamInfo) {
			t.Errorf("cut=%d: unexpected error %v", cut, err)
		}
	}

	// A cut inside the audio region cannot be detected without parsing frames, which
	// Rewrite deliberately never does: the surviving bytes are copied verbatim, so
	// the call succeeds and its output's tail equals the source's surviving tail.
	cut := audioStart + 3
	out := mustRewrite(t, src[:cut], Options{Tags: []Tag{{Name: "T", Value: "v"}}})
	if !bytes.HasSuffix(out, src[cut-3:cut]) {
		t.Error("audio-region truncation was not copied verbatim")
	}
}

func TestRewriteRejectsBadPreambleAndBlockType(t *testing.T) {
	bad := append([]byte("xxxx"), streamInfoBlock(true)...)
	var out bytes.Buffer
	if _, err := Rewrite(&out, bytes.NewReader(bad), Options{Tags: []Tag{{Name: "T", Value: "v"}}}); !errors.Is(err, ErrUnsupported) {
		t.Errorf("bad marker: err = %v, want ErrUnsupported", err)
	}

	// STREAMINFO not first.
	var noSI bytes.Buffer
	noSI.WriteString("fLaC")
	noSI.Write(unknownBlock(unkBlockType, []byte("nope"), true))
	if _, err := Rewrite(&bytes.Buffer{}, bytes.NewReader(noSI.Bytes()), Options{Tags: []Tag{{Name: "T", Value: "v"}}}); !errors.Is(err, ErrMissingStreamInfo) {
		t.Errorf("missing STREAMINFO: err = %v, want ErrMissingStreamInfo", err)
	}

	// Block type 127 is invalid.
	var inv bytes.Buffer
	inv.WriteString("fLaC")
	inv.Write(streamInfoBlock(false))
	inv.Write(unknownBlock(typeInvalid, []byte{1, 2, 3}, true))
	if _, err := Rewrite(&bytes.Buffer{}, bytes.NewReader(inv.Bytes()), Options{Tags: []Tag{{Name: "T", Value: "v"}}}); !errors.Is(err, ErrUnsupported) {
		t.Errorf("type 127: err = %v, want ErrUnsupported", err)
	}
}

func TestRewritePreservesID3v2Preamble(t *testing.T) {
	src := buildSampleStream(t)
	// Minimal ID3v2.3 header with a syncsafe size of 5 and a 5-byte body.
	id3 := append([]byte{'I', 'D', '3', 3, 0, 0, 0, 0, 0, 5}, []byte("abcde")...)
	withID3 := append(id3, src...)
	out := mustRewrite(t, withID3, Options{Tags: []Tag{{Name: "T", Value: "v"}}})
	if !bytes.HasPrefix(out, id3) {
		t.Fatal("ID3v2 preamble not preserved byte-for-byte")
	}
	if !bytes.Equal(out[len(id3):len(id3)+4], []byte("fLaC")) {
		t.Fatal("fLaC marker missing after ID3 preamble")
	}
}

func TestRewriteEmptyTagsWritesVendorOnlyBlock(t *testing.T) {
	src := buildSampleStream(t)
	out := mustRewrite(t, src, Options{Vendor: "solo"})
	blocks := walkBlocks(t, out)
	v, comments, err := parseVorbisComment(blocks[1].body)
	if err != nil {
		t.Fatal(err)
	}
	if v != "solo" || len(comments) != 0 {
		t.Errorf("vendor=%q comments=%v, want solo/[]", v, comments)
	}
}

func TestRewritePreservesPictureApplicationAndPadding(t *testing.T) {
	pic := bytes.Repeat([]byte{0x71}, 300) // PICTURE block body
	app := append([]byte("APPID"), 0x00)   // APPLICATION block body
	pad := make([]byte, 5000)              // large PADDING block
	var src bytes.Buffer
	src.WriteString("fLaC")
	src.Write(streamInfoBlock(false))
	src.Write(vcBlock(t, "v", []string{"T=old"}, false))
	src.Write(unknownBlock(appBlockType, app, false))
	src.Write(unknownBlock(6, pic, false)) // PICTURE
	src.Write(unknownBlock(padBlockType, pad, true))
	src.Write(fakeFrames())

	out := mustRewrite(t, src.Bytes(), Options{Vendor: "vn", Tags: []Tag{{Name: "T", Value: "new"}}})
	blocks := walkBlocks(t, out)
	want := []int{typeStreamInfo, typeVorbisComment, appBlockType, 6, padBlockType}
	if len(blocks) != len(want) {
		t.Fatalf("blocks = %d, want %d", len(blocks), len(want))
	}
	for i, b := range blocks {
		if b.btype != want[i] {
			t.Fatalf("block %d type %d want %d", i, b.btype, want[i])
		}
		if b.last != (i == len(blocks)-1) {
			t.Errorf("block %d last = %v", i, b.last)
		}
	}
	if !bytes.Equal(blocks[2].body, app) || !bytes.Equal(blocks[3].body, pic) || !bytes.Equal(blocks[4].body, pad) {
		t.Error("APPLICATION/PICTURE/PADDING bodies were not preserved verbatim")
	}
}

func TestRewriteFallsBackWhenSourceCommentMalformed(t *testing.T) {
	// A VORBIS_COMMENT with a valid outer length but an internally malformed body.
	badVC := []byte{0xFF, 0xFF, 0xFF, 0xFF, 0, 0, 0, 0}
	var src bytes.Buffer
	src.WriteString("fLaC")
	src.Write(streamInfoBlock(false))
	hdr := encodeBlockHeader(true, typeVorbisComment, len(badVC))
	src.Write(hdr[:])
	src.Write(badVC)
	src.Write(fakeFrames())

	out := mustRewrite(t, src.Bytes(), Options{DefaultVendor: "fallback", Tags: []Tag{{Name: "T", Value: "v"}}})
	blocks := walkBlocks(t, out)
	if len(blocks) != 2 || blocks[1].btype != typeVorbisComment || !blocks[1].last {
		t.Fatalf("blocks = %+v", blocks)
	}
	v, comments, err := parseVorbisComment(blocks[1].body)
	if err != nil {
		t.Fatal(err)
	}
	if v != "fallback" || len(comments) != 1 || comments[0] != "T=v" {
		t.Errorf("got vendor=%q comments=%v, want fallback/[T=v]", v, comments)
	}
}

func TestRewriteHandlesNilAndBadReader(t *testing.T) {
	if _, err := Rewrite(&bytes.Buffer{}, nil, Options{Tags: []Tag{{Name: "T", Value: "v"}}}); err == nil {
		t.Error("nil reader should error")
	}
	if _, err := Rewrite(nil, bytes.NewReader([]byte("fLaC")), Options{Tags: []Tag{{Name: "T", Value: "v"}}}); err == nil {
		t.Error("nil writer should error")
	}
}

func TestRewriteEmptyStreamTruncation(t *testing.T) {
	// Just the marker, no blocks at all: metadata EOF is truncation.
	var out bytes.Buffer
	if _, err := Rewrite(&out, bytes.NewReader([]byte("fLaC")), Options{Tags: []Tag{{Name: "T", Value: "v"}}}); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("err = %v, want io.ErrUnexpectedEOF", err)
	}
}
