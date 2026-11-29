package meta

import (
	"bytes"
	"errors"
	"io"
	"testing"

	flac "github.com/tphakala/go-flac"
	"github.com/tphakala/go-flac/internal/bitio"
)

// onePxPNG is a fixed 1x1 RGB PNG (73 bytes), the small cover-art sample the
// round-trip tests are built around.
var onePxPNG = []byte{
	0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 0x00, 0x00, 0x00, 0x0D,
	0x49, 0x48, 0x44, 0x52, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53, 0xDE, 0x00, 0x00, 0x00,
	0x10, 0x49, 0x44, 0x41, 0x54, 0x78, 0x9C, 0x62, 0xBA, 0xB7, 0x76, 0x1F,
	0x20, 0x00, 0x00, 0xFF, 0xFF, 0x04, 0xBE, 0x02, 0x4C, 0x78, 0x40, 0x12,
	0x97, 0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4E, 0x44, 0xAE, 0x42, 0x60,
	0x82,
}

// mimeLink is the PICTURE block MIME type marking Data as a URL rather than
// image bytes.
const mimeLink = "-->"

// frontCover and linkedCover are the fixed two-picture sample shared by the
// meta and pcm round-trip tests: an attached 1x1 PNG front cover and a
// URL-linked picture (MIME "-->"), the two shapes a player meets in practice.
func frontCover() flac.Picture {
	return flac.Picture{
		Type:        flac.PictureTypeFrontCover,
		MIME:        "image/png",
		Description: "1x1 pixel",
		Width:       1,
		Height:      1,
		Depth:       24,
		Colors:      0,
		Data:        onePxPNG,
	}
}

func linkedCover() flac.Picture {
	return flac.Picture{
		Type: flac.PictureTypeOther,
		MIME: mimeLink,
		Data: []byte("https://example.com/covers/front.png"),
	}
}

// TestEncodePictureWireFormat pins the exact byte layout against the FLAC spec
// (all fields big-endian), so a self-consistent but wrong encode/parse pair
// cannot stay green.
func TestEncodePictureWireFormat(t *testing.T) {
	pic := flac.Picture{
		Type:        flac.PictureTypeFrontCover,
		MIME:        "image/png",
		Description: "x",
		Width:       1,
		Height:      2,
		Depth:       24,
		Colors:      3,
		Data:        []byte{0xAA, 0xBB},
	}
	want := []byte{
		0x00, 0x00, 0x00, 0x03, // type 3 (front cover)
		0x00, 0x00, 0x00, 0x09, // MIME length 9
		'i', 'm', 'a', 'g', 'e', '/', 'p', 'n', 'g',
		0x00, 0x00, 0x00, 0x01, // description length 1
		'x',
		0x00, 0x00, 0x00, 0x01, // width 1
		0x00, 0x00, 0x00, 0x02, // height 2
		0x00, 0x00, 0x00, 0x18, // depth 24
		0x00, 0x00, 0x00, 0x03, // colors 3
		0x00, 0x00, 0x00, 0x02, // data length 2
		0xAA, 0xBB,
	}
	if got := EncodePicture(pic); !bytes.Equal(got, want) {
		t.Errorf("EncodePicture =\n% x\nwant\n% x", got, want)
	}
}

func TestPictureEncodeParseRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name string
		pic  flac.Picture
	}{
		{"front-cover-png", frontCover()},
		{"linked-cover", linkedCover()},
		{"all-zero-geometry", flac.Picture{Type: flac.PictureTypeBackCover, MIME: "image/jpeg", Data: []byte{0xFF, 0xD8, 0xFF}}},
		{"empty-data", flac.Picture{Type: 20, MIME: mimeLink, Description: "nothing"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := EncodePicture(tc.pic)
			got, err := parsePicture(body)
			if err != nil {
				t.Fatalf("parsePicture: %v", err)
			}
			if got.Type != tc.pic.Type || got.MIME != tc.pic.MIME || got.Description != tc.pic.Description {
				t.Errorf("fields = %+v, want %+v", got, tc.pic)
			}
			if got.Width != tc.pic.Width || got.Height != tc.pic.Height ||
				got.Depth != tc.pic.Depth || got.Colors != tc.pic.Colors {
				t.Errorf("geometry = %dx%d %dbpp %d colors, want %dx%d %dbpp %d colors",
					got.Width, got.Height, got.Depth, got.Colors,
					tc.pic.Width, tc.pic.Height, tc.pic.Depth, tc.pic.Colors)
			}
			if !bytes.Equal(got.Data, tc.pic.Data) {
				t.Errorf("data = % x, want % x", got.Data, tc.pic.Data)
			}
		})
	}
}

func TestParsePictureRejectsTruncatedFields(t *testing.T) {
	full := EncodePicture(frontCover())
	// Every strict prefix of a valid body must be rejected: cutting anywhere
	// leaves some length field or byte string short. This walks all prefixes,
	// so a parse that stops checking any single field fails here.
	for n := range len(full) {
		if _, err := parsePicture(full[:n]); err == nil {
			t.Fatalf("parsePicture accepted a %d-byte truncated body", n)
		} else if !errors.Is(err, flac.ErrUnsupported) {
			t.Fatalf("parsePicture(%d-byte body) error = %v, want it to wrap ErrUnsupported", n, err)
		}
	}
	// The full body plus trailing padding parses; trailing bytes are ignored.
	if _, err := parsePicture(append(bytes.Clone(full), 0, 0, 0)); err != nil {
		t.Fatalf("parsePicture rejected trailing padding: %v", err)
	}
}

