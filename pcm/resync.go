package pcm

import (
	"errors"
	"fmt"
	"io"

	flac "github.com/tphakala/go-flac"
	"github.com/tphakala/go-flac/internal/frame"
)

// Default resync bounds applied by WithResync when a ResyncConfig field is left at
// zero. Both bound the work and memory a damaged stream can demand from the
// decoder, mirroring DefaultMaxDecodedBytes: a stream's claims never drive an
// unbounded scan or buffer.
const (
	// defaultMaxResyncScan is the most bytes, measured from the start of the frame
	// that failed to decode, that a resync scan examines before it gives up. 16 MiB
	// matches the largest frame the FLAC STREAMINFO 24-bit max-frame-size field can
	// describe (16 MiB minus 1), so a conforming stream always recovers unless the
	// damage runs to the physical end.
	defaultMaxResyncScan = 1 << 24 // 16 MiB
	// defaultMaxFalseSyncs bounds consecutive sync-looking byte pairs that fail to
	// decode to a CRC-valid frame agreeing with STREAMINFO. A false sync inside
	// compressed residual data is normal, but a long run means the scan is walking
	// noise rather than approaching a frame boundary, so the bound stops a scan that
	// would otherwise churn through the whole window decoding candidates.
	defaultMaxFalseSyncs = 4096
	// maxEmptyResyncReads bounds consecutive zero-length, nil-error source reads
	// during a scan, the same guard the bit reader applies, so a pathological source
	// that never returns data or an error cannot spin the scan forever.
	maxEmptyResyncReads = 100
)

// ResyncConfig configures the opt-in, bounded frame resync of WithResync. WithResync
// fills each zero field with the Default* constant above.
type ResyncConfig struct {
	// MaxScanBytes caps the bytes examined from the start of the frame that failed
	// to decode to the start of the first recovered frame. A scan that reaches the
	// cap without finding a valid successor stops with an error wrapping
	// flac.ErrResyncLimit. Zero selects defaultMaxResyncScan; a negative value makes
	// NewDecoder or Reset fail with an error wrapping flac.ErrUnsupported.
	MaxScanBytes int64
	// MaxFalseSyncs caps consecutive frame-sync candidates (the 0xFF 0xF8.. pair)
	// that do not decode to a CRC-valid frame agreeing with STREAMINFO, including
	// candidates that fail their CRC or format checks or carry out-of-range samples.
	// The count resets when a valid frame is recovered. Zero selects
	// defaultMaxFalseSyncs; a negative value makes NewDecoder or Reset fail with an
	// error wrapping flac.ErrUnsupported.
	MaxFalseSyncs int
}

// ResyncReport describes one completed resync, handed to the callback WithResync
// installs. Offsets are measured from the start of the FLAC stream's audio region
// (the byte after the last metadata block), so they are stable whether or not the
// source is seekable, and stay correct after a SeekToSample.
type ResyncReport struct {
	// FailedFrameOffset is the offset of the frame whose decode failed and
	// triggered the scan.
	FailedFrameOffset int64
	// RecoveredFrameOffset is the offset of the first CRC-valid frame, agreeing
	// with STREAMINFO, found during the scan.
	RecoveredFrameOffset int64
	// SkippedBytes is RecoveredFrameOffset minus FailedFrameOffset: the encoded
	// bytes discarded, including the damaged frame and any junk between it and the
	// recovered frame.
	SkippedBytes int64
	// FirstSample is the first inter-channel sample index delivered by the
	// recovered frame, derived from its coded number: the coded sample number for a
	// variable-blocksize stream, or frame number times the (fixed) block size.
	FirstSample int64
	// FalseSyncs is the number of sync-looking candidates the scan rejected before
	// the recovered frame.
	FalseSyncs int
}

