package meta

import (
	"errors"
	"fmt"
	"io"

	flac "github.com/tphakala/go-flac"
	"github.com/tphakala/go-flac/internal/bitio"
)

// Metadata block types (FLAC spec). TypePadding and TypeSeekTable are exported so the
// pcm encoder can reference them when laying out the reserved metadata region.
const (
	typeStreamInfo = 0
	// TypePadding is the PADDING metadata block type.
	TypePadding = 1
	// TypeApplication is the APPLICATION metadata block type.
	TypeApplication = 2
	// TypeSeekTable is the SEEKTABLE metadata block type.
	TypeSeekTable = 3
	// TypeVorbisComment (4) is parsed for its vendor string and tags;
	// 5 CUESHEET, 6 PICTURE are recognized and skipped by length; 127 is invalid.
	typeInvalid = 127
)

// Retention limits for APPLICATION blocks. A metadata block length is 24 bits, so
// one block body is already bounded (16 MiB - 1), but a stream may carry any number
// of blocks; these caps bound the total memory ReadMetadata will retain for them
// regardless of how many blocks an untrusted stream declares. Blocks past either
// cap are consumed and dropped, in stream order, so decoding never fails over them.
const (
	// MaxApplicationBlocks is the maximum number of APPLICATION blocks retained.
	MaxApplicationBlocks = 64
	// MaxApplicationPayloadBytes is the maximum total APPLICATION payload bytes
	// retained (the 4-byte IDs are not counted against it).
	MaxApplicationPayloadBytes = 1 << 20 // 1 MiB
)

// ReadMetadata reads the stream marker (skipping a leading ID3v2 tag if present)
// and all metadata blocks, returning the STREAMINFO-derived properties. It leaves
// the reader positioned at the first audio frame.
func ReadMetadata(br *bitio.Reader) (StreamMeta, error) {
	sm, err := readMetadata(br)
	if errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF // metadata precedes audio; any EOF here is truncation
	}
	return sm, err
}

func readMetadata(br *bitio.Reader) (StreamMeta, error) {
	if err := skipID3v2AndMagic(br); err != nil {
		return StreamMeta{}, err
	}
	var sm StreamMeta
	haveStreamInfo := false
	first := true
	appBudget := MaxApplicationPayloadBytes
	for {
		last, btype, length, err := readBlockHeader(br)
		if err != nil {
			return StreamMeta{}, err
		}
		if btype == typeInvalid {
			return StreamMeta{}, fmt.Errorf("meta: invalid block type 127: %w", flac.ErrUnsupported)
		}
		if first && btype != typeStreamInfo {
			return StreamMeta{}, flac.ErrMissingStreamInfo
		}
		switch btype {
		case typeStreamInfo:
			if !first {
				return StreamMeta{}, flac.ErrMissingStreamInfo
			}
			if length != 34 {
				return StreamMeta{}, fmt.Errorf("meta: STREAMINFO length %d != 34: %w", length, flac.ErrUnsupported)
			}
			si, mnb, mxb, mxf, err := readStreamInfo(br)
			if err != nil {
				return StreamMeta{}, err
			}
			sm.Info, sm.MinBlock, sm.MaxBlock, sm.MaxFrame = si, mnb, mxb, mxf
			haveStreamInfo = true
		case TypeSeekTable:
			body, err := readBytes(br, int(length))
			if err != nil {
				return StreamMeta{}, err
			}
			pts, err := parseSeekTable(body)
			if err != nil {
				return StreamMeta{}, err
			}
			sm.SeekPoints = pts
		case TypeApplication:
			app, kept, err := readApplication(br, int(length), len(sm.Applications), appBudget)
			if err != nil {
				return StreamMeta{}, err // a short read is stream truncation, not a bad block
			}
			if kept {
				sm.Applications = append(sm.Applications, app)
				appBudget -= len(app.Data)
			}
		case TypeVorbisComment:
			body, err := readBytes(br, int(length))
			if err != nil {
				return StreamMeta{}, err // a short read is stream truncation, not a bad tag block
			}
			vendor, comments, err := parseVorbisComment(body)
			if err != nil {
				// A VORBIS_COMMENT whose body is internally malformed (a length field
				// pointing past the block, an impossible count) is skipped, not fatal: the
				// block is optional non-audio metadata, and before it was parsed at all it
				// fell through to the default skip case, so failing the whole decode here
				// would newly reject files that used to decode. (SEEKTABLE, by contrast, has
				// always been parsed, so rejecting a malformed one is not a regression.) The
				// truncation case above still fails, since that is a corrupt stream.
				break
			}
			// The spec allows at most one VORBIS_COMMENT block; if a malformed stream
			// carries several, the last one read wins, matching the SEEKTABLE handling.
			sm.Vendor, sm.Comments = vendor, comments
		default:
			if err := skipBytes(br, int(length)); err != nil {
				return StreamMeta{}, err
			}
		}
		first = false
		if last {
			break
		}
	}
	if !haveStreamInfo {
		return StreamMeta{}, flac.ErrMissingStreamInfo
	}
	return sm, nil
}

