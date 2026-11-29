package meta

import (
	"encoding/binary"
	"fmt"
	"strings"

	flac "github.com/tphakala/go-flac"
)

// TypeCueSheet is the CUESHEET metadata block type. It carries the stream's
// table of contents: a media catalog number plus per-track offsets and index
// points, all in absolute sample positions.
const TypeCueSheet = 5

// CUESHEET body layout (RFC 9639 section 8.6), all integers big-endian:
//
//	128 bytes  media catalog number (printable ASCII, space-padded)
//	8 bytes    number of lead-in samples (CD-DA only)
//	1 bit      CD-DA flag, 7 bits reserved (zero)
//	258 bytes  reserved (zero)
//	1 byte     number of tracks (at least 1: the lead-out track)
//	per track (36 bytes + 12 per index point):
//	  8 bytes  track offset in samples from the first audio sample
//	  1 byte   track number
//	  12 bytes ISRC (printable ASCII, space-padded)
//	  1 bit    non-audio flag, 1 bit pre-emphasis flag, 6 bits reserved (zero)
//	  13 bytes reserved (zero)
//	  1 byte   number of index points
//	per index point:
//	  8 bytes  offset in samples relative to the track offset
//	  1 byte   index point number
//	  3 bytes  reserved (zero)
const (
	cueSheetHeaderLen = 128 + 8 + 1 + 258 + 1 // 396
	cueTrackLen       = 8 + 1 + 12 + 1 + 13 + 1
	cueIndexLen       = 8 + 1 + 3

	cueCatalogLen = 128
	cueISRCLen    = 12

	// cueLeadOutCD and cueLeadOutNonCD are the lead-out track numbers for
	// CD-DA and non-CD cue sheets (RFC 9639 section 8.6).
	cueLeadOutCD    = 170
	cueLeadOutNonCD = 255

	// cueCDSectorSamples is the CD-DA sector size in samples; every CD track
	// offset must be a whole number of sectors.
	cueCDSectorSamples = 588
)

// parseCueSheet parses a CUESHEET block body. The body length must match the
// track and index counts exactly, every reserved field must be zero, and the
// structure must satisfy validateCueSheet (strictly increasing track offsets,
// a final lead-out track, at least one index point per regular track). Any
// violation is reported as flac.ErrUnsupported. A body cut short by the
// stream is caught by the caller's read before parseCueSheet runs; a count
// that overruns the body it was given is reported here.
func parseCueSheet(body []byte) (flac.CueSheet, error) {
	var cs flac.CueSheet
	if len(body) < cueSheetHeaderLen {
		return cs, fmt.Errorf("meta: CUESHEET body %d bytes, shorter than the %d-byte fixed header: %w", len(body), cueSheetHeaderLen, flac.ErrUnsupported)
	}
	// The catalog is space-padded on disk; trim the padding so the value
	// round-trips as the encoder was given it. Bytes are returned verbatim
	// otherwise (the decoder does not enforce the printable-ASCII rule, the
	// same leniency the Vorbis comment reader applies to tag values).
	cs.Catalog = strings.TrimRight(string(body[:cueCatalogLen]), " ")
	cs.LeadInSamples = binary.BigEndian.Uint64(body[cueCatalogLen:])
	flags := body[cueCatalogLen+8]
	if flags&0x7F != 0 {
		return cs, fmt.Errorf("meta: CUESHEET reserved header bits are non-zero: %w", flac.ErrUnsupported)
	}
	cs.IsCD = flags&0x80 != 0
	for i, b := range body[cueCatalogLen+9 : cueSheetHeaderLen-1] {
		if b != 0 {
			return cs, fmt.Errorf("meta: CUESHEET reserved byte %d is non-zero: %w", i, flac.ErrUnsupported)
		}
	}
	numTracks := int(body[cueSheetHeaderLen-1])
	if numTracks == 0 {
		return cs, fmt.Errorf("meta: CUESHEET declares no tracks (at least the lead-out is required): %w", flac.ErrUnsupported)
	}
	// Each track costs at least cueTrackLen bytes, so a track count larger
	// than what remains cannot be satisfied; checking here keeps the
	// allocation below proportional to the bytes actually present.
	rest := body[cueSheetHeaderLen:]
	if numTracks > len(rest)/cueTrackLen {
		return cs, fmt.Errorf("meta: CUESHEET declares %d tracks but %d bytes remain: %w", numTracks, len(rest), flac.ErrUnsupported)
	}
	cs.Tracks = make([]flac.CueTrack, 0, numTracks)
	for i := range numTracks {
		// The count precheck above only bounds numTracks against cueTrackLen;
		// variable-length index records consume a variable share of the body,
		// so each track record must be re-checked against what remains.
		if len(rest) < cueTrackLen {
			return cs, fmt.Errorf("meta: CUESHEET track %d record cut short (%d bytes remain): %w", i, len(rest), flac.ErrUnsupported)
		}
		var tr flac.CueTrack
		tr.Offset = binary.BigEndian.Uint64(rest)
		tr.Number = rest[8]
		tr.ISRC = strings.TrimRight(string(rest[9:9+cueISRCLen]), " ")
		tflags := rest[9+cueISRCLen]
		if tflags&0x3F != 0 {
			return cs, fmt.Errorf("meta: CUESHEET track %d reserved flag bits are non-zero: %w", i, flac.ErrUnsupported)
		}
		tr.NonAudio = tflags&0x80 != 0
		tr.PreEmphasis = tflags&0x40 != 0
		for j, b := range rest[9+cueISRCLen+1 : cueTrackLen-1] {
			if b != 0 {
				return cs, fmt.Errorf("meta: CUESHEET track %d reserved byte %d is non-zero: %w", i, j, flac.ErrUnsupported)
			}
		}
		numIndices := int(rest[cueTrackLen-1])
		rest = rest[cueTrackLen:]
		if numIndices > len(rest)/cueIndexLen {
			return cs, fmt.Errorf("meta: CUESHEET track %d declares %d index points but %d bytes remain: %w", i, numIndices, len(rest), flac.ErrUnsupported)
		}
		tr.Indices = make([]flac.CueIndex, 0, numIndices)
		for range numIndices {
			for j, b := range rest[9:cueIndexLen] {
				if b != 0 {
					return cs, fmt.Errorf("meta: CUESHEET track %d index reserved byte %d is non-zero: %w", i, j, flac.ErrUnsupported)
				}
			}
			tr.Indices = append(tr.Indices, flac.CueIndex{
				Offset: binary.BigEndian.Uint64(rest),
				Number: rest[8],
			})
			rest = rest[cueIndexLen:]
		}
		cs.Tracks = append(cs.Tracks, tr)
	}
	// The block length must account for every byte: trailing bytes mean the
	// declared counts and the block header disagree.
	if len(rest) != 0 {
		return cs, fmt.Errorf("meta: CUESHEET has %d trailing bytes after the last track: %w", len(rest), flac.ErrUnsupported)
	}
	if err := validateCueSheet(&cs); err != nil {
		return flac.CueSheet{}, err
	}
	return cs, nil
}

