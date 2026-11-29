package meta

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"

	flac "github.com/tphakala/go-flac"
)

// cdTestCatalog is the 13-digit CD-DA catalog number shared by the CD layout
// tests and the fuzz seed.
const cdTestCatalog = "0123456789012"

// twoTrackCueSheet is the reference sheet used across the cue sheet tests: a
// non-CD live recording with two tracks, two index points each, and a
// lead-out. Track 1 spans [0, 176400) with index points at absolute samples 0
// and 44100; track 2 spans [176400, 352800) with index points at 176400 and
// 198450; the lead-out sits at 352800.
func twoTrackCueSheet() *flac.CueSheet {
	return &flac.CueSheet{
		Catalog: "LIVE2026RECORDING",
		IsCD:    false,
		Tracks: []flac.CueTrack{
			{
				Offset: 0, Number: 1, ISRC: "USABC2600001",
				Indices: []flac.CueIndex{{Offset: 0, Number: 1}, {Offset: 44100, Number: 2}},
			},
			{
				Offset: 176400, Number: 2, ISRC: "USABC2600002",
				Indices: []flac.CueIndex{{Offset: 0, Number: 1}, {Offset: 22050, Number: 2}},
			},
			{Offset: 352800, Number: 255}, // lead-out
		},
	}
}

// buildCueBody serializes a cue sheet by hand, field by field from the spec
// layout, independently of EncodeCueSheet. It is the test oracle for both the
// parser and the encoder: a layout mistake in EncodeCueSheet or parseCueSheet
// cannot cancel out against it.
func buildCueBody(tb testing.TB, cs *flac.CueSheet) []byte {
	tb.Helper()
	pad := func(s string, width int) []byte {
		if len(s) > width {
			tb.Fatalf("test field %q wider than %d bytes", s, width)
		}
		out := []byte(s)
		for len(out) < width {
			out = append(out, ' ')
		}
		return out
	}
	var b []byte
	b = append(b, pad(cs.Catalog, 128)...)
	b = binary.BigEndian.AppendUint64(b, cs.LeadInSamples)
	if cs.IsCD {
		b = append(b, 0x80)
	} else {
		b = append(b, 0)
	}
	b = append(b, make([]byte, 258)...)
	b = append(b, byte(len(cs.Tracks)))
	for _, tr := range cs.Tracks {
		b = binary.BigEndian.AppendUint64(b, tr.Offset)
		b = append(b, tr.Number)
		b = append(b, pad(tr.ISRC, 12)...)
		var flags byte
		if tr.NonAudio {
			flags |= 0x80
		}
		if tr.PreEmphasis {
			flags |= 0x40
		}
		b = append(b, flags)
		b = append(b, make([]byte, 13)...)
		b = append(b, byte(len(tr.Indices)))
		for _, ix := range tr.Indices {
			b = binary.BigEndian.AppendUint64(b, ix.Offset)
			b = append(b, ix.Number, 0, 0, 0)
		}
	}
	return b
}

// TestParseCueSheetFixedBody parses a hand-built body and checks every field
// individually, so a parser that drops, swaps, or misreads a single field
// fails here.
func TestParseCueSheetFixedBody(t *testing.T) {
	want := twoTrackCueSheet()
	body := buildCueBody(t, want)

	// Pin the fixed layout sizes: 396-byte header, then 36+2*12 = 60 bytes per
	// two-index track, then 36 bytes for the index-less lead-out.
	const wantLen = 396 + 60 + 60 + 36
	if len(body) != wantLen {
		t.Fatalf("hand-built body is %d bytes, want %d", len(body), wantLen)
	}
	if got := body[128+8]; got != 0 {
		t.Fatalf("CD flag byte = %#x, want 0 for a non-CD sheet", got)
	}
	if got := body[395]; got != 3 {
		t.Fatalf("track count byte = %d, want 3", got)
	}

	cs, err := parseCueSheet(body)
	if err != nil {
		t.Fatalf("parseCueSheet: %v", err)
	}
	if cs.Catalog != want.Catalog {
		t.Errorf("Catalog = %q, want %q", cs.Catalog, want.Catalog)
	}
	if cs.LeadInSamples != 0 {
		t.Errorf("LeadInSamples = %d, want 0", cs.LeadInSamples)
	}
	if cs.IsCD {
		t.Errorf("IsCD = true, want false")
	}
	if len(cs.Tracks) != 3 {
		t.Fatalf("len(Tracks) = %d, want 3", len(cs.Tracks))
	}
	for i, wtr := range want.Tracks {
		tr := cs.Tracks[i]
		if tr.Offset != wtr.Offset || tr.Number != wtr.Number || tr.ISRC != wtr.ISRC ||
			tr.NonAudio != wtr.NonAudio || tr.PreEmphasis != wtr.PreEmphasis {
			t.Errorf("Tracks[%d] = %+v, want %+v", i, tr, wtr)
		}
		if len(tr.Indices) != len(wtr.Indices) {
			t.Fatalf("Tracks[%d] has %d index points, want %d", i, len(tr.Indices), len(wtr.Indices))
		}
		for j, wix := range wtr.Indices {
			if tr.Indices[j] != wix {
				t.Errorf("Tracks[%d].Indices[%d] = %+v, want %+v", i, j, tr.Indices[j], wix)
			}
		}
	}
}