func TestParsePictureRejectsOversizedLengthFields(t *testing.T) {
	// A body whose first length field (MIME length) claims far more than the
	// block holds must be rejected, not drive a slice out of range.
	body := EncodePicture(linkedCover())
	body[4+3]++ // bump the MIME length low byte past the end of the body
	if _, err := parsePicture(body); !errors.Is(err, flac.ErrUnsupported) {
		t.Fatalf("parsePicture error = %v, want ErrUnsupported", err)
	}
}

// buildStreamWithBlocks returns "fLaC" + STREAMINFO(last=0) + the given blocks
// (type, body), the last one flagged last=1, then a dummy audio byte.
func buildStreamWithBlocks(t *testing.T, blocks []metaBlockT) []byte {
	t.Helper()
	si := flac.StreamInfo{SampleRate: 44100, Channels: 2, BitDepth: 16}
	var buf bytes.Buffer
	if err := WriteStreamHeaderEx(&buf, EncodeStreamInfo(si, 4096, 4096, 0, 0), false); err != nil {
		t.Fatal(err)
	}
	for i, b := range blocks {
		buf.Write(EncodeBlockHeader(i == len(blocks)-1, b.btype, len(b.body)))
		buf.Write(b.body)
	}
	buf.WriteByte(0xAA) // stand-in for the first audio byte
	return buf.Bytes()
}

type metaBlockT struct {
	btype int
	body  []byte
}

func TestReadMetadataPicturesTagsAndSeekTable(t *testing.T) {
	// A stream carrying VORBIS_COMMENT, two PICTURE blocks and a SEEKTABLE:
	// every block kind must parse, and the pictures must keep their order.
	seekBody := EncodeSeekPoints([]SeekPoint{{SampleNumber: 0, ByteOffset: 0, FrameSamples: 4096}})
	stream := buildStreamWithBlocks(t, []metaBlockT{
		{TypeVorbisComment, EncodeVorbisComment("test-vendor", []string{"TITLE=x"})},
		{TypePicture, EncodePicture(frontCover())},
		{TypePicture, EncodePicture(linkedCover())},
		{TypeSeekTable, seekBody},
	})
	sm, err := ReadMetadata(bitio.NewReader(bytes.NewReader(stream)))
	if err != nil {
		t.Fatalf("ReadMetadata: %v", err)
	}
	if sm.Vendor != "test-vendor" || len(sm.Comments) != 1 || sm.Comments[0] != "TITLE=x" {
		t.Errorf("tags = %q %v, want test-vendor [TITLE=x]", sm.Vendor, sm.Comments)
	}
	if len(sm.SeekPoints) != 1 || sm.SeekPoints[0].FrameSamples != 4096 {
		t.Errorf("SeekPoints = %+v, want one point at sample 0", sm.SeekPoints)
	}
	if len(sm.Pictures) != 2 {
		t.Fatalf("Pictures = %d, want 2", len(sm.Pictures))
	}
	if sm.Pictures[0].Type != flac.PictureTypeFrontCover || !bytes.Equal(sm.Pictures[0].Data, onePxPNG) {
		t.Errorf("Pictures[0] = %+v (data %d bytes), want the front cover PNG", sm.Pictures[0].Type, len(sm.Pictures[0].Data))
	}
	if sm.Pictures[1].MIME != mimeLink || string(sm.Pictures[1].Data) != "https://example.com/covers/front.png" {
		t.Errorf("Pictures[1] = %+v, want the URL-linked cover", sm.Pictures[1])
	}
}

func TestReadMetadataRejectsMalformedPicture(t *testing.T) {
	// An internally malformed PICTURE body (a length field pointing past the
	// block) fails the metadata read with a clear error; it is not skipped the
	// way a malformed VORBIS_COMMENT is.
	bad := []byte{0, 0, 0, 3, 0, 0, 0, 0xFF} // type 3, MIME length 255, body ends
	stream := buildStreamWithBlocks(t, []metaBlockT{{TypePicture, bad}})
	_, err := ReadMetadata(bitio.NewReader(bytes.NewReader(stream)))
	if !errors.Is(err, flac.ErrUnsupported) {
		t.Fatalf("ReadMetadata error = %v, want ErrUnsupported", err)
	}
}

func TestReadMetadataTruncatedPictureIsUnexpectedEOF(t *testing.T) {
	// The block header declares a body longer than the bytes present: stream
	// truncation, surfaced as io.ErrUnexpectedEOF, not a picture parse error.
	body := EncodePicture(frontCover())
	var buf bytes.Buffer
	si := flac.StreamInfo{SampleRate: 44100, Channels: 2, BitDepth: 16}
	if err := WriteStreamHeaderEx(&buf, EncodeStreamInfo(si, 4096, 4096, 0, 0), false); err != nil {
		t.Fatal(err)
	}
	buf.Write(EncodeBlockHeader(true, TypePicture, len(body)))
	buf.Write(body[:len(body)-5]) // cut inside the declared body
	_, err := ReadMetadata(bitio.NewReader(bytes.NewReader(buf.Bytes())))
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("ReadMetadata error = %v, want io.ErrUnexpectedEOF", err)
	}
}