// validateCueSheet enforces the structural rules of RFC 9639 section 8.6 that
// make a cue sheet usable as a table of contents: at least one track, a final
// lead-out track (number 170 for CD-DA, 255 otherwise) with no index points,
// strictly increasing track offsets, a legal number on every regular track,
// and at least one index point per regular track with numbers unique within
// the track. CD-DA sheets additionally require sector-aligned (588-sample)
// track offsets and index numbers starting at 0 or 1 and increasing by 1.
// Both the parser and the encoder run it, so a sheet this package writes
// always re-parses, and a sheet that fails it is rejected with
// flac.ErrUnsupported on either side.
func validateCueSheet(cs *flac.CueSheet) error {
	n := len(cs.Tracks)
	if n == 0 {
		return fmt.Errorf("meta: CUESHEET has no tracks (at least the lead-out is required): %w", flac.ErrUnsupported)
	}
	if n > 255 {
		return fmt.Errorf("meta: CUESHEET has %d tracks, more than the 255 the block can carry: %w", n, flac.ErrUnsupported)
	}
	leadOut := uint8(cueLeadOutNonCD)
	if cs.IsCD {
		leadOut = cueLeadOutCD
	}
	last := cs.Tracks[n-1]
	if last.Number != leadOut {
		return fmt.Errorf("meta: CUESHEET last track number %d, want the lead-out %d: %w", last.Number, leadOut, flac.ErrUnsupported)
	}
	if len(last.Indices) != 0 {
		return fmt.Errorf("meta: CUESHEET lead-out track carries %d index points, want none: %w", len(last.Indices), flac.ErrUnsupported)
	}
	prev := uint64(0)
	for i, tr := range cs.Tracks {
		if i > 0 && tr.Offset <= prev {
			return fmt.Errorf("meta: CUESHEET track %d offset %d does not exceed the previous offset %d: %w", i, tr.Offset, prev, flac.ErrUnsupported)
		}
		prev = tr.Offset
		if len(tr.Indices) > 255 {
			return fmt.Errorf("meta: CUESHEET track %d has %d index points, more than the 255 the block can carry: %w", i, len(tr.Indices), flac.ErrUnsupported)
		}
		// CD-DA track offsets are whole 588-sample sectors; this covers the
		// lead-out too, which marks the (sector-aligned) end of the disc.
		if cs.IsCD && tr.Offset%cueCDSectorSamples != 0 {
			return fmt.Errorf("meta: CUESHEET CD track %d offset %d is not a whole number of 588-sample sectors: %w", i, tr.Offset, flac.ErrUnsupported)
		}
		if i == n-1 {
			continue // the lead-out was checked above
		}
		// A regular track number is 1..99 for CD-DA (170 is the lead-out) and
		// 1..254 otherwise (255 is the lead-out); 0 is never allowed.
		maxNumber := uint8(cueLeadOutNonCD - 1)
		if cs.IsCD {
			maxNumber = 99
		}
		if tr.Number == 0 || tr.Number > maxNumber {
			return fmt.Errorf("meta: CUESHEET track %d has illegal track number %d: %w", i, tr.Number, flac.ErrUnsupported)
		}
		if len(tr.Indices) == 0 {
			return fmt.Errorf("meta: CUESHEET track %d carries no index point: %w", i, flac.ErrUnsupported)
		}
		seen := make(map[uint8]bool, len(tr.Indices))
		var prevNum uint8
		for j, ix := range tr.Indices {
			if seen[ix.Number] {
				return fmt.Errorf("meta: CUESHEET track %d repeats index number %d: %w", i, ix.Number, flac.ErrUnsupported)
			}
			seen[ix.Number] = true
			// CD-DA: the first index of a track is 0 (the pre-gap) or 1, and
			// numbers then increase by exactly 1.
			if cs.IsCD {
				if j == 0 {
					if ix.Number > 1 {
						return fmt.Errorf("meta: CUESHEET CD track %d first index has number %d, want 0 or 1: %w", i, ix.Number, flac.ErrUnsupported)
					}
				} else if ix.Number != prevNum+1 {
					return fmt.Errorf("meta: CUESHEET CD track %d index number %d does not follow %d: %w", i, ix.Number, prevNum, flac.ErrUnsupported)
				}
			}
			prevNum = ix.Number
		}
	}
	return nil
}

