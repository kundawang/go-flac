package flac_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	flac "github.com/tphakala/go-flac"
	"github.com/tphakala/go-flac/internal/meta"
	"github.com/tphakala/go-flac/pcm"
)

// blockTypes walks the metadata region and reports each block's type in order.
func blockTypes(t *testing.T, s []byte) []int {
	t.Helper()
	var types []int
	off := 4
	for {
		last := s[off]&0x80 != 0
		bt := int(s[off] & 0x7f)
		ln := int(s[off+1])<<16 | int(s[off+2])<<8 | int(s[off+3])
		types = append(types, bt)
		off += 4 + ln
		if last {
			break
		}
	}
	return types
}

// TestRewriteTagsRealFiles runs the rewrite against the checked-in FLAC corpus,
// whose metadata layout is STREAMINFO, SEEKTABLE, VORBIS_COMMENT, PADDING. It pins
// that the block order and every non-comment block survive byte-for-byte, that the
// decoded PCM is unchanged, and that a second rewrite keeps the audio identical.
func TestRewriteTagsRealFiles(t *testing.T) {
	for _, name := range []string{"sine_16_stereo.flac", "sine_8_mono.flac"} {
		t.Run(name, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("testdata", "small", name))
			if err != nil {
				t.Fatal(err)
			}
			d0, err := pcm.NewDecoder(bytes.NewReader(raw))
			if err != nil {
				t.Fatalf("baseline decode: %v", err)
			}
			var base bytes.Buffer
			if _, err := d0.WriteTo(&base); err != nil {
				t.Fatalf("baseline WriteTo: %v", err)
			}

			var out bytes.Buffer
			if _, err := flac.RewriteTags(&out, bytes.NewReader(raw), flac.RewriteTagsConfig{
				Tags: []flac.Tag{{Name: "TITLE", Value: "retagged"}, {Name: "ARTIST", Value: "go-flac"}},
			}); err != nil {
				t.Fatalf("RewriteTags: %v", err)
			}

			// Block order and count are preserved (replacement keeps the block count).
			if got, want := blockTypes(t, out.Bytes()), blockTypes(t, raw); len(got) != len(want) {
				t.Fatalf("block types = %v, want %v", got, want)
			} else {
				for i := range want {
					if got[i] != want[i] {
						t.Fatalf("block %d type = %d, want %d (order changed)", i, got[i], want[i])
					}
				}
			}

			// Index blocks by type: every non-VORBIS_COMMENT block must be identical.
			srcByType := map[int]block{}
			for _, b := range parseBlocks(t, raw) {
				srcByType[b.btype] = b
			}
			for _, b := range parseBlocks(t, out.Bytes()) {
				if b.btype == meta.TypeVorbisComment {
					continue
				}
				sb, ok := srcByType[b.btype]
				if !ok {
					t.Errorf("unexpected output block type %d", b.btype)
					continue
				}
				if !bytes.Equal(b.hdr, sb.hdr) || !bytes.Equal(b.body, sb.body) {
					t.Errorf("block type %d changed during rewrite", b.btype)
				}
			}

			// The new tags decode back and the PCM is unchanged.
			d, err := pcm.NewDecoder(bytes.NewReader(out.Bytes()))
			if err != nil {
				t.Fatalf("decode rewritten: %v", err)
			}
			if tags := d.Tags(); len(tags) != 2 || tags[0].Value != "retagged" || tags[1].Value != "go-flac" {
				t.Errorf("tags = %v", tags)
			}
			var got bytes.Buffer
			if _, err := d.WriteTo(&got); err != nil {
				t.Fatalf("rewritten WriteTo: %v", err)
			}
			if !bytes.Equal(got.Bytes(), base.Bytes()) {
				t.Error("PCM differs after retag of real file")
			}

			// A second rewrite must keep the audio region byte-identical.
			var out2 bytes.Buffer
			if _, err := flac.RewriteTags(&out2, bytes.NewReader(out.Bytes()), flac.RewriteTagsConfig{
				Tags: []flac.Tag{{Name: "TITLE", Value: "again"}},
			}); err != nil {
				t.Fatalf("second RewriteTags: %v", err)
			}
			a1 := out.Bytes()[audioStart(parseBlocks(t, out.Bytes())):]
			a2 := out2.Bytes()[audioStart(parseBlocks(t, out2.Bytes())):]
			if !bytes.Equal(a1, a2) {
				t.Error("audio bytes differ across repeated rewrites")
			}
		})
	}
}