// WithResync opts in to bounded, forward-only frame resync. Without it (the
// default) decoding stays strict: a frame that fails its CRC or format checks,
// decodes out of range, disagrees with STREAMINFO, or is cut short ends the decode
// with the usual error.
//
// With it, such a failure starts a resync scan instead: the decoder scans
// byte-aligned forward from the failed frame for the next complete frame that
// passes its header CRC-8 and frame CRC-16, decodes inside its bit depth, and
// declares the same sample rate, channel count and bit depth as STREAMINFO, then
// resumes normal decoding from that frame and reports the skipped byte range and
// the recovered frame's first sample to onResync. Samples covered by the skipped
// bytes are lost; the decoder does not invent them. The scan is bounded by
// cfg.MaxScanBytes and cfg.MaxFalseSyncs, and by the physical end of the source:
// hitting either bound returns an error wrapping flac.ErrResyncLimit, while a
// source that ends inside the damaged region returns flac.ErrTruncatedStream
// (wrapping io.ErrUnexpectedEOF for a cut frame), so the scan can neither loop
// forever nor allocate past the bounds.
//
// Resync works on a plain io.Reader, including a non-seekable network source: the
// bytes already buffered inside the decoder are recovered into the scan, so no
// source rewind is needed. Because frames were skipped, the end-of-stream MD5 and
// declared sample-count checks are disabled for the rest of the decode, exactly as
// after a seek; a later CRC-valid frame that disagrees with STREAMINFO is skipped
// as a false sync rather than ending the decode.
//
// onResync is called once per successful recovery, in stream order, before the
// recovered frame's PCM is returned by Read or WriteTo; it must not call back into
// the decoder. A nil callback is accepted for callers that only want recovery
// without the report. The option applies to the NewDecoder or Reset call it is
// passed to and is not remembered across a later Reset, like SkipMD5Verification.
func WithResync(cfg ResyncConfig, onResync func(ResyncReport)) DecoderOption {
	return func(d *Decoder) {
		d.resync = true
		d.resyncCfg = cfg
		d.onResync = onResync
	}
}

// resyncState holds one bounded forward scan. It is created when a frame decode
// fails on a decoder started with WithResync and discarded once a valid frame is
// recovered or the scan gives up, so none of its counters leak across recoveries.
// All offsets use the bit reader's own byte coordinate (the value BytesRead
// reports); the decoder maps them to audio-region offsets only in the report.
type resyncState struct {
	frameStart int64 // bit-reader coordinate of the frame that failed
	scanBase   int64 // bit-reader coordinate of scan[0]
	scan       []byte
	scanCap    []byte // reusable backing array for scan
	falseSyncs int    // rejected sync candidates since the scan started
	maxScan    int64
	maxFalse   int
	atEnd      bool // the underlying source returned EOF/short data
	truncated  bool // a candidate decode ran out of bytes and may need more data
	cut        bool // the triggering frame itself was cut by the source (io.ErrUnexpectedEOF)
}

// tryResync runs the bounded scan after a frame decode failed at frameStart.
// cause is the failure that triggered it; a cause wrapping io.ErrUnexpectedEOF
// means the source ended inside the failed frame, which the scan cannot recover
// bytes for, so an end-of-source scan reports a cut frame rather than a clean end.
// On success it returns nil, leaves the recovered frame decoded in d.frame, has
// repositioned d.br just past that frame, and has invoked the caller's callback;
// decodeNextFrame then packs the frame. On failure it returns a wrapped
// flac.ErrResyncLimit, flac.ErrTruncatedStream or the source I/O error and leaves
// the decoder poisoned.
func (d *Decoder) tryResync(frameStart int64, cause error) error {
	// The bit reader's current position is the true coordinate of the first seed
	// byte: the failed frame consumed header/body bytes up to here, so the
	// AppendUnread window begins after them, not at frameStart. Anchoring scanBase
	// to this position keeps every candidate's absolute coordinate exact.
	failPos := d.br.BytesRead()
	// Continue reading from whatever source the bit reader currently draws from.
	// After an earlier recovery that is a joinReader (window tail then live
	// source); always following d.br.Source() chains those joins instead of
	// re-reading the original source and duplicating or skipping bytes.
	source := d.br.Source()
	st := &resyncState{
		frameStart: frameStart,
		scanBase:   failPos,
		maxScan:    d.resyncCfg.MaxScanBytes,
		maxFalse:   d.resyncCfg.MaxFalseSyncs,
		// The failed frame may have consumed every buffered byte before hitting EOF
		// (for example a truncated header's CRC byte), leaving the scan window empty
		// with no candidate to re-find. Remember that the source already cut a frame:
		// an end-of-source scan must then report ErrTruncatedStream wrapping
		// io.ErrUnexpectedEOF, never a clean end.
		cut: errors.Is(cause, io.ErrUnexpectedEOF),
	}
	// Seed the scan with every unconsumed byte still held inside the bit reader:
	// the remainder of the failed frame already pulled from the source plus any
	// read-ahead, so a non-seekable source loses nothing. The failed frame's own
	// start is behind the read cursor and is not needed: it is lost either way. A
	// partially consumed leading byte is kept but cannot match a sync (its
	// consumed low bits are zero), so it is skipped on the first pass.
	st.scan = d.br.AppendUnread(st.scan[:0])

	for {
		// truncated is set below when a candidate cannot be completed with the bytes
		// in the window. It is deliberately not reset at the loop top: after refill
		// reports the physical end (atEnd) the retained candidate still cannot
		// complete, and the verdict must remain "cut frame", not a clean end.
		i := 0
		for i+1 < len(st.scan) {
			if st.scan[i] != 0xFF || st.scan[i+1]&0xFE != 0xF8 {
				i++
				continue
			}
			// A candidate past the byte budget is never a valid successor, even when
			// a refill overshot the bound to complete a larger read.
			if st.scanBase+int64(i)-st.frameStart >= st.maxScan {
				return d.resyncFail(st, errResyncExhausted)
			}
			d.scanRR.Reset(st.scan[i:])
			d.resyncR.Reset(&d.scanRR)
			derr := frame.Decode(&d.resyncR, d.info, &d.frame)
			if derr == nil {
				consumed := int(d.resyncR.BytesRead())
				if err := checkFrameStreamInfo("Decoder.resync", &d.frame, d.info); err != nil {
					// A CRC-valid frame from another layout is not a successor: count it
					// like a false sync and step over it.
					i += consumed
					if !st.bumpFalseSyncs() {
						return d.resyncFail(st, errResyncExhausted)
					}
					continue
				}
				return d.resumeAfter(st, source, i, consumed)
			}
			if errors.Is(derr, io.ErrUnexpectedEOF) {
				st.truncated = true
				break // refill and retry from this candidate
			}
			i++
			if !st.bumpFalseSyncs() {
				return d.resyncFail(st, errResyncExhausted)
			}
		}

		if err := st.refill(d, source, i); err != nil {
			return d.resyncFail(st, err)
		}
		if st.atEnd {
			// No more source bytes will arrive. A candidate that still cannot be
			// completed, or the original frame that was already cut, is the damaged
			// region's cut tail; otherwise the stream ended without a successor.
			if st.truncated || st.cut {
				return d.resyncFail(st, errSeekFrameCut)
			}
			return d.resyncFail(st, flac.ErrTruncatedStream)
		}
	}
}