// EncodeCueSheet serializes cs to a CUESHEET block body. It validates the
// structure with validateCueSheet and additionally requires the fields the
// spec restricts to printable ASCII (the catalog number and each ISRC) to
// stay within 0x20..0x7E and their 128/12-byte field widths; short values are
// space-padded. A violation returns flac.ErrUnsupported. The result never
// exceeds MaxMetadataBodyLen (the largest legal sheet, 255 tracks of 255
// index points, is about 790 KiB), so the body always fits the 24-bit block
// length.
func EncodeCueSheet(cs *flac.CueSheet) ([]byte, error) {
	if cs == nil {
		return nil, fmt.Errorf("meta: nil CUESHEET: %w", flac.ErrUnsupported)
	}
	if err := validateCueSheet(cs); err != nil {
		return nil, err
	}
	catalog, err := cuePadASCII(cs.Catalog, cueCatalogLen, "catalog number")
	if err != nil {
		return nil, err
	}
	size := cueSheetHeaderLen
	for _, tr := range cs.Tracks {
		size += cueTrackLen + len(tr.Indices)*cueIndexLen
	}
	out := make([]byte, size)
	off := 0
	off += copy(out[off:], catalog)
	binary.BigEndian.PutUint64(out[off:], cs.LeadInSamples)
	off += 8
	if cs.IsCD {
		out[off] = 0x80
	}
	off += 1 + 258 // CD flag byte (7 reserved bits) + 258 reserved bytes, all zero
	out[off] = byte(len(cs.Tracks))
	off++
	for _, tr := range cs.Tracks {
		isrc, err := cuePadASCII(tr.ISRC, cueISRCLen, "ISRC")
		if err != nil {
			return nil, err
		}
		binary.BigEndian.PutUint64(out[off:], tr.Offset)
		off += 8
		out[off] = tr.Number
		off++
		off += copy(out[off:], isrc)
		if tr.NonAudio {
			out[off] |= 0x80
		}
		if tr.PreEmphasis {
			out[off] |= 0x40
		}
		off += 1 + 13 // flag byte (6 reserved bits) + 13 reserved bytes, all zero
		out[off] = byte(len(tr.Indices))
		off++
		for _, ix := range tr.Indices {
			binary.BigEndian.PutUint64(out[off:], ix.Offset)
			off += 8
			out[off] = ix.Number
			off += 1 + 3 // number byte + 3 reserved bytes, all zero
		}
	}
	return out, nil
}

// cuePadASCII validates that s is printable ASCII (0x20..0x7E) of at most
// width bytes and returns it space-padded to width, the on-disk form of the
// CUESHEET catalog and ISRC fields.
func cuePadASCII(s string, width int, what string) (string, error) {
	if len(s) > width {
		return "", fmt.Errorf("meta: CUESHEET %s is %d bytes, more than the %d-byte field: %w", what, len(s), width, flac.ErrUnsupported)
	}
	for i := range len(s) {
		if s[i] < 0x20 || s[i] > 0x7E {
			return "", fmt.Errorf("meta: CUESHEET %s contains non-printable byte %#x: %w", what, s[i], flac.ErrUnsupported)
		}
	}
	return s + strings.Repeat(" ", width-len(s)), nil
}