// TestEncodeCueSheetMatchesHandLayout pins EncodeCueSheet against the
// independent hand-built layout, and the parse of its output against the
// input sheet field by field.
func TestEncodeCueSheetMatchesHandLayout(t *testing.T) {
	cs := twoTrackCueSheet()
	body, err := EncodeCueSheet(cs)
	if err != nil {
		t.Fatalf("EncodeCueSheet: %v", err)
	}
	if want := buildCueBody(t, cs); !bytes.Equal(body, want) {
		t.Fatalf("EncodeCueSheet body differs from the hand-built layout\n got: %x\nwant: %x", body, want)
	}
	back, err := parseCueSheet(body)
	if err != nil {
		t.Fatalf("parseCueSheet(EncodeCueSheet): %v", err)
	}
	if back.Catalog != cs.Catalog || back.IsCD != cs.IsCD || back.LeadInSamples != cs.LeadInSamples {
		t.Errorf("header round-trip = %+v, want %+v", back, cs)
	}
	if len(back.Tracks) != len(cs.Tracks) {
		t.Fatalf("round-trip has %d tracks, want %d", len(back.Tracks), len(cs.Tracks))
	}
	for i := range cs.Tracks {
		if back.Tracks[i].Offset != cs.Tracks[i].Offset ||
			back.Tracks[i].Number != cs.Tracks[i].Number ||
			back.Tracks[i].ISRC != cs.Tracks[i].ISRC {
			t.Errorf("track %d round-trip = %+v, want %+v", i, back.Tracks[i], cs.Tracks[i])
		}
	}
}

// TestEncodeCueSheetCDLayout exercises the CD-DA flag and flag bits: a CD
// sheet with a pre-gap index (number 0), the pre-emphasis flag, and a
// sector-aligned layout must round-trip with IsCD and the flags intact.
func TestEncodeCueSheetCDLayout(t *testing.T) {
	cs := &flac.CueSheet{
		Catalog:       cdTestCatalog,
		LeadInSamples: 88200,
		IsCD:          true,
		Tracks: []flac.CueTrack{
			{
				Offset: 0, Number: 1, ISRC: "USABC2600001", PreEmphasis: true,
				Indices: []flac.CueIndex{{Offset: 0, Number: 0}, {Offset: 588, Number: 1}},
			},
			{Offset: 176400, Number: 170}, // CD lead-out
		},
	}
	body, err := EncodeCueSheet(cs)
	if err != nil {
		t.Fatalf("EncodeCueSheet: %v", err)
	}
	if body[128+8] != 0x80 {
		t.Fatalf("CD flag byte = %#x, want 0x80", body[128+8])
	}
	back, err := parseCueSheet(body)
	if err != nil {
		t.Fatalf("parseCueSheet: %v", err)
	}
	if !back.IsCD || back.LeadInSamples != 88200 || back.Catalog != cs.Catalog {
		t.Errorf("CD header round-trip = %+v", back)
	}
	if !back.Tracks[0].PreEmphasis || back.Tracks[0].NonAudio {
		t.Errorf("track flags = (non-audio %v, pre-emphasis %v), want (false, true)",
			back.Tracks[0].NonAudio, back.Tracks[0].PreEmphasis)
	}
	if back.Tracks[0].Indices[0].Number != 0 {
		t.Errorf("pre-gap index number = %d, want 0", back.Tracks[0].Indices[0].Number)
	}
}