// bumpFalseSyncs accounts for one rejected sync candidate and reports whether the
// scan may continue. It returns false once the configured consecutive-false-sync
// bound is reached. The count is per scan, so a successful recovery (which
// discards the state) restarts it.
func (st *resyncState) bumpFalseSyncs() bool {
	st.falseSyncs++
	return st.falseSyncs <= st.maxFalse
}

// refill pulls more source bytes into the scan window, discarding bytes the scan
// already examined (those before keepFrom) while retaining an unresolved
// candidate's tail so a frame spanning the edge can complete. It enforces the
// MaxScanBytes bound, keeps the reusable buffer bounded to one read block, and
// sets atEnd instead of spinning when the source has no more bytes.
func (st *resyncState) refill(d *Decoder, source io.Reader, keepFrom int) error {
	if keepFrom < 0 {
		keepFrom = 0
	}
	if keepFrom > len(st.scan) {
		keepFrom = len(st.scan)
	}
	st.scanBase += int64(keepFrom)
	tail := st.scan[keepFrom:]

	// Move the retained tail into the reusable window buffer, growing it only when
	// the tail plus a fresh block cannot fit. A distinct destination slice keeps
	// the copy independent of st.scan, so an overlapping window can never corrupt
	// itself. st.scan is re-pointed at the same backing array below.
	need := len(tail) + streamReadBlock
	if cap(st.scanCap) < need {
		st.scanCap = make([]byte, len(tail), need)
	} else {
		st.scanCap = st.scanCap[:len(tail)]
	}
	copy(st.scanCap, tail)
	st.scan = st.scanCap

	// Refuse to examine anything past the configured byte budget, measured from the
	// start of the failed frame. Everything still retained has already been checked
	// against the budget when it was first pulled.
	if st.scanBase >= st.frameStart+st.maxScan {
		return errResyncExhausted
	}
	remaining := st.frameStart + st.maxScan - st.scanBase
	want := int(min(remaining, int64(streamReadBlock)))
	old := len(st.scan)
	if cap(st.scan) < old+want {
		grown := make([]byte, old+want)
		copy(grown, st.scan)
		st.scanCap = grown
		st.scan = grown
	} else {
		st.scan = st.scan[:old+want]
	}

	// Read in a guarded loop rather than io.ReadFull: a source that repeatedly
	// returns (0, nil) must end with io.ErrNoProgress, not an infinite scan.
	n, empties := 0, 0
	var rerr error
	for n < want {
		m, err := source.Read(st.scan[old+n:])
		n += m
		if err != nil {
			rerr = err
			break
		}
		if m == 0 {
			empties++
			if empties >= maxEmptyResyncReads {
				return io.ErrNoProgress
			}
		}
	}
	st.scan = st.scan[:old+n]
	if rerr == nil {
		return nil
	}
	if errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF) {
		st.atEnd = true
		return nil
	}
	return rerr // a real source I/O error
}

