package pcm

// BlockSizeMode selects how the encoder chooses the frame (block) length.
//
// A FLAC frame is an independent prediction window, so a frame length tuned to
// the local signal can compress better than one fixed length for a whole
// recording: long blocks amortize the per-frame header and let a predictor fit a
// long stationary stretch, while short blocks keep a transient or a silence/sound
// boundary from polluting a window of otherwise very different samples. This
// matters in, for example, a recording that alternates long silences with short
// sound effects, where one fixed 4096-sample frame inevitably straddles both.
type BlockSizeMode int

const (
	// BlockSizeFixed always uses 4096 samples per frame. It is the zero value, so
	// the default configuration emits the same fixed-blocksize stream as before
	// adaptive framing existed, byte for byte.
	BlockSizeFixed BlockSizeMode = iota

	// BlockSizeAdaptive chooses, for each frame, whichever of the two supported
	// legal lengths (1024 and 4096 samples) encodes the next span most cheaply,
	// based on the actual input content. Because the chosen length changes from
	// frame to frame the stream is a FLAC variable-blocksize stream: every frame
	// header carries its own block size and the absolute first-sample number, and
	// STREAMINFO records the 1024..4096 range. Decoding is fully sample-lossless
	// and every frame is independently decodable, exactly as for a fixed stream.
	// The final frame is whatever remains (at least 1 sample), so a tail shorter
	// than 1024 samples is emitted as a short last block rather than padded.
	BlockSizeAdaptive
)

// MinAdaptiveBlockSize and MaxAdaptiveBlockSize are the two frame lengths
// BlockSizeAdaptive chooses between. Both are direct FLAC block-size codes (1024
// and 4096), so the choice is signalled without an explicit block-size field.
const (
	MinAdaptiveBlockSize = 1024
	MaxAdaptiveBlockSize = 4096
)

// Config controls encoder output.
type Config struct {
	SampleRate int // samples per second, e.g. 44100
	BitDepth   int // bits per sample, e.g. 16 or 24
	Channels   int // number of channels, 1..8

	// CompressionLevel selects encoder effort from 0 (fastest) to 8 (smallest),
	// matching libFLAC's level meaning. The zero value is level 0. Levels 0-2 use
	// fixed predictors and differ only in stereo decorrelation: 0 codes channels
	// independently, 1 uses adaptive mid-side, 2 searches all stereo modes. Levels
	// 3-8 add LPC (linear predictive coding) with increasing maximum order and
	// deeper residual-partition search, so they compress progressively better.
	// Out-of-range values are clamped to 0-8.
	CompressionLevel int

	// BlockSizeMode selects fixed (the default, 4096 samples per frame) or adaptive
	// (1024/4096 chosen per frame from the content) framing. See BlockSizeMode.
	// Changing only this field from its zero value is what enables the
	// variable-blocksize stream; leaving it zero keeps all existing output
	// byte-identical.
	BlockSizeMode BlockSizeMode

	// SeekTableInterval, when > 0, makes the encoder emit a SEEKTABLE with one seek
	// point roughly every SeekTableInterval inter-channel samples (plus a point at
	// sample 0). It requires the sink to be an io.WriteSeeker. Zero (the default)
	// emits no SEEKTABLE.
	SeekTableInterval int
	// SeekTableMaxPoints caps the reserved placeholder size; zero selects a default.
	// A stream longer than SeekTableMaxPoints*SeekTableInterval samples leaves its
	// tail without seek points (still seekable via binary search).
	SeekTableMaxPoints int

	// TotalSamples, when > 0, declares the total inter-channel sample count so the
	// encoder writes STREAMINFO.total_samples into the header up front. This lets a
	// non-seekable sink (bytes.Buffer, io.Pipe) emit a finalized total_samples with
	// no seek-back. It must equal the number of samples actually written before
	// Close, which Close verifies; a mismatch is an error. The maximum is 2^36-1
	// (the FLAC 36-bit field); a larger value is rejected at construction. Leave it
	// 0 (the default) when the length is unknown up front. MD5 is unaffected (it
	// stays at the all-zero sentinel for a non-seekable streaming sink); use
	// EncodeInterleaved for an up-front MD5.
	TotalSamples uint64
}
