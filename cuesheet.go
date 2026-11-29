package flac

// CueSheet mirrors the CUESHEET metadata block: a table of contents that maps
// absolute sample positions in the stream to tracks and index points within
// them. It was designed for CD-DA rips (one FLAC file holding a whole disc),
// but the block is equally usable for any segmented recording, such as a live
// performance with one track per song: set IsCD false, leave LeadInSamples 0,
// and number the tracks from 1 with the lead-out track number 255.
//
// The last entry in Tracks is always the lead-out track, which marks the end
// of the audio (its Offset is the total sample count) and carries no index
// points. Track offsets are absolute inter-channel sample positions counted
// from the first audio sample and strictly increase; index offsets are
// relative to their track's offset.
type CueSheet struct {
	// Catalog is the media catalog number (for CD-DA, the 13-digit UPC/EAN),
	// up to 128 printable ASCII bytes. It is space-padded to 128 bytes in the
	// stream and space-trimmed when read back, so it round-trips as written.
	// Empty means no catalog number.
	Catalog string
	// LeadInSamples is the CD-DA lead-in length (typically 2 seconds, 88200
	// samples at 44.1 kHz). It has meaning only for CD-DA cue sheets; for
	// other uses it should be 0.
	LeadInSamples uint64
	// IsCD marks the cue sheet as corresponding to a Compact Disc, which
	// enables the CD-DA layout rules (lead-out track number 170, track
	// offsets divisible by 588 samples, index numbers starting at 0 or 1 and
	// increasing by 1).
	IsCD   bool
	Tracks []CueTrack
}

// CueTrack is one track of a CueSheet. The final track of a sheet is the
// lead-out: it marks the end of the audio, carries no index points, and has
// Number 170 for CD-DA or 255 otherwise.
type CueTrack struct {
	// Offset is the absolute sample position where the track starts, counted
	// from the first audio sample of the stream.
	Offset uint64
	// Number is the track number: 1..99 for CD-DA (170 for the lead-out),
	// 1..254 otherwise (255 for the lead-out). 0 is not allowed.
	Number uint8
	// ISRC is the track's International Standard Recording Code, up to 12
	// printable ASCII bytes, space-padded in the stream and space-trimmed
	// when read back. Empty means no ISRC.
	ISRC string
	// NonAudio marks a non-audio (data) track; meaningful for CD-DA only.
	NonAudio bool
	// PreEmphasis marks the CD-DA pre-emphasis flag.
	PreEmphasis bool
	// Indices are the track's index points, at least one for every
	// non-lead-out track. Index numbers are unique within a track.
	Indices []CueIndex
}

// CueIndex is one index point within a CueTrack. For CD-DA, index number 0
// is the track pre-gap and number 1 the track start.
type CueIndex struct {
	// Offset is the index point's position in samples relative to the
	// track's Offset.
	Offset uint64
	// Number is the index point number, unique within its track.
	Number uint8
}

// Locate maps an absolute sample position to its place in the cue sheet: it
// returns the index into cs.Tracks of the track containing sample, and the
// index into that track's Indices of the nearest index point at or before
// sample. A track spans [track.Offset, nextTrack.Offset), so sample positions
// before the first track's offset or at or beyond the lead-out offset belong
// to no track and return ok == false. index is -1 when sample precedes the
// containing track's first index point. A zero-value CueSheet (no tracks)
// reports ok == false for every position.
func (cs CueSheet) Locate(sample uint64) (track, index int, ok bool) {
	// The last track is the lead-out, which contains no audio.
	n := len(cs.Tracks) - 1
	if n <= 0 || sample < cs.Tracks[0].Offset || sample >= cs.Tracks[n].Offset {
		return 0, 0, false
	}
	// Track offsets strictly increase (enforced when the sheet is parsed or
	// encoded), so the containing track is the last one starting at or before
	// sample.
	track = 0
	for i := 1; i < n; i++ {
		if cs.Tracks[i].Offset > sample {
			break
		}
		track = i
	}
	index = -1
	best := uint64(0)
	for j, ix := range cs.Tracks[track].Indices {
		abs := cs.Tracks[track].Offset + ix.Offset
		if abs <= sample && (index < 0 || abs >= best) {
			index, best = j, abs
		}
	}
	return track, index, true
}
