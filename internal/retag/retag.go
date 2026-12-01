// Package retag rewrites the VORBIS_COMMENT metadata block of an existing FLAC
// stream without decoding or re-encoding its audio. It copies the source to a
// sink one metadata block at a time, substituting a freshly encoded comment block
// for the original (or inserting one immediately after STREAMINFO when the source
// has none), and streams the compressed audio bytes through untouched. Every other
// metadata block (STREAMINFO, SEEKTABLE, PADDING, PICTURE, APPLICATION, CUESHEET and
// unknown blocks) is copied byte-for-byte.
//
// The package imports only the standard library so the root flac package can wrap
// it without an import cycle (the codec internals under internal/meta import the
// root package for its shared types and sentinel errors).
package retag

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"unicode/utf8"
)

// Metadata block types (FLAC spec).
const (
	typeStreamInfo    = 0
	typeVorbisComment = 4
	typeInvalid       = 127
)

// MaxMetadataBodyLen is the largest body a metadata block can carry: the block
// header's length field is 24 bits. A VORBIS_COMMENT body larger than this cannot
// be framed and must be rejected before it corrupts the header length.
const MaxMetadataBodyLen = 1<<24 - 1

// Tag is one VORBIS_COMMENT field: a case-insensitive field name and its UTF-8
// value, carried in the stream as "NAME=value". Tags are an ordered list rather
// than a map because the Vorbis comment format preserves order and permits repeated
// field names. Name must be ASCII in the range 0x20..0x7D excluding '=' (0x3D);
// Value is arbitrary UTF-8 text.
type Tag struct {
	Name  string
	Value string
}

// Options controls a Rewrite. Vendor and Tags describe the replacement
// VORBIS_COMMENT block; an empty Tags list is legal and writes a block carrying
// only the vendor string.
type Options struct {
	// Vendor is the vendor string to write. When empty, Rewrite keeps the source
	// stream's vendor if it has a parseable VORBIS_COMMENT block, and otherwise
	// falls back to DefaultVendor.
	Vendor string
	// Tags are the "NAME=value" fields written into the replacement block, in
	// order. Duplicate names are allowed and order is preserved.
	Tags []Tag
	// DefaultVendor is used when Vendor is empty and the source has no
	// parseable VORBIS_COMMENT block to inherit a vendor from. When empty the
	// literal "go-flac" is used.
	DefaultVendor string
}

var (
	// ErrMissingStreamInfo means the stream had no STREAMINFO metadata block, or it
	// did not appear first.
	ErrMissingStreamInfo = errors.New("retag: missing or misplaced STREAMINFO block")
	// ErrUnsupported marks a reserved or illegal coded value, or an unsupported
	// layout (block type 127, bad stream marker, malformed VORBIS_COMMENT).
	ErrUnsupported = errors.New("retag: unsupported or reserved bitstream value")
)

// Rewrite copies the FLAC stream read from r to w, replacing its VORBIS_COMMENT
// block with one built from opts. Audio frames are never parsed: after the
// metadata section the remainder of r is streamed to w byte-for-byte, so the
// compressed audio (and its frame CRCs) is identical in the output.
//
// When the source has no VORBIS_COMMENT block, a new one is inserted immediately
// after STREAMINFO. When it carries several (spec-illegal), the first is replaced
// and the rest are dropped, leaving exactly one comment block. Every other
// metadata block is preserved verbatim, including its body; block headers are
// re-emitted with corrected lengths and last-block flags so the output stays a
// legal FLAC stream when the comment block grows or shrinks.
//
// The replacement block is fully built and validated before anything is written,
// so an invalid tag name, non-UTF-8 value, or an oversized block fails without a
// single byte reaching w. r itself is never written to. A truncation or I/O error
// discovered mid-stream may leave w holding a partial output; the source stream is
// unaffected either way. It returns the number of bytes written to w.
func Rewrite(w io.Writer, r io.Reader, opts Options) (int64, error) {
	if w == nil {
		return 0, errors.New("retag: nil writer")
	}
	if r == nil {
		return 0, errors.New("retag: nil reader")
	}
	comments, vendorPinned, err := validateAndEncode(opts)
	if err != nil {
		return 0, err
	}

	cw := &countingWriter{w: w}
	err = rewrite(cw, r, comments, vendorPinned, opts.Vendor, opts.DefaultVendor)
	if err != nil {
		return cw.n, err
	}
	return cw.n, nil
}