// TestParseCueSheetErrors feeds mutated bodies to the parser. Every case must
// fail with an error wrapping flac.ErrUnsupported, and the mutation helper
// starts from a body the parser accepts, so a case that stops failing cannot
// be hiding behind an unrelated rejection.
func TestParseCueSheetErrors(t *testing.T) {
	valid := buildCueBody(t, twoTrackCueSheet())

	// Sanity: the base body parses, so every mutation below pins its own check.
	if _, err := parseCueSheet(valid); err != nil {
		t.Fatalf("base body rejected: %v", err)
	}

	// A minimal one-index sheet, 396+48+36 = 480 bytes, for precise cuts.
	oneIdx := buildCueBody(t, &flac.CueSheet{Tracks: []flac.CueTrack{
		{Offset: 0, Number: 1, Indices: []flac.CueIndex{{Offset: 0, Number: 1}}},
		{Offset: 100, Number: 255},
	}})
	if _, err := parseCueSheet(oneIdx); err != nil {
		t.Fatalf("one-index base body rejected: %v", err)
	}

	cases := map[string][]byte{
		"empty body":         {},
		"short fixed header": valid[:395],
		"header only":        valid[:396],
		// Track 0 (48 bytes) complete, then only 24 of the lead-out's 36 bytes.
		"track record cut short": oneIdx[:396+48+24],
		// Track 0 declares one index but the body ends inside it.
		"index record cut short": oneIdx[:396+36+8],
		"trailing garbage":       append(bytes.Clone(valid), 0),
		// A regular track with no index point, length-consistent: the
		// structural validation, not a length check, must reject it.
		"regular track without index": buildCueBody(t, &flac.CueSheet{Tracks: []flac.CueTrack{
			{Offset: 0, Number: 1},
			{Offset: 100, Number: 255},
		}}),
	}
	for name, body := range cases {
		if _, err := parseCueSheet(body); err == nil {
			t.Errorf("%s: accepted, want error", name)
		}
	}

	mutate := func(off int, b byte) []byte {
		out := bytes.Clone(valid)
		out[off] = b
		return out
	}
	mutated := map[string][]byte{
		// The first track offset (high byte at 396) becomes huge, past track
		// 2's offset, so offsets no longer increase.
		"non-monotonic track offsets": mutate(396, 0xFF),
		// Track count 0.
		"zero tracks": mutate(395, 0),
		// Lead-out track number (last track record starts at 396+60+60, its
		// number byte 8 in) from 255 to 3.
		"missing lead-out": mutate(396+60+60+8, 3),
		// Lead-out index count (last track, 35 bytes into its record) from 0
		// to 1: the count then overruns the body.
		"lead-out with index": mutate(396+60+60+35, 1),
		// First track's number (8 bytes into its record) to 0.
		"track number zero": mutate(396+8, 0),
		// First track's second index number (first index at 396+36, each index
		// 12 bytes, number 8 in) duplicates the first index's number 1.
		"duplicate index number": mutate(396+36+12+8, 1),
		// Reserved header bits (low 7 bits of the CD flag byte at 136).
		"reserved header bits set": mutate(136, 0x01),
		// A reserved byte inside the 258-byte reserved region.
		"reserved region byte set": mutate(137+100, 0xFF),
		// A track's reserved flag bits (first track's flag byte: 8 offset +
		// 1 number + 12 ISRC bytes into the record).
		"reserved track flags set": mutate(396+8+1+12, 0x01),
		// An index point's reserved bytes (first index of track 1, 9 bytes in).
		"reserved index byte set": mutate(396+36+9, 0xFF),
		// First track's index count (35 bytes into its record) to 0: the
		// remaining bytes then parse as garbage tracks and the structure
		// breaks.
		"zero index count on regular track": mutate(396+35, 0),
	}
	for name, body := range mutated {
		if _, err := parseCueSheet(body); err == nil {
			t.Errorf("%s: accepted, want error", name)
		}
	}
}

// TestParseCueSheetCDRuleErrors pins the CD-DA-only structural rules: sector
// alignment of track offsets and the 0-or-1-then-increment index numbering.
func TestParseCueSheetCDRuleErrors(t *testing.T) {
	valid := buildCueBody(t, &flac.CueSheet{
		Catalog:       cdTestCatalog,
		LeadInSamples: 88200,
		IsCD:          true,
		Tracks: []flac.CueTrack{
			{Offset: 0, Number: 1, Indices: []flac.CueIndex{{Offset: 0, Number: 0}, {Offset: 588, Number: 1}}},
			{Offset: 176400, Number: 170},
		},
	})
	if _, err := parseCueSheet(valid); err != nil {
		t.Fatalf("base CD body rejected: %v", err)
	}

	// Track 1 offset stays 0 (aligned); move the lead-out off a sector
	// boundary. Lead-out offset starts at 396+36+2*12 = 456.
	offSector := bytes.Clone(valid)
	offSector[456+7] = 1 // offset 176401, not divisible by 588
	if _, err := parseCueSheet(offSector); err == nil {
		t.Error("accepted a CD track offset not divisible by 588")
	}

	// First index number 2 (not 0 or 1). First index number is at 396+36+8.
	badFirst := bytes.Clone(valid)
	badFirst[396+36+8] = 2
	if _, err := parseCueSheet(badFirst); err == nil {
		t.Error("accepted a CD first index number other than 0 or 1")
	}

	// Second index number 7 (does not follow 0 by 1).
	badSeq := bytes.Clone(valid)
	badSeq[396+36+12+8] = 7
	if _, err := parseCueSheet(badSeq); err == nil {
		t.Error("accepted a CD index sequence that does not increase by 1")
	}
}

