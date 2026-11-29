package flac

import "testing"

// locateTestSheet is a non-CD sheet with two tracks, two index points each,
// and a lead-out: track 1 spans [0, 176400) with index points at absolute
// samples 0 and 44100, track 2 spans [176400, 352800) with index points at
// 176400 and 198450, and the lead-out sits at 352800.
func locateTestSheet() CueSheet {
	return CueSheet{
		Catalog: "LIVE2026RECORDING",
		Tracks: []CueTrack{
			{
				Offset: 0, Number: 1, ISRC: "USABC2600001",
				Indices: []CueIndex{{Offset: 0, Number: 1}, {Offset: 44100, Number: 2}},
			},
			{
				Offset: 176400, Number: 2, ISRC: "USABC2600002",
				Indices: []CueIndex{{Offset: 0, Number: 1}, {Offset: 22050, Number: 2}},
			},
			{Offset: 352800, Number: 255}, // lead-out
		},
	}
}

// TestCueSheetLocate pins the interval attribution: every sample position
// maps to the track whose [offset, next offset) interval contains it, and to
// the nearest index point at or before it within that track.
func TestCueSheetLocate(t *testing.T) {
	cs := locateTestSheet()
	cases := []struct {
		sample uint64
		track  int
		index  int
		ok     bool
	}{
		{0, 0, 0, true},          // first sample of track 1, first index
		{100, 0, 0, true},        // inside track 1, before its second index
		{44099, 0, 0, true},      // just before track 1's second index
		{44100, 0, 1, true},      // exactly on track 1's second index
		{176399, 0, 1, true},     // last sample of track 1
		{176400, 1, 0, true},     // first sample of track 2
		{198449, 1, 0, true},     // just before track 2's second index
		{198450, 1, 1, true},     // exactly on track 2's second index
		{352799, 1, 1, true},     // last sample before the lead-out
		{352800, 0, 0, false},    // the lead-out itself belongs to no track
		{999999999, 0, 0, false}, // past the end
	}
	for _, c := range cases {
		track, index, ok := cs.Locate(c.sample)
		if track != c.track || index != c.index || ok != c.ok {
			t.Errorf("Locate(%d) = (%d, %d, %v), want (%d, %d, %v)",
				c.sample, track, index, ok, c.track, c.index, c.ok)
		}
	}
}

// TestCueSheetLocateEdge covers the positions a table of contents cannot
// place: a sample before the first track's offset, a track whose first index
// point lies after the sample, and an empty sheet.
func TestCueSheetLocateEdge(t *testing.T) {
	cs := CueSheet{Tracks: []CueTrack{
		{Offset: 5000, Number: 1, Indices: []CueIndex{{Offset: 1000, Number: 1}}},
		{Offset: 9000, Number: 255},
	}}
	if _, _, ok := cs.Locate(4999); ok {
		t.Error("Locate(4999) before the first track offset reported a track")
	}
	// Inside the track but before its first index point (absolute 6000): the
	// track is found, the index is -1.
	track, index, ok := cs.Locate(5500)
	if !ok || track != 0 || index != -1 {
		t.Errorf("Locate(5500) = (%d, %d, %v), want (0, -1, true)", track, index, ok)
	}
	if _, _, ok := cs.Locate(6000); !ok {
		t.Error("Locate(6000) on the first index point reported no track")
	}

	var empty CueSheet
	if _, _, ok := empty.Locate(0); ok {
		t.Error("zero-value CueSheet reported a track")
	}
	// A sheet with only a lead-out contains no audio.
	leadOutOnly := CueSheet{Tracks: []CueTrack{{Offset: 0, Number: 255}}}
	if _, _, ok := leadOutOnly.Locate(0); ok {
		t.Error("lead-out-only CueSheet reported a track")
	}
}