// rewrite holds the streaming state machine. comments are the validated
// "NAME=value" strings; vendorPinned reports whether opts.Vendor was non-empty.
func rewrite(w *countingWriter, r io.Reader, comments []string, vendorPinned bool, vendor, defaultVendor string) error {
	br := newByteReader(r)
	preamble, err := skipID3v2AndMagic(br)
	if err != nil {
		return err
	}
	// Re-emit the consumed preamble (leading ID3v2 tag if any, then "fLaC") before
	// the rewritten metadata.
	if _, err := w.Write(preamble); err != nil {
		return fmt.Errorf("retag: write stream marker: %w", err)
	}

	insertVendor := vendor
	if insertVendor == "" {
		insertVendor = defaultVendor
		if insertVendor == "" {
			insertVendor = "go-flac"
		}
	}

	// Phase 1: read every metadata block (header and body) into a plan. Metadata
	// bodies are bounded by the 24-bit block length (16 MiB each) and are typically
	// tiny; the potentially unbounded audio is never buffered. Holding the bodies lets
	// phase 2 reorder nothing but still fix each output block's last flag and splice
	// the replacement/inserted comment while preserving every other block verbatim.
	var plan []planned
	haveStreamInfo := false
	vcSeen := false
	insertAt := -1 // plan index before which a missing comment is inserted (-1 = append)
metadataLoop:
	for {
		hdr, err := readBlockHeader(br)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return io.ErrUnexpectedEOF // metadata precedes audio; EOF here is truncation
			}
			return err
		}
		if hdr.btype == typeInvalid {
			return fmt.Errorf("retag: invalid block type 127: %w", ErrUnsupported)
		}
		isFirst := len(plan) == 0
		if isFirst && hdr.btype != typeStreamInfo {
			return ErrMissingStreamInfo
		}
		if !isFirst && hdr.btype == typeStreamInfo {
			return fmt.Errorf("retag: STREAMINFO must be the first block: %w", ErrMissingStreamInfo)
		}
		if hdr.length > MaxMetadataBodyLen {
			return fmt.Errorf("retag: metadata block length %d exceeds %d: %w", hdr.length, MaxMetadataBodyLen, ErrUnsupported)
		}
		body, err := readBody(br, hdr.length)
		if err != nil {
			return err
		}
		if hdr.btype == typeStreamInfo {
			haveStreamInfo = true
		}

		entry := planned{btype: hdr.btype, body: body}
		switch {
		case hdr.btype == typeVorbisComment && !vcSeen:
			entry.isVC = true
			vcSeen = true
		case hdr.btype == typeVorbisComment:
			entry.drop = true // spec allows at most one comment block; drop the rest
		}
		plan = append(plan, entry)

		if hdr.last {
			break metadataLoop
		}
	}
	if !haveStreamInfo {
		return ErrMissingStreamInfo
	}
	if !vcSeen {
		// Insert immediately after STREAMINFO (which is always plan[0]).
		insertAt = 1
	}

	// Determine the vendor for a replacement block before emitting anything.
	useVendor := vendor
	if !vendorPinned {
		useVendor = insertVendor
	}

	// Phase 2: emit output blocks in plan order, splicing the replacement/inserted
	// comment. A dropped duplicate contributes no output, so the last-block flag is
	// derived from each block's position among the surviving outputs.
	dropped := 0
	for _, p := range plan {
		if p.drop {
			dropped++
		}
	}
	totalOut := len(plan) - dropped
	if insertAt >= 0 {
		totalOut++ // one comment block is added
	}
	emitted := 0
	emit := func(btype int, body []byte) error {
		last := emitted == totalOut-1
		if err := writeBlock(w, btype, body, last); err != nil {
			return err
		}
		emitted++
		return nil
	}

	for i, p := range plan {
		if i == insertAt {
			if err := emit(typeVorbisComment, encodeVorbisComment(useVendor, comments)); err != nil {
				return err
			}
		}
		switch {
		case p.drop:
			// Duplicate comment: its body was read in phase 1; emit nothing.
			continue
		case p.isVC:
			v := useVendor
			if !vendorPinned {
				if oldVendor, perr := parseVendor(p.body); perr == nil && oldVendor != "" {
					v = oldVendor
				}
			}
			if err := emit(typeVorbisComment, encodeVorbisComment(v, comments)); err != nil {
				return err
			}
		default:
			hdr := encodeBlockHeader(emitted == totalOut-1, p.btype, len(p.body))
			if _, err := w.Write(hdr[:]); err != nil {
				return fmt.Errorf("retag: write metadata header: %w", err)
			}
			if _, err := w.Write(p.body); err != nil {
				return fmt.Errorf("retag: write metadata body: %w", err)
			}
			emitted++
		}
	}
	if insertAt == len(plan) {
		// STREAMINFO-only stream: the inserted comment is the final block.
		if err := emit(typeVorbisComment, encodeVorbisComment(useVendor, comments)); err != nil {
			return err
		}
	}

	// Everything from here on is compressed audio: stream it untouched. Reading via
	// br (not the underlying reader) drains bytes already buffered in br first.
	if _, err := io.Copy(w, br); err != nil {
		return fmt.Errorf("retag: copy audio frames: %w", err)
	}
	return nil
}

