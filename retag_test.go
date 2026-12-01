package flac_test

import (
	"bytes"
	"crypto/md5"
	"errors"
	"io"
	"strings"
	"testing"

	flac "github.com/tphakala/go-flac"
	"github.com/tphakala/go-flac/internal/meta"
	"github.com/tphakala/go-flac/pcm"
)

// block describes one metadata block parsed from a native FLAC stream.
type block struct {
	btype int
	last  bool
	body  []byte
	hdr   []byte
}

// parseBlocks walks the metadata region of a native FLAC stream.
func parseBlocks(t *testing.T, stream []byte) []block {
	t.Helper()
	if string(stream[:4]) != "fLaC" {
		t.Fatalf("missing fLaC marker")
	}
	var out []block
	off := 4
	for {
		if off+4 > len(stream) {
			t.Fatalf("metadata header overrun at %d", off)
		}
		last := stream[off]&0x80 != 0
		btype := int(stream[off] & 0x7F)
		length := int(stream[off+1])<<16 | int(stream[off+2])<<8 | int(stream[off+3])
		end := off + 4 + length
		if end > len(stream) {
			t.Fatalf("block %d overruns stream", btype)
		}
		out = append(out, block{btype: btype, last: last, body: append([]byte(nil), stream[off+4:end]...), hdr: append([]byte(nil), stream[off:off+4]...)})
		off = end
		if last {
			break
		}
	}
	return out
}

// audioStart returns the absolute offset of the first audio frame.
func audioStart(blocks []block) int {
	off := 4
	for _, b := range blocks {
		off += 4 + len(b.body)
	}
	return off
}

const unknownBlockType = 42 // unregistered but legal metadata block type

// buildTaggedSample encodes a real FLAC stream with two tags, then splices an
// unknown metadata block between the VORBIS_COMMENT and the audio. The encoder
// produces genuine frames (4096+4096+128 samples -> two full frames and a short
// final one), so the output is decodable PCM end to end.
func buildTaggedSample(t *testing.T) ([]byte, []byte) {
	t.Helper()
	cfg := pcm.Config{
		SampleRate: 44100, Channels: 2, BitDepth: 16, CompressionLevel: 5,
		Tags: []flac.Tag{
			{Name: "TITLE", Value: "old title"},
			{Name: "ARTIST", Value: "old artist"},
		},
	}
	wantPCM := genTestPCM(cfg, 4096*2+128)

	var enc bytes.Buffer
	if err := pcm.EncodeInterleaved(&enc, cfg, wantPCM); err != nil {
		t.Fatalf("EncodeInterleaved: %v", err)
	}
	stream := enc.Bytes()

	// Layout from the encoder: fLaC, STREAMINFO(last=0), VORBIS_COMMENT(last=1), audio.
	blocks := parseBlocks(t, stream)
	if len(blocks) != 2 || blocks[0].btype != 0 || blocks[1].btype != meta.TypeVorbisComment || !blocks[1].last {
		t.Fatalf("unexpected encoder layout: %+v", blocks)
	}
	siEnd := 4 + 4 + len(blocks[0].body)
	vcEnd := siEnd + 4 + len(blocks[1].body)

	// Splice: clear the VC last flag, add an unknown block carrying last=1, then audio.
	var out bytes.Buffer
	out.Write(stream[:siEnd])
	vcHdr := bytes.Clone(blocks[1].hdr)
	vcHdr[0] &^= 0x80
	out.Write(vcHdr)
	out.Write(blocks[1].body)
	unkBody := []byte{0xCA, 0xFE, 0xBA, 0xBE, 0x00, 0x42}
	unkHdr := meta.EncodeBlockHeader(true, unknownBlockType, len(unkBody))
	out.Write(unkHdr)
	out.Write(unkBody)
	out.Write(stream[vcEnd:]) // compressed frames, untouched
	return out.Bytes(), wantPCM
}

// genTestPCM builds deterministic interleaved stereo 16-bit PCM: a mild ramp plus
// noise, matching the shape of the pcm package's own helper.
func genTestPCM(cfg pcm.Config, nSamples int) []byte {
	bytesPS := (cfg.BitDepth + 7) / 8
	lim := int64(1) << (cfg.BitDepth - 1)
	out := make([]byte, 0, nSamples*cfg.Channels*bytesPS)
	x := int64(2463534242)
	for i := range nSamples {
		for c := range cfg.Channels {
			x ^= x << 13
			x ^= x >> 7
			x ^= x << 17
			v := int64(i%1000-500)*(int64(c)+1) + (x % 17)
			if v >= lim {
				v = lim - 1
			}
			if v < -lim {
				v = -lim
			}
			u := uint64(v)
			for b := range bytesPS {
				out = append(out, byte(u>>(uint(b)*8)))
			}
		}
	}
	return out
}

// countFrameSyncs counts FLAC frame sync words (0xFFF8..0xFFFB) in b.
func countFrameSyncs(b []byte) int {
	n := 0
	for i := 0; i+1 < len(b); i++ {
		if b[i] == 0xFF && b[i+1]&0xFC == 0xF8 {
			n++
		}
	}
	return n
}

