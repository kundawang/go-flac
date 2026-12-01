package flac

import (
	"errors"
	"fmt"
	"io"

	"github.com/tphakala/go-flac/internal/retag"
)

// RewriteTagsConfig configures RewriteTags: the replacement VORBIS_COMMENT block.
// An empty Tags list is legal and produces a comment block carrying only the
// vendor string. Tags are written in the given order; duplicate names are allowed
// and their order is preserved.
type RewriteTagsConfig struct {
	// Vendor sets the VORBIS_COMMENT vendor string, which must be valid UTF-8. When
	// empty, the source stream's vendor is kept if its VORBIS_COMMENT block is
	// parseable; otherwise the library default "go-flac <Version>" is used.
	Vendor string
	// Tags are the replacement "NAME=value" fields. Each Name must be ASCII
	// 0x20..0x7D excluding '=' and each Value must be valid UTF-8.
	Tags []Tag
}

// RewriteTags copies the FLAC stream from r to w with its VORBIS_COMMENT block
// replaced by the one described in cfg, without decoding or re-encoding any audio.
// The compressed frames are streamed through byte-for-byte, so frame CRCs and the
// STREAMINFO MD5 stay valid; STREAMINFO, SEEKTABLE, PADDING, PICTURE, APPLICATION,
// CUESHEET and any other metadata block not asked to change are preserved, with
// block lengths and last-block flags corrected for the new comment size.
//
// A stream without a VORBIS_COMMENT block gains one immediately after STREAMINFO.
// The replacement block is built and validated before anything is written, so an
// invalid tag (ErrUnsupported), non-UTF-8 text, or a block that would exceed the
// 24-bit metadata length limit fails without touching w; the source r is never
// modified. A truncated or otherwise malformed source is reported via
// ErrMissingStreamInfo, ErrUnsupported, or io.ErrUnexpectedEOF, likewise before any
// partial output can be mistaken for a finished file; a sink write failure is
// returned wrapped and may leave w holding the bytes written up to that point.
//
// It returns the number of bytes written to w.
func RewriteTags(w io.Writer, r io.Reader, cfg RewriteTagsConfig) (int64, error) {
	if w == nil {
		return 0, errors.New("go-flac: RewriteTags: nil writer")
	}
	if r == nil {
		return 0, errors.New("go-flac: RewriteTags: nil reader")
	}
	opts := retag.Options{
		Vendor:        cfg.Vendor,
		DefaultVendor: "go-flac " + Version,
		Tags:          make([]retag.Tag, len(cfg.Tags)),
	}
	for i, t := range cfg.Tags {
		opts.Tags[i] = retag.Tag{Name: t.Name, Value: t.Value}
	}
	n, err := retag.Rewrite(w, r, opts)
	if err != nil {
		return n, mapRetagError(err)
	}
	return n, nil
}

// mapRetagError translates the internal package's sentinels onto the root
// package's public ones so callers keep testing against flac.Err* rather than an
// internal import path. Both the descriptive inner error and the public sentinel
// are kept in the chain (errors.Is matches the sentinel, Error() keeps the
// message); io errors (including io.ErrUnexpectedEOF) pass through re-prefixed.
func mapRetagError(err error) error {
	switch {
	case errors.Is(err, retag.ErrMissingStreamInfo):
		return fmt.Errorf("go-flac: %w (%w)", err, ErrMissingStreamInfo)
	case errors.Is(err, retag.ErrUnsupported):
		return fmt.Errorf("go-flac: %w (%w)", err, ErrUnsupported)
	default:
		return fmt.Errorf("go-flac: %w", err)
	}
}