// planned describes one source metadata block's role in the output: a preserved
// block, the VORBIS_COMMENT to replace, or a duplicate comment to drop. body holds
// the source block's bytes, read once in phase 1.
type planned struct {
	btype int
	body  []byte
	isVC  bool
	drop  bool
}

// blockHeader is the decoded 4-byte metadata block header.
type blockHeader struct {
	last   bool
	btype  int
	length int
}

// countingWriter counts every byte successfully written to the sink.
type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// byteReader is a thin buffered reader over an io.Reader; metadata is byte aligned,
// so a plain bufio-style reader is enough and keeps this package free of the
// bit-oriented internal/bitio dependency. It is itself an io.Reader, so the final
// audio pass drains its buffer before touching the underlying source.
type byteReader struct {
	r   io.Reader
	buf [4096]byte
	off int
	end int
}

func newByteReader(r io.Reader) *byteReader { return &byteReader{r: r} }

// Read serves buffered bytes first, then refills from the underlying source.
func (b *byteReader) Read(p []byte) (int, error) {
	if b.off >= b.end {
		n, err := b.r.Read(b.buf[:])
		if n == 0 {
			return 0, err
		}
		b.off, b.end = 0, n
	}
	n := copy(p, b.buf[b.off:b.end])
	b.off += n
	return n, nil
}