func TestRewriteTagsFixedSample(t *testing.T) {
	src, wantPCM := buildTaggedSample(t)
	srcBlocks := parseBlocks(t, src)
	srcAudio := src[audioStart(srcBlocks):]
	frameHash := md5.Sum(srcAudio)
	if n := countFrameSyncs(srcAudio); n != 3 {
		t.Fatalf("setup: want 3 frames (2 full + 1 short), got %d", n)
	}

	// Two replacements: one that grows the block and one that shrinks it, so both the
	// length and last-block handling are exercised.
	cases := []struct {
		name string
		tags []flac.Tag
	}{
		{"grow", []flac.Tag{
			{Name: "TITLE", Value: strings.Repeat("brand new title ", 16)},
			{Name: "ARTIST", Value: "Brand New Artist"},
			{Name: "GENRE", Value: "field recording"},
			{Name: "ARTIST", Value: "feat. someone"}, // duplicate key, must survive in order
		}},
		{"shrink", []flac.Tag{{Name: "TITLE", Value: "t"}, {Name: "ARTIST", Value: "a"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			n, err := flac.RewriteTags(&out, bytes.NewReader(src), flac.RewriteTagsConfig{
				Vendor: "rewrite-vendor",
				Tags:   tc.tags,
			})
			if err != nil {
				t.Fatalf("RewriteTags: %v", err)
			}
			if n != int64(out.Len()) {
				t.Fatalf("reported %d bytes but wrote %d", n, out.Len())
			}

			blocks := parseBlocks(t, out.Bytes())
			if len(blocks) != 3 {
				t.Fatalf("block count = %d, want 3", len(blocks))
			}
			if blocks[0].btype != 0 || blocks[1].btype != meta.TypeVorbisComment || blocks[2].btype != unknownBlockType {
				t.Fatalf("block types = %d,%d,%d", blocks[0].btype, blocks[1].btype, blocks[2].btype)
			}
			if blocks[0].last || blocks[1].last || !blocks[2].last {
				t.Fatalf("last-block flags wrong: %v,%v,%v", blocks[0].last, blocks[1].last, blocks[2].last)
			}
			// STREAMINFO and the unknown block survive byte-for-byte (header + body).
			if !bytes.Equal(blocks[0].hdr, srcBlocks[0].hdr) || !bytes.Equal(blocks[0].body, srcBlocks[0].body) {
				t.Error("STREAMINFO block changed")
			}
			if !bytes.Equal(blocks[2].hdr, srcBlocks[2].hdr) || !bytes.Equal(blocks[2].body, srcBlocks[2].body) {
				t.Error("unknown block changed")
			}
			// New tags decode back exactly, with order and duplicate key preserved.
			d, err := pcm.NewDecoder(bytes.NewReader(out.Bytes()))
			if err != nil {
				t.Fatalf("NewDecoder on rewritten stream: %v", err)
			}
			if got := d.Vendor(); got != "rewrite-vendor" {
				t.Errorf("Vendor() = %q, want rewrite-vendor", got)
			}
			gotTags := d.Tags()
			if len(gotTags) != len(tc.tags) {
				t.Fatalf("Tags() = %v, want %v", gotTags, tc.tags)
			}
			for i := range tc.tags {
				if gotTags[i] != tc.tags[i] {
					t.Errorf("Tags()[%d] = %+v, want %+v", i, gotTags[i], tc.tags[i])
				}
			}
			// Compressed frames are byte-identical: same MD5 and same frame count.
			newAudio := out.Bytes()[audioStart(blocks):]
			if md5.Sum(newAudio) != frameHash {
				t.Error("audio frame bytes changed (MD5 mismatch)")
			}
			if countFrameSyncs(newAudio) != 3 {
				t.Error("frame count changed after rewrite")
			}
			// The rewritten stream decodes to the original PCM, MD5 check included.
			var pcmOut bytes.Buffer
			dd, err := pcm.NewDecoder(bytes.NewReader(out.Bytes()))
			if err != nil {
				t.Fatalf("NewDecoder for PCM: %v", err)
			}
			if _, err := dd.WriteTo(&pcmOut); err != nil {
				t.Fatalf("WriteTo: %v", err)
			}
			if !bytes.Equal(pcmOut.Bytes(), wantPCM) {
				t.Error("decoded PCM differs from the original samples")
			}
		})
	}
}

func TestRewriteTagsSourceUntouchedOnFailure(t *testing.T) {
	src, _ := buildTaggedSample(t)
	srcCopy := bytes.Clone(src)

	// Invalid tag name: validation must fail before any sink write.
	var sink bytes.Buffer
	_, err := flac.RewriteTags(&sink, bytes.NewReader(src), flac.RewriteTagsConfig{
		Tags: []flac.Tag{{Name: "BAD=NAME", Value: "x"}},
	})
	if !errors.Is(err, flac.ErrUnsupported) {
		t.Fatalf("err = %v, want flac.ErrUnsupported", err)
	}
	if sink.Len() != 0 {
		t.Errorf("sink got %d bytes before validation failed", sink.Len())
	}
	if !bytes.Equal(src, srcCopy) {
		t.Error("source stream was modified")
	}

	// A truncated source errors and never reaches the audio copy; source stays intact.
	truncated := src[:4+4+34+2] // inside the VORBIS_COMMENT header
	var sink2 bytes.Buffer
	if _, err := flac.RewriteTags(&sink2, bytes.NewReader(truncated), flac.RewriteTagsConfig{
		Tags: []flac.Tag{{Name: "T", Value: "v"}},
	}); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("err = %v, want io.ErrUnexpectedEOF", err)
	}
	if !bytes.Equal(src, srcCopy) {
		t.Error("source stream was modified by truncated rewrite")
	}
}

