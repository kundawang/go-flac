package meta

import (
	"encoding/binary"
	"fmt"

	flac "github.com/tphakala/go-flac"
)

// TypePicture is the PICTURE metadata block type. It carries one attached image
// (cover art) or, with the MIME type "-->", a link to an image held elsewhere.
const TypePicture = 6

// pictureFixedLen is the size of a PICTURE body with empty MIME, description and
// data: type, three string/data length fields, the four image geometry fields.
const pictureFixedLen = 4 + 4 + 4 + 4 + 4 + 4 + 4 + 4

// EncodePicture builds a FLAC PICTURE block body. Every field is big-endian
// (unlike VORBIS_COMMENT, whose lengths are little-endian): 32-bit picture
// type, 32-bit MIME length and MIME bytes, 32-bit description length and
// description bytes, 32-bit width, height, color depth and palette size, then
// the 32-bit data length and the image (or URL) bytes. Layout mirrors
// parsePicture.
func EncodePicture(p flac.Picture) []byte {
	size := pictureFixedLen + len(p.MIME) + len(p.Description) + len(p.Data)
	out := make([]byte, size)
	off := 0
	binary.BigEndian.PutUint32(out[off:], p.Type)
	off += 4
	binary.BigEndian.PutUint32(out[off:], uint32(len(p.MIME)))
	off += 4
	off += copy(out[off:], p.MIME)
	binary.BigEndian.PutUint32(out[off:], uint32(len(p.Description)))
	off += 4
	off += copy(out[off:], p.Description)
	binary.BigEndian.PutUint32(out[off:], p.Width)
	off += 4
	binary.BigEndian.PutUint32(out[off:], p.Height)
	off += 4
	binary.BigEndian.PutUint32(out[off:], p.Depth)
	off += 4
	binary.BigEndian.PutUint32(out[off:], p.Colors)
	off += 4
	binary.BigEndian.PutUint32(out[off:], uint32(len(p.Data)))
	off += 4
	copy(out[off:], p.Data)
	return out
}

// parsePicture parses a PICTURE block body. Every length field is validated
// against the bytes remaining in the body before it drives a slice, so a
// truncated or malformed block is rejected with flac.ErrUnsupported rather
// than slicing out of range. The block length itself is the 24-bit metadata
// header field, so the body (and hence every allocation here) is already
// bounded to 16 MiB. Trailing bytes after the image data are ignored (some
// encoders pad). The returned Data aliases body, which the caller owns.
func parsePicture(body []byte) (flac.Picture, error) {
	r := body
	takeU32 := func() (uint32, bool) {
		if len(r) < 4 {
			return 0, false
		}
		v := binary.BigEndian.Uint32(r)
		r = r[4:]
		return v, true
	}
	take := func(n uint32) ([]byte, bool) {
		if uint64(n) > uint64(len(r)) {
			return nil, false
		}
		b := r[:n]
		r = r[n:]
		return b, true
	}

	var p flac.Picture
	field := "type"
	fail := func() (flac.Picture, error) {
		return flac.Picture{}, fmt.Errorf("meta: PICTURE truncated %s: %w", field, flac.ErrUnsupported)
	}

	v, ok := takeU32()
	if !ok {
		return fail()
	}
	p.Type = v

	field = "MIME length"
	mlen, ok := takeU32()
	if !ok {
		return fail()
	}
	field = "MIME string"
	mb, ok := take(mlen)
	if !ok {
		return fail()
	}
	p.MIME = string(mb)

	field = "description length"
	dlen, ok := takeU32()
	if !ok {
		return fail()
	}
	field = "description"
	db, ok := take(dlen)
	if !ok {
		return fail()
	}
	p.Description = string(db)

	field = "width"
	if p.Width, ok = takeU32(); !ok {
		return fail()
	}
	field = "height"
	if p.Height, ok = takeU32(); !ok {
		return fail()
	}
	field = "color depth"
	if p.Depth, ok = takeU32(); !ok {
		return fail()
	}
	field = "palette size"
	if p.Colors, ok = takeU32(); !ok {
		return fail()
	}

	field = "data length"
	datalen, ok := takeU32()
	if !ok {
		return fail()
	}
	field = "image data"
	data, ok := take(datalen)
	if !ok {
		return fail()
	}
	p.Data = data
	return p, nil
}