// resumeAfter completes a successful recovery at scan offset i: re-arms the bit
// reader on the bytes following the recovered frame, marks the decode
// post-resync, fires the report callback, and lets decodeNextFrame pack the frame.
func (d *Decoder) resumeAfter(st *resyncState, source io.Reader, i, consumed int) error {
	recoveredOff := st.scanBase + int64(i)
	rest := st.scan[i+consumed:]
	// The rescan read from an in-memory window; continue the stream from the
	// untouched window tail followed by the live source, without rewinding it.
	d.resumeRR.Reset(rest)
	d.resumeJoin.Reset(&d.resumeRR, source)
	d.br.ResetAt(&d.resumeJoin, recoveredOff+int64(consumed))

	// Sample accounting after a gap. Fixed-blocksize frames number from zero, so the
	// first sample is frame number times the block size; variable frames carry the
	// sample number directly. init populated nominalBlock from STREAMINFO's max
	// block size. A stream that recorded none (MaxBlock == 0) is rare: on a seekable
	// source probe the first frame as the seek path does; on a forward-only source
	// the probe cannot run, so use the recovered frame's own block size, which is
	// the fixed block size for every subsequent frame.
	if d.nominalBlock <= 0 && !d.frame.VariableBlockSize {
		if d.seekable {
			if err := d.ensureNominalBlock(); err != nil {
				return d.resyncFail(st, err)
			}
		} else {
			d.nominalBlock = d.frame.BlockSize
		}
	}
	firstSample := d.firstSample(&d.frame)

	// Skipping frames makes the running MD5 and the declared sample count
	// unrepresentable, so disable the end-of-stream integrity checks for good, as a
	// seek does.
	d.resyncGap = true
	d.pending = nil

	if d.onResync != nil {
		d.onResync(ResyncReport{
			FailedFrameOffset:    st.frameStart - d.audioCoord,
			RecoveredFrameOffset: recoveredOff - d.audioCoord,
			SkippedBytes:         recoveredOff - st.frameStart,
			FirstSample:          firstSample,
			FalseSyncs:           st.falseSyncs,
		})
	}
	return nil
}

// resyncFail poisons the decoder and returns the wrapped scan-failure error. The
// bit reader's position is no longer meaningful after the scan, so the error is
// sticky like a seek failure: Read and WriteTo surface d.err rather than resume
// from an indeterminate offset.
func (d *Decoder) resyncFail(st *resyncState, cause error) error {
	var err error
	switch {
	case errors.Is(cause, flac.ErrResyncLimit):
		err = fmt.Errorf("go-flac/pcm: resync after frame at offset %d: scanned %d bytes, %d false syncs: %w",
			st.frameStart-d.audioCoord, st.scanBase+int64(len(st.scan))-st.frameStart, st.falseSyncs, cause)
	case errors.Is(cause, flac.ErrTruncatedStream):
		// errSeekFrameCut already wraps io.ErrUnexpectedEOF; the plain sentinel is
		// the end-without-successor case.
		err = fmt.Errorf("go-flac/pcm: resync after frame at offset %d: no valid successor before end of stream: %w",
			st.frameStart-d.audioCoord, cause)
	default:
		err = fmt.Errorf("go-flac/pcm: resync after frame at offset %d: %w", st.frameStart-d.audioCoord, cause)
	}
	d.err = err
	d.pending = nil
	d.br = nil
	return err
}

// joinReader reads a short in-memory prefix to EOF and then a live source. It is
// the reusable, allocation-free glue that lets the bit reader continue a stream
// from the resync window's untouched tail without seeking the source back.
type joinReader struct {
	a io.Reader
	b io.Reader
}

func (j *joinReader) Reset(a, b io.Reader) { j.a, j.b = a, b }

func (j *joinReader) Read(p []byte) (int, error) {
	if j.a != nil {
		n, err := j.a.Read(p)
		if err == io.EOF {
			j.a = nil
			if n > 0 {
				return n, nil
			}
		} else if err != nil || n > 0 {
			return n, err
		}
	}
	return j.b.Read(p)
}

// errResyncExhausted is a package value so a bound trip allocates no error.
var errResyncExhausted = fmt.Errorf("%w", flac.ErrResyncLimit)