func TestRewriteTagsInsertsBlockWhenAbsent(t *testing.T) {
	// Encode a tagless stream: only STREAMINFO precedes the audio.
	cfg := pcm.Config{SampleRate: 48000, Channels: 1, BitDepth: 16, CompressionLevel: 3}
	wantPCM := genTestPCM(cfg, 4096+300)
	var enc bytes.Buffer
	if err := pcm.EncodeInterleaved(&enc, cfg, wantPCM); err != nil {
		t.Fatalf("EncodeInterleaved: %v", err)
	}
	src := enc.Bytes()
	if blocks := parseBlocks(t, src); len(blocks) != 1 || blocks[0].btype != 0 || !blocks[0].last {
		t.Fatalf("setup: expected a single last STREAMINFO, got %+v", blocks)
	}

	var out bytes.Buffer
	if _, err := flac.RewriteTags(&out, bytes.NewReader(src), flac.RewriteTagsConfig{
		Tags: []flac.Tag{{Name: "TITLE", Value: "inserted"}},
	}); err != nil {
		t.Fatalf("RewriteTags: %v", err)
	}
	blocks := parseBlocks(t, out.Bytes())
	if len(blocks) != 2 || blocks[0].btype != 0 || blocks[1].btype != meta.TypeVorbisComment {
		t.Fatalf("blocks = %+v, want STREAMINFO + VORBIS_COMMENT", blocks)
	}
	if blocks[0].last || !blocks[1].last {
		t.Fatal("last-block flags wrong after insertion into tagless stream")
	}
	if got := blocks[0].body; !bytes.Equal(got, parseBlocks(t, src)[0].body) {
		t.Error("STREAMINFO body changed during insertion")
	}
	// Default vendor is applied and audio still decodes.
	d, err := pcm.NewDecoder(bytes.NewReader(out.Bytes()))
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	if !strings.HasPrefix(d.Vendor(), "go-flac ") {
		t.Errorf("Vendor() = %q, want go-flac default", d.Vendor())
	}
	if tags := d.Tags(); len(tags) != 1 || tags[0].Name != "TITLE" || tags[0].Value != "inserted" {
		t.Errorf("Tags() = %v", tags)
	}
	var pcmOut bytes.Buffer
	if _, err := d.WriteTo(&pcmOut); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	if !bytes.Equal(pcmOut.Bytes(), wantPCM) {
		t.Error("decoded PCM differs after tag insertion")
	}
}

// failWriter errors after failAt bytes, modelling a target write failure (disk full,
// broken pipe).
type failWriter struct {
	failAt  int
	written int
}

func (f *failWriter) Write(p []byte) (int, error) {
	if f.written+len(p) >= f.failAt {
		return 0, errors.New("target write failed")
	}
	f.written += len(p)
	return len(p), nil
}

func TestRewriteTagsPropagatesTargetWriteFailure(t *testing.T) {
	src, _ := buildTaggedSample(t)
	srcCopy := bytes.Clone(src)

	_, err := flac.RewriteTags(&failWriter{failAt: 20}, bytes.NewReader(src), flac.RewriteTagsConfig{
		Tags: []flac.Tag{{Name: "T", Value: "v"}},
	})
	if err == nil || !strings.Contains(err.Error(), "target write failed") {
		t.Fatalf("err = %v, want the target failure wrapped", err)
	}
	if !bytes.Equal(src, srcCopy) {
		t.Error("source stream was modified by a failed target write")
	}
}

func TestRewriteTagsRejectsOversizedAndNonUTF8(t *testing.T) {
	src, _ := buildTaggedSample(t)

	huge := strings.Repeat("x", meta.MaxMetadataBodyLen)
	_, err := flac.RewriteTags(io.Discard, bytes.NewReader(src), flac.RewriteTagsConfig{
		Tags: []flac.Tag{{Name: "BIG", Value: huge}},
	})
	if !errors.Is(err, flac.ErrUnsupported) || !strings.Contains(err.Error(), "limit") {
		t.Errorf("oversized: err = %v, want ErrUnsupported mentioning the size limit", err)
	}

	if _, err := flac.RewriteTags(io.Discard, bytes.NewReader(src), flac.RewriteTagsConfig{
		Tags: []flac.Tag{{Name: "T", Value: "\xff\xfe"}},
	}); !errors.Is(err, flac.ErrUnsupported) || !strings.Contains(err.Error(), "UTF-8") {
		t.Errorf("non-UTF8: err = %v, want ErrUnsupported mentioning UTF-8", err)
	}
}
