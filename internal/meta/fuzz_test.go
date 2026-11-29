package meta

import (
	"bytes"
	"testing"

	flac "github.com/tphakala/go-flac"
	"github.com/tphakala/go-flac/internal/bitio"
)

func FuzzReadMetadata(f *testing.F) {
	f.Add([]byte("fLaC"))
	f.Add(buildStreamInfoOnly(4096, 4096, 44100, 2, 16, 0, [16]byte{}))
	// Seed the PICTURE parse path: a valid block, and one whose MIME length
	// field points past the body.
	si := flac.StreamInfo{SampleRate: 44100, Channels: 2, BitDepth: 16}
	var pic bytes.Buffer
	_ = WriteStreamHeaderEx(&pic, EncodeStreamInfo(si, 4096, 4096, 0, 0), false)
	pic.Write(EncodeBlockHeader(true, TypePicture, len(EncodePicture(frontCover()))))
	pic.Write(EncodePicture(frontCover()))
	f.Add(pic.Bytes())
	var bad bytes.Buffer
	_ = WriteStreamHeaderEx(&bad, EncodeStreamInfo(si, 4096, 4096, 0, 0), false)
	bad.Write(EncodeBlockHeader(true, TypePicture, 8))
	bad.Write([]byte{0, 0, 0, 3, 0, 0, 0, 0xFF})
	f.Add(bad.Bytes())
	f.Fuzz(func(t *testing.T, data []byte) {
		br := bitio.NewReader(bytes.NewReader(data))
		_, _ = ReadMetadata(br) // must never panic
	})
}
