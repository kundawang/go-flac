package pcm

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	flac "github.com/tphakala/go-flac"
	"github.com/tphakala/go-flac/internal/meta"
)

// onePxPNG is a fixed 1x1 RGB PNG (73 bytes), the attached-cover half of the
// fixed cover-art sample.
var onePxPNG = []byte{
	0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 0x00, 0x00, 0x00, 0x0D,
	0x49, 0x48, 0x44, 0x52, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53, 0xDE, 0x00, 0x00, 0x00,
	0x10, 0x49, 0x44, 0x41, 0x54, 0x78, 0x9C, 0x62, 0xBA, 0xB7, 0x76, 0x1F,
	0x20, 0x00, 0x00, 0xFF, 0xFF, 0x04, 0xBE, 0x02, 0x4C, 0x78, 0x40, 0x12,
	0x97, 0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4E, 0x44, 0xAE, 0x42, 0x60,
	0x82,
}

// coverURL is the linked-cover half of the fixed sample: a PICTURE block whose
// MIME "-->" marks Data as a URL rather than image bytes.
const coverURL = "https://example.com/covers/front.png"

// mimePNG is the MIME type of the attached-cover half of the fixed sample.
const mimePNG = "image/png"

// fixedPictures returns the fixed two-cover sample: an attached 1x1 PNG front
// cover followed by a URL-linked cover.
func fixedPictures() []flac.Picture {
	return []flac.Picture{
		{
			Type:        flac.PictureTypeFrontCover,
			MIME:        mimePNG,
			Description: "1x1 pixel",
			Width:       1,
			Height:      1,
			Depth:       24,
			Data:        onePxPNG,
		},
		{
			Type: flac.PictureTypeOther,
			MIME: "-->",
			Data: []byte(coverURL),
		},
	}
}

// checkPicturesEqual fails the test unless got holds exactly the fixed sample,
// field by field, including the image bytes.
func checkPicturesEqual(t *testing.T, got []flac.Picture) {
	t.Helper()
	want := fixedPictures()
	if len(got) != len(want) {
		t.Fatalf("Pictures() = %d entries, want %d", len(got), len(want))
	}
	for i, w := range want {
		g := got[i]
		if g.Type != w.Type || g.MIME != w.MIME || g.Description != w.Description {
			t.Errorf("Pictures()[%d] = (%d, %q, %q), want (%d, %q, %q)",
				i, g.Type, g.MIME, g.Description, w.Type, w.MIME, w.Description)
		}
		if g.Width != w.Width || g.Height != w.Height || g.Depth != w.Depth || g.Colors != w.Colors {
			t.Errorf("Pictures()[%d] geometry = %dx%d %dbpp %d colors, want %dx%d %dbpp %d colors",
				i, g.Width, g.Height, g.Depth, g.Colors, w.Width, w.Height, w.Depth, w.Colors)
		}
		if !bytes.Equal(g.Data, w.Data) {
			t.Errorf("Pictures()[%d].Data = %d bytes % x, want % x", i, len(g.Data), g.Data, w.Data)
		}
	}
}

