package meta

import (
	"bytes"
	"reflect"
	"testing"

	flac "github.com/tphakala/go-flac"
	"github.com/tphakala/go-flac/internal/bitio"
)

func FuzzReadMetadata(f *testing.F) {
	f.Add([]byte("fLaC"))
	f.Add(buildStreamInfoOnly(4096, 4096, 44100, 2, 16, 0, [16]byte{}))
	f.Fuzz(func(t *testing.T, data []byte) {
		br := bitio.NewReader(bytes.NewReader(data))
		_, _ = ReadMetadata(br) // must never panic
	})
}

// FuzzParseCueSheet fuzzes the CUESHEET body parser. Beyond never panicking,
// a body that parses and re-encodes must re-parse to the same sheet: the
// parser and encoder share validateCueSheet, so a round trip to different
// fields means the two sides disagree about the format. The encoder is
// stricter than the parser by design (it rejects catalog and ISRC bytes
// outside printable ASCII, which the parser returns verbatim, the same
// lenient-read/strict-write split as Vorbis comments), so a parse success
// that does not re-encode is expected and skipped.
func FuzzParseCueSheet(f *testing.F) {
	valid := buildCueBody(f, twoTrackCueSheet())
	f.Add(valid)
	f.Add(buildCueBody(f, &flac.CueSheet{
		Catalog:       cdTestCatalog,
		LeadInSamples: 88200,
		IsCD:          true,
		Tracks: []flac.CueTrack{
			{Offset: 0, Number: 1, Indices: []flac.CueIndex{{Offset: 0, Number: 0}, {Offset: 588, Number: 1}}},
			{Offset: 176400, Number: 170},
		},
	}))
	trunc := bytes.Clone(valid)
	f.Add(trunc[:len(trunc)/2]) // cut mid-track
	f.Fuzz(func(t *testing.T, data []byte) {
		cs, err := parseCueSheet(data) // must never panic
		if err != nil {
			return
		}
		body, err := EncodeCueSheet(&cs)
		if err != nil {
			return // strict-write rejection of a lenient-read field, see above
		}
		cs2, err := parseCueSheet(body)
		if err != nil {
			t.Fatalf("re-encoded sheet does not re-parse: %v", err)
		}
		if !reflect.DeepEqual(cs, cs2) {
			t.Fatalf("round trip mismatch:\nfirst:  %+v\nsecond: %+v", cs, cs2)
		}
	})
}