// readFull fills p exactly, turning a clean io.EOF into io.ErrUnexpectedEOF so a
// metadata cut is always reported as truncation.
func (b *byteReader) readFull(p []byte) error {
	_, err := io.ReadFull(b, p)
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

func readBlockHeader(b *byteReader) (blockHeader, error) {
	var h [4]byte
	if err := b.readFull(h[:]); err != nil {
		return blockHeader{}, err
	}
	return blockHeader{
		last:   h[0]&0x80 != 0,
		btype:  int(h[0] & 0x7F),
		length: int(h[1])<<16 | int(h[2])<<8 | int(h[3]),
	}, nil
}

func readBody(b *byteReader, n int) ([]byte, error) {
	out := make([]byte, n)
	if err := b.readFull(out); err != nil {
		return nil, err
	}
	return out, nil
}

func writeBlock(w io.Writer, btype int, body []byte, last bool) error {
	if len(body) > MaxMetadataBodyLen {
		return fmt.Errorf("retag: metadata block body is %d bytes, exceeds the %d-byte limit: %w", len(body), MaxMetadataBodyLen, ErrUnsupported)
	}
	hdr := encodeBlockHeader(last, btype, len(body))
	if _, err := w.Write(hdr[:]); err != nil {
		return fmt.Errorf("retag: write metadata header: %w", err)
	}
	if _, err := w.Write(body); err != nil {
		return fmt.Errorf("retag: write metadata body: %w", err)
	}
	return nil
}

// encodeBlockHeader returns the 4-byte metadata block header: 1-bit last-block
// flag, 7-bit block type, 24-bit big-endian body length.
func encodeBlockHeader(last bool, btype, length int) [4]byte {
	b0 := byte(btype & 0x7F)
	if last {
		b0 |= 0x80
	}
	return [4]byte{b0, byte(length >> 16), byte(length >> 8), byte(length)}
}

// skipID3v2AndMagic consumes an optional leading ID3v2 tag, then requires "fLaC".
// It mirrors the decoder's preamble handling so tagged files are accepted too, and
// returns every consumed byte (the ID3v2 tag when present, followed by "fLaC") so
// the caller can copy the preamble to the output unchanged.
func skipID3v2AndMagic(b *byteReader) (preamble []byte, err error) {
	var first4 [4]byte
	if err = b.readFull(first4[:]); err != nil {
		return nil, err
	}
	preamble = append(preamble, first4[:]...)
	if string(first4[:3]) == "ID3" {
		var rest [6]byte
		if err = b.readFull(rest[:]); err != nil {
			return nil, err
		}
		preamble = append(preamble, rest[:]...)
		size := int(rest[2]&0x7F)<<21 | int(rest[3]&0x7F)<<14 | int(rest[4]&0x7F)<<7 | int(rest[5]&0x7F)
		if rest[1]&0x10 != 0 { // footer present, 10 bytes not counted in size
			size += 10
		}
		id3Body := make([]byte, size)
		if err = b.readFull(id3Body); err != nil {
			return nil, err
		}
		preamble = append(preamble, id3Body...)
		if err = b.readFull(first4[:]); err != nil {
			return nil, err
		}
		preamble = append(preamble, first4[:]...)
	}
	if string(first4[:]) != "fLaC" {
		return nil, fmt.Errorf("retag: bad stream marker %q: %w", first4[:], ErrUnsupported)
	}
	return preamble, nil
}

// validateAndEncode validates opts and returns the "NAME=value" comment strings and
// whether the vendor was pinned. It runs before any sink write, so every input error
// fails clean. The size check covers the largest body the vendor can produce: the
// inherited/default vendor is substituted later, and the empty-pinned case only
// shrinks the block relative to an insert that uses a vendor of the same byte count.
func validateAndEncode(opts Options) (comments []string, vendorPinned bool, err error) {
	if opts.Vendor != "" {
		if !utf8.ValidString(opts.Vendor) {
			return nil, false, fmt.Errorf("retag: vendor string is not valid UTF-8: %w", ErrUnsupported)
		}
		vendorPinned = true
	}

	// Accumulate in int64 (overflow-safe on 32-bit) and reject before building, so an
	// over-large Tags set fails without first allocating the whole block. Layout:
	// 4-byte vendor length, vendor, 4-byte count, then 4-byte length + bytes per
	// comment. The vendor field is counted at its real (pinned) length; when it is
	// inherited later the block can only differ by the vendor delta, which is bounded
	// separately at emit time against MaxMetadataBodyLen.
	size := int64(4) + int64(len(opts.Vendor)) + 4
	comments = make([]string, len(opts.Tags))
	for i, t := range opts.Tags {
		if err := validateTagName(t.Name); err != nil {
			return nil, false, fmt.Errorf("retag: tag %d: %w", i, err)
		}
		if !utf8.ValidString(t.Value) {
			return nil, false, fmt.Errorf("retag: tag %d (%q): value is not valid UTF-8: %w", i, t.Name, ErrUnsupported)
		}
		comments[i] = t.Name + "=" + t.Value
		size += int64(4) + int64(len(comments[i]))
	}
	if size > MaxMetadataBodyLen {
		return nil, false, fmt.Errorf("retag: VORBIS_COMMENT block is %d bytes, exceeds the %d-byte metadata block limit: %w", size, MaxMetadataBodyLen, ErrUnsupported)
	}
	return comments, vendorPinned, nil
}

// validateTagName rejects a Vorbis field name that is not ASCII 0x20..0x7D
// excluding '=' (0x3D). A rune iteration catches multi-byte or invalid UTF-8 bytes,
// which decode to a rune above 0x7D.
func validateTagName(name string) error {
	if name == "" {
		return fmt.Errorf("empty tag name: %w", ErrUnsupported)
	}
	for _, c := range name {
		if c < 0x20 || c > 0x7D || c == '=' {
			return fmt.Errorf("invalid tag name %q: Vorbis field names must be ASCII 0x20-0x7D excluding '=': %w", name, ErrUnsupported)
		}
	}
	return nil
}

// encodeVorbisComment builds a FLAC VORBIS_COMMENT block body: 32-bit LE vendor
// length, vendor bytes, 32-bit LE comment count, then per comment a 32-bit LE
// length and its UTF-8 bytes. These are the only little-endian quantities in FLAC's
// otherwise big-endian metadata; unlike Ogg Vorbis, FLAC has no framing bit.
func encodeVorbisComment(vendor string, comments []string) []byte {
	size := 4 + len(vendor) + 4
	for _, c := range comments {
		size += 4 + len(c)
	}
	out := make([]byte, size)
	off := 0
	binary.LittleEndian.PutUint32(out[off:], uint32(len(vendor)))
	off += 4
	off += copy(out[off:], vendor)
	binary.LittleEndian.PutUint32(out[off:], uint32(len(comments)))
	off += 4
	for _, c := range comments {
		binary.LittleEndian.PutUint32(out[off:], uint32(len(c)))
		off += 4
		off += copy(out[off:], c)
	}
	return out
}

// parseVendor extracts just the vendor string from a VORBIS_COMMENT body.
func parseVendor(body []byte) (string, error) {
	vendor, _, err := parseVorbisComment(body)
	return vendor, err
}

// parseVorbisComment parses a FLAC VORBIS_COMMENT block body into its vendor string
// and "NAME=value" comment strings. Every length field is checked against the bytes
// remaining, so a truncated or malformed block is rejected rather than driving an
// out-of-range slice.
func parseVorbisComment(body []byte) (vendor string, comments []string, err error) {
	r := body
	takeU32 := func() (uint32, bool) {
		if len(r) < 4 {
			return 0, false
		}
		v := binary.LittleEndian.Uint32(r)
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

	vlen, ok := takeU32()
	if !ok {
		return "", nil, fmt.Errorf("truncated vendor length: %w", ErrUnsupported)
	}
	vb, ok := take(vlen)
	if !ok {
		return "", nil, fmt.Errorf("truncated vendor string: %w", ErrUnsupported)
	}
	vendor = string(vb)

	count, ok := takeU32()
	if !ok {
		return "", nil, fmt.Errorf("truncated comment count: %w", ErrUnsupported)
	}
	if uint64(count) > uint64(len(r)/4) {
		return "", nil, fmt.Errorf("comment count %d exceeds body length: %w", count, ErrUnsupported)
	}
	comments = make([]string, 0, min(count, 1024))
	for i := range count {
		clen, ok := takeU32()
		if !ok {
			return "", nil, fmt.Errorf("truncated comment length: %w", ErrUnsupported)
		}
		cb, ok := take(clen)
		if !ok {
			return "", nil, fmt.Errorf("truncated comment %d: %w", i, ErrUnsupported)
		}
		comments = append(comments, string(cb))
	}
	return vendor, comments, nil
}