// readBlockHeader reads the 4-byte metadata block header.
func readBlockHeader(br *bitio.Reader) (last bool, btype, length uint64, err error) {
	lb, err := br.ReadBits(1)
	if err != nil {
		return false, 0, 0, err
	}
	btype, err = br.ReadBits(7)
	if err != nil {
		return false, 0, 0, err
	}
	length, err = br.ReadBits(24)
	if err != nil {
		return false, 0, 0, err
	}
	return lb == 1, btype, length, nil
}

func skipBytes(br *bitio.Reader, n int) error {
	for range n {
		if _, err := br.ReadBits(8); err != nil {
			return err
		}
	}
	return nil
}

// skipID3v2AndMagic consumes an optional leading ID3v2 tag, then requires "fLaC".
func skipID3v2AndMagic(br *bitio.Reader) error {
	first4, err := readBytes(br, 4)
	if err != nil {
		return err
	}
	if string(first4[:3]) == "ID3" {
		// Already read 4 bytes ("ID3" + version major). Read version minor + flags +
		// 4 syncsafe size bytes, then skip the body.
		rest, err := readBytes(br, 6)
		if err != nil {
			return err
		}
		size := int(rest[2]&0x7F)<<21 | int(rest[3]&0x7F)<<14 | int(rest[4]&0x7F)<<7 | int(rest[5]&0x7F)
		// The flags byte (rest[1]) bit 4 marks a 10-byte footer not counted in size.
		if rest[1]&0x10 != 0 {
			size += 10
		}
		if err := skipBytes(br, size); err != nil {
			return err
		}
		first4, err = readBytes(br, 4)
		if err != nil {
			return err
		}
	}
	if string(first4) != "fLaC" {
		return fmt.Errorf("meta: bad stream marker %q: %w", first4, flac.ErrUnsupported)
	}
	return nil
}

func readBytes(br *bitio.Reader, n int) ([]byte, error) {
	out := make([]byte, n)
	for i := range out {
		b, err := br.ReadBits(8)
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return nil, err
		}
		out[i] = byte(b)
	}
	return out, nil
}

// readApplication consumes one APPLICATION block body of length bytes (the header
// has already been read) and returns it as a flac.ApplicationBlock. kept reports
// whether the block was retained: a block is dropped, but still fully consumed,
// when its body is shorter than the 4-byte ID (malformed, but not fatal — the
// block was skipped entirely before APPLICATION was parsed, so rejecting the
// stream would newly reject files that used to decode), when count blocks have
// already been retained (MaxApplicationBlocks), or when its payload would exceed
// the remaining retention budget (MaxApplicationPayloadBytes). A truncated body
// is a corrupt stream and always an error.
func readApplication(br *bitio.Reader, length, count, budget int) (app flac.ApplicationBlock, kept bool, err error) {
	if length < 4 {
		// Too short to hold the ID: consume the bytes and drop the block.
		return flac.ApplicationBlock{}, false, skipBytes(br, length)
	}
	id, err := readBytes(br, 4)
	if err != nil {
		return flac.ApplicationBlock{}, false, err
	}
	payloadLen := length - 4
	if count >= MaxApplicationBlocks || payloadLen > budget {
		// Over a retention cap: consume and drop. The payload is skipped byte-wise
		// rather than read into a buffer, so a dropped block allocates nothing.
		return flac.ApplicationBlock{}, false, skipBytes(br, payloadLen)
	}
	data, err := readBytes(br, payloadLen)
	if err != nil {
		return flac.ApplicationBlock{}, false, err
	}
	copy(app.ID[:], id)
	app.Data = data
	return app, true, nil
}