// TestEncoderPicturesRoundTripNonSeekable is the fixed-sample round trip: a
// 1x1 PNG front cover and a URL-linked cover, written with tags, read back with
// every field and image byte intact, and the audio PCM byte-for-byte unchanged.
func TestEncoderPicturesRoundTripNonSeekable(t *testing.T) {
	cfg := Config{
		SampleRate: 44100, Channels: 2, BitDepth: 16, CompressionLevel: 5,
		Tags:     []flac.Tag{{Name: tagTitle, Value: "covered"}},
		Pictures: fixedPictures(),
	}
	pcm := genPCM(cfg, 4096*2+321)

	var buf bytes.Buffer // bytes.Buffer is not seekable: exercises the non-seekable path
	enc, err := NewEncoder(&buf, cfg)
	if err != nil {
		t.Fatalf("NewEncoder: %v", err)
	}
	if _, err := enc.Write(pcm); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := enc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// STREAMINFO, VORBIS_COMMENT, then the two PICTURE blocks in order.
	types := metaBlockTypes(t, buf.Bytes())
	want := []int{0, meta.TypeVorbisComment, meta.TypePicture, meta.TypePicture}
	if len(types) != len(want) {
		t.Fatalf("metadata block types = %v, want %v", types, want)
	}
	for i := range want {
		if types[i] != want[i] {
			t.Fatalf("metadata block types = %v, want %v", types, want)
		}
	}

	d, err := NewDecoder(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	if got := d.Tags(); len(got) != 1 || got[0] != cfg.Tags[0] {
		t.Errorf("Tags() = %v, want %v", got, cfg.Tags)
	}
	checkPicturesEqual(t, d.Pictures())

	var out bytes.Buffer
	if _, err := d.WriteTo(&out); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	if !bytes.Equal(out.Bytes(), pcm) {
		t.Errorf("decoded PCM differs from input (%d vs %d bytes)", out.Len(), len(pcm))
	}
}

// TestEncoderPicturesWithSeekTable covers the seekable layout: STREAMINFO,
// VORBIS_COMMENT, PICTURE, PICTURE, SEEKTABLE, PADDING. A wrong block-length
// accounting in seekBodyOff would corrupt the SEEKTABLE relative to the audio
// and break the seek, so the seek below is what validates the offset math.
func TestEncoderPicturesWithSeekTable(t *testing.T) {
	cfg := Config{
		SampleRate: 44100, Channels: 2, BitDepth: 16, CompressionLevel: 5,
		SeekTableInterval: 4096, SeekTableMaxPoints: 64,
		Tags:     []flac.Tag{{Name: tagTitle, Value: "seeky cover"}},
		Pictures: fixedPictures(),
	}
	pcm := genPCM(cfg, 4096*4+100)

	var sb seekBuffer
	enc, err := NewEncoder(&sb, cfg)
	if err != nil {
		t.Fatalf("NewEncoder: %v", err)
	}
	if _, err := enc.Write(pcm); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := enc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	types := metaBlockTypes(t, sb.Bytes())
	want := []int{0, meta.TypeVorbisComment, meta.TypePicture, meta.TypePicture, meta.TypeSeekTable, meta.TypePadding}
	if len(types) != len(want) {
		t.Fatalf("metadata block types = %v, want %v", types, want)
	}
	for i := range want {
		if types[i] != want[i] {
			t.Fatalf("metadata block types = %v, want %v", types, want)
		}
	}

	// Full decode on a fresh decoder: the seekable sink finalizes a real
	// STREAMINFO MD5, so WriteTo runs the MD5 check end to end with PICTURE
	// blocks present.
	dfull, err := NewDecoder(bytes.NewReader(sb.Bytes()))
	if err != nil {
		t.Fatalf("NewDecoder (full): %v", err)
	}
	var out bytes.Buffer
	if _, err := dfull.WriteTo(&out); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	if !bytes.Equal(out.Bytes(), pcm) {
		t.Errorf("decoded PCM differs from input (%d vs %d bytes)", out.Len(), len(pcm))
	}

	d, err := NewDecoder(bytes.NewReader(sb.Bytes()))
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	if got := d.Tags(); len(got) != 1 || got[0] != cfg.Tags[0] {
		t.Errorf("Tags() = %v, want %v", got, cfg.Tags)
	}
	checkPicturesEqual(t, d.Pictures())

	target := int64(4096*2 + 500)
	landed, err := d.SeekToSample(target)
	if err != nil {
		t.Fatalf("SeekToSample(%d): %v", target, err)
	}
	if landed > target {
		t.Fatalf("SeekToSample landed at %d, past the target %d", landed, target)
	}
	got := make([]byte, 4) // one stereo 16-bit sample
	if _, err := d.Read(got); err != nil {
		t.Fatalf("Read after seek: %v", err)
	}
	frameLen := (cfg.BitDepth / 8) * cfg.Channels
	wantSample := pcm[landed*int64(frameLen) : landed*int64(frameLen)+4]
	if !bytes.Equal(got, wantSample) {
		t.Errorf("sample at %d = % x, want % x", landed, got, wantSample)
	}
}

// TestEncoderPicturesOneShot runs the fixed sample through EncodeInterleaved,
// which finalizes the MD5 up front for a non-seekable sink, so the decode below
// is MD5-verified.
func TestEncoderPicturesOneShot(t *testing.T) {
	cfg := Config{
		SampleRate: 48000, Channels: 1, BitDepth: 16, CompressionLevel: 3,
		Pictures: fixedPictures(),
	}
	pcm := genPCM(cfg, 5000)

	var buf bytes.Buffer
	if err := EncodeInterleaved(&buf, cfg, pcm); err != nil {
		t.Fatalf("EncodeInterleaved: %v", err)
	}
	d, err := NewDecoder(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	checkPicturesEqual(t, d.Pictures())
	var out bytes.Buffer
	if _, err := d.WriteTo(&out); err != nil { // MD5 is non-zero here, so this verifies it too
		t.Fatalf("WriteTo: %v", err)
	}
	if !bytes.Equal(out.Bytes(), pcm) {
		t.Errorf("decoded PCM differs from input")
	}
}

// TestEncoderNoPicturesWritesNoPictureBlocks pins the empty-cover case: a
// default Config emits exactly the same metadata region as before PICTURE
// support (STREAMINFO only), so old encoding results are unchanged, and the
// decoder reports no pictures.
func TestEncoderNoPicturesWritesNoPictureBlocks(t *testing.T) {
	cfg := Config{SampleRate: 44100, Channels: 2, BitDepth: 16, CompressionLevel: 5}
	pcm := genPCM(cfg, 4096+7)

	encode := func(cfg Config) []byte {
		var buf bytes.Buffer
		enc, err := NewEncoder(&buf, cfg)
		if err != nil {
			t.Fatalf("NewEncoder: %v", err)
		}
		if _, err := enc.Write(pcm); err != nil {
			t.Fatalf("Write: %v", err)
		}
		if err := enc.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		return buf.Bytes()
	}

	plain := encode(cfg)
	withEmpty := cfg
	withEmpty.Pictures = []flac.Picture{} // non-nil but empty: same as nil
	if got := encode(withEmpty); !bytes.Equal(got, plain) {
		t.Errorf("empty Pictures slice changed the encoded output")
	}

	types := metaBlockTypes(t, plain)
	if len(types) != 1 || types[0] != 0 {
		t.Fatalf("metadata block types = %v, want [STREAMINFO] only", types)
	}
	d, err := NewDecoder(bytes.NewReader(plain))
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	if got := d.Pictures(); got != nil {
		t.Errorf("Pictures() = %v, want nil", got)
	}
}

// TestEncoderResetDropsPictures confirms Reset re-derives the metadata region
// from the new Config: a stream encoded with pictures followed by a Reset into
// a picture-free Config leaves no PICTURE blocks behind.
func TestEncoderResetDropsPictures(t *testing.T) {
	withPics := Config{
		SampleRate: 44100, Channels: 2, BitDepth: 16,
		Pictures: fixedPictures(),
	}
	plain := Config{SampleRate: 44100, Channels: 2, BitDepth: 16}
	pcm := genPCM(plain, 4096+10)

	enc, err := NewEncoder(&bytes.Buffer{}, withPics)
	if err != nil {
		t.Fatalf("NewEncoder: %v", err)
	}
	if err := enc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	var buf bytes.Buffer
	if err := enc.Reset(&buf, plain); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if _, err := enc.Write(pcm); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := enc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	types := metaBlockTypes(t, buf.Bytes())
	if len(types) != 1 || types[0] != 0 {
		t.Fatalf("metadata block types after Reset = %v, want [STREAMINFO] only", types)
	}
}

// TestDecoderRejectsMalformedPicture pins the decode-side verdict: a PICTURE
// block whose internal length fields overrun the block fails NewDecoder with a
// clear error wrapping flac.ErrUnsupported, and the tags and seek table of an
// otherwise well-formed stream are not consulted.
func TestDecoderRejectsMalformedPicture(t *testing.T) {
	cfg := Config{SampleRate: 44100, Channels: 2, BitDepth: 16, CompressionLevel: 5}
	pcm := genPCM(cfg, 4096+50)

	var buf bytes.Buffer
	if err := EncodeInterleaved(&buf, cfg, pcm); err != nil {
		t.Fatalf("EncodeInterleaved: %v", err)
	}
	stream := buf.Bytes()
	// A no-pictures stream is "fLaC" + STREAMINFO (last=1: 4-byte header +
	// 34-byte body) + audio.
	if string(stream[:4]) != flacMarker || stream[4] != 0x80 {
		t.Fatalf("unexpected layout: marker %q, first header byte %#x", stream[:4], stream[4])
	}
	siHeaderAndBody := stream[4:42]
	audio := stream[42:]

	// Malformed body: picture type 3, then MIME length 0xFF far past the body.
	badPic := []byte{0, 0, 0, 3, 0, 0, 0, 0xFF}

	var spliced bytes.Buffer
	spliced.WriteString(flacMarker)
	hdr := bytes.Clone(siHeaderAndBody)
	hdr[0] &^= 0x80 // STREAMINFO is no longer the last block
	spliced.Write(hdr)
	spliced.Write(meta.EncodeBlockHeader(true, meta.TypePicture, len(badPic))) // last=1
	spliced.Write(badPic)
	spliced.Write(audio)

	_, err := NewDecoder(bytes.NewReader(spliced.Bytes()))
	if !errors.Is(err, flac.ErrUnsupported) {
		t.Fatalf("NewDecoder error = %v, want it to wrap flac.ErrUnsupported", err)
	}
}

// TestEncoderRejectsInvalidPicture pins the encode-side validation: an empty or
// non-ASCII MIME, a non-UTF-8 description, and a picture whose block would
// exceed the 24-bit metadata length limit are all rejected when the block is
// built, before any bytes reach the sink.
func TestEncoderRejectsInvalidPicture(t *testing.T) {
	base := Config{SampleRate: 44100, Channels: 1, BitDepth: 16}
	ok := flac.Picture{Type: flac.PictureTypeFrontCover, MIME: mimePNG, Data: onePxPNG}

	emptyMIME := ok
	emptyMIME.MIME = ""
	nonASCIIMIME := ok
	nonASCIIMIME.MIME = "image/png\x80"
	controlMIME := ok
	controlMIME.MIME = "image/png\t"
	badDescription := ok
	badDescription.Description = "\xff\xfe"
	oversized := ok
	oversized.Data = make([]byte, meta.MaxMetadataBodyLen) // body alone exceeds the limit

	for _, tc := range []struct {
		name string
		pic  flac.Picture
	}{
		{"empty-mime", emptyMIME},
		{"non-ascii-mime", nonASCIIMIME},
		{"control-char-mime", controlMIME},
		{"non-utf8-description", badDescription},
		{"oversized-data", oversized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			cfg.Pictures = []flac.Picture{tc.pic}
			if _, err := NewEncoder(&bytes.Buffer{}, cfg); err == nil {
				t.Errorf("NewEncoder accepted picture %+v", tc.pic)
			}
			if err := EncodeInterleaved(&bytes.Buffer{}, cfg, genPCM(cfg, 64)); err == nil {
				t.Errorf("EncodeInterleaved accepted picture %+v", tc.pic)
			}
		})
	}

	// The URL-link MIME "-->" is printable ASCII and must be accepted.
	cfg := base
	cfg.Pictures = []flac.Picture{{Type: flac.PictureTypeOther, MIME: "-->", Data: []byte(coverURL)}}
	if _, err := NewEncoder(&bytes.Buffer{}, cfg); err != nil {
		t.Errorf("NewEncoder rejected the URL-link MIME: %v", err)
	}
}

// TestDecoderPicturesAreCopied confirms the accessor returns fresh copies:
// mutating a returned Picture's Data must not change what a later call sees.
func TestDecoderPicturesAreCopied(t *testing.T) {
	cfg := Config{
		SampleRate: 44100, Channels: 1, BitDepth: 16,
		Pictures: fixedPictures(),
	}
	var buf bytes.Buffer
	if err := EncodeInterleaved(&buf, cfg, genPCM(cfg, 64)); err != nil {
		t.Fatalf("EncodeInterleaved: %v", err)
	}
	d, err := NewDecoder(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	first := d.Pictures()
	if len(first) != 2 {
		t.Fatalf("Pictures() = %d entries, want 2", len(first))
	}
	first[0].Data[0] = 0x00 // corrupt the returned copy
	first[1].Data = nil
	second := d.Pictures()
	if !bytes.Equal(second[0].Data, onePxPNG) {
		t.Errorf("second call's PNG data changed after the first copy was mutated")
	}
	if string(second[1].Data) != coverURL {
		t.Errorf("second call's URL data = %q, want %q", second[1].Data, coverURL)
	}
}

// TestEncoderPictureDescriptionUTF8 confirms a legitimate multibyte UTF-8
// description passes validation and round-trips, so the UTF-8 guard does not
// reject real text.
func TestEncoderPictureDescriptionUTF8(t *testing.T) {
	pics := fixedPictures()
	pics[0].Description = "クロウタドリ 🐦"
	cfg := Config{
		SampleRate: 44100, Channels: 1, BitDepth: 16,
		Pictures: pics,
	}
	var buf bytes.Buffer
	if err := EncodeInterleaved(&buf, cfg, genPCM(cfg, 100)); err != nil {
		t.Fatalf("EncodeInterleaved: %v", err)
	}
	d, err := NewDecoder(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	got := d.Pictures()
	if len(got) != 2 || got[0].Description != pics[0].Description {
		t.Errorf("Pictures()[0].Description = %q, want %q", got[0].Description, pics[0].Description)
	}
}

// TestPictureErrorMessagesMentionIndex is a light guard that a multi-picture
// config failure names the offending entry, so a caller with several covers can
// find the bad one.
func TestPictureErrorMessagesMentionIndex(t *testing.T) {
	cfg := Config{SampleRate: 44100, Channels: 1, BitDepth: 16}
	cfg.Pictures = []flac.Picture{
		{Type: flac.PictureTypeFrontCover, MIME: mimePNG, Data: onePxPNG},
		{Type: flac.PictureTypeBackCover, MIME: ""},
	}
	_, err := NewEncoder(&bytes.Buffer{}, cfg)
	if err == nil || !strings.Contains(err.Error(), "picture 1") {
		t.Errorf("error = %v, want it to name picture 1", err)
	}
}