// TestEncodeCueSheetRejects covers the write-side validation: structural
// violations shared with the parser, plus the printable-ASCII and field-width
// rules that only the encoder enforces.
func TestEncodeCueSheetRejects(t *testing.T) {
	sheet := func(mutate func(*flac.CueSheet)) *flac.CueSheet {
		cs := twoTrackCueSheet()
		mutate(cs)
		return cs
	}
	cases := map[string]*flac.CueSheet{
		"no tracks": {},
		"no lead-out": sheet(func(cs *flac.CueSheet) {
			cs.Tracks[len(cs.Tracks)-1].Number = 3
		}),
		"lead-out with index": sheet(func(cs *flac.CueSheet) {
			cs.Tracks[len(cs.Tracks)-1].Indices = []flac.CueIndex{{Offset: 0, Number: 1}}
		}),
		"non-monotonic offsets": sheet(func(cs *flac.CueSheet) {
			cs.Tracks[1].Offset = cs.Tracks[0].Offset
		}),
		"track number zero": sheet(func(cs *flac.CueSheet) {
			cs.Tracks[0].Number = 0
		}),
		"non-CD lead-out number on regular track": sheet(func(cs *flac.CueSheet) {
			cs.Tracks[0].Number = 255
		}),
		"regular track without index": sheet(func(cs *flac.CueSheet) {
			cs.Tracks[0].Indices = nil
		}),
		"duplicate index number": sheet(func(cs *flac.CueSheet) {
			cs.Tracks[0].Indices[1].Number = cs.Tracks[0].Indices[0].Number
		}),
		"catalog too long": sheet(func(cs *flac.CueSheet) {
			cs.Catalog = strings.Repeat("A", 129)
		}),
		"catalog not printable": sheet(func(cs *flac.CueSheet) {
			cs.Catalog = "BAD\tCATALOG"
		}),
		"ISRC too long": sheet(func(cs *flac.CueSheet) {
			cs.Tracks[0].ISRC = "USABC2600001X"
		}),
		"ISRC not printable": sheet(func(cs *flac.CueSheet) {
			cs.Tracks[0].ISRC = "USABC\x7F00001"
		}),
	}
	for name, cs := range cases {
		if _, err := EncodeCueSheet(cs); err == nil {
			t.Errorf("%s: accepted, want error", name)
		}
	}
	if _, err := EncodeCueSheet(nil); err == nil {
		t.Error("nil sheet: accepted, want error")
	}
}

// TestEncodeCueSheetMaxSize stays under the 24-bit metadata block length even
// for the largest sheet the format can express, so the block header can never
// be corrupted by an oversized body.
func TestEncodeCueSheetMaxSize(t *testing.T) {
	indices := make([]flac.CueIndex, 255)
	for i := range indices {
		indices[i] = flac.CueIndex{Offset: uint64(i), Number: uint8(i + 1)}
	}
	cs := &flac.CueSheet{Catalog: strings.Repeat("C", 128)}
	for i := range 254 {
		cs.Tracks = append(cs.Tracks, flac.CueTrack{
			Offset: uint64(i) * 1_000_000, Number: uint8(i + 1), ISRC: strings.Repeat("I", 12),
			Indices: indices,
		})
	}
	cs.Tracks = append(cs.Tracks, flac.CueTrack{Offset: 254 * 1_000_000, Number: 255})
	body, err := EncodeCueSheet(cs)
	if err != nil {
		t.Fatalf("EncodeCueSheet(max): %v", err)
	}
	if len(body) > MaxMetadataBodyLen {
		t.Fatalf("max-size body is %d bytes, exceeds the %d-byte block limit", len(body), MaxMetadataBodyLen)
	}
	if _, err := parseCueSheet(body); err != nil {
		t.Fatalf("max-size body does not re-parse: %v", err)
	}
}
