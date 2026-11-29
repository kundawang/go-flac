package pcm

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	flac "github.com/tphakala/go-flac"
	"github.com/tphakala/go-flac/internal/meta"
)

// cueTestSheet is the reference table of contents for the pcm cue sheet
// tests: a non-CD live recording with two tracks, two index points each, and
// a lead-out. Track 1 spans [0, 176400) with index points at absolute samples
// 0 and 44100; track 2 spans [176400, 352800) with index points at 176400 and
// 198450; the lead-out sits at 352800.
func cueTestSheet() *flac.CueSheet {
	return &flac.CueSheet{
		Catalog: "LIVE2026RECORDING",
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

// fixedCueBody builds the CUESHEET block body for cueTestSheet as fixed
// bytes, field by field from the spec layout, without going through
// meta.EncodeCueSheet: the readback test below then verifies the decoder
// against metadata that no go-flac encoder code produced.
func fixedCueBody(t *testing.T) []byte {
	t.Helper()
	pad := func(s string, width int) []byte {
		out := []byte(s)
		for len(out) < width {
			out = append(out, ' ')
		}
		return out
	}
	var b []byte
	b = append(b, pad("LIVE2026RECORDING", 128)...) // media catalog number
	b = binary.BigEndian.AppendUint64(b, 0)         // lead-in samples (non-CD)
	b = append(b, 0)                                // CD-DA flag clear, 7 reserved bits
	b = append(b, make([]byte, 258)...)             // reserved
	b = append(b, 3)                                // two tracks + lead-out
	track := func(offset uint64, number uint8, isrc string, indices ...flac.CueIndex) {
		b = binary.BigEndian.AppendUint64(b, offset)
		b = append(b, number)
		b = append(b, pad(isrc, 12)...)
		b = append(b, 0)                   // audio track, no pre-emphasis, 6 reserved bits
		b = append(b, make([]byte, 13)...) // reserved
		b = append(b, byte(len(indices)))  // index point count
		for _, ix := range indices {
			b = binary.BigEndian.AppendUint64(b, ix.Offset)
			b = append(b, ix.Number, 0, 0, 0) // 3 reserved bytes
		}
	}
	track(0, 1, "USABC2600001", flac.CueIndex{Offset: 0, Number: 1}, flac.CueIndex{Offset: 44100, Number: 2})
	track(176400, 2, "USABC2600002", flac.CueIndex{Offset: 0, Number: 1}, flac.CueIndex{Offset: 22050, Number: 2})
	track(352800, 255, "") // lead-out, no index points
	return b
}

// spliceCueSheet inserts a CUESHEET block carrying body into a stream whose
// only metadata block is STREAMINFO (the no-tags, no-seektable layout), and
// returns the new stream. The STREAMINFO last-block flag moves to the
// CUESHEET block.
func spliceCueSheet(t *testing.T, stream, body []byte) []byte {
	t.Helper()
	if string(stream[:4]) != flacMarker || stream[4] != 0x80 {
		t.Fatalf("unexpected layout: marker %q, first header byte %#x", stream[:4], stream[4])
	}
	var out bytes.Buffer
	out.WriteString(flacMarker)
	hdr := bytes.Clone(stream[4:42]) // STREAMINFO header + 34-byte body
	hdr[0] &^= 0x80                  // STREAMINFO is no longer the last block
	out.Write(hdr)
	out.Write(meta.EncodeBlockHeader(true, meta.TypeCueSheet, len(body))) // last=1
	out.Write(body)
	out.Write(stream[42:]) // audio frames
	return out.Bytes()
}

// checkCueSheetReadback verifies got against cueTestSheet field by field, so
// a decoder that drops or misreads any single CUESHEET field fails here.
func checkCueSheetReadback(t *testing.T, got *flac.CueSheet) {
	t.Helper()
	want := cueTestSheet()
	if got == nil {
		t.Fatal("CueSheet() = nil, want the stream's table of contents")
	}
	if got.Catalog != want.Catalog {
		t.Errorf("Catalog = %q, want %q", got.Catalog, want.Catalog)
	}
	if got.LeadInSamples != 0 {
		t.Errorf("LeadInSamples = %d, want 0", got.LeadInSamples)
	}
	if got.IsCD {
		t.Errorf("IsCD = true, want false")
	}
	if len(got.Tracks) != len(want.Tracks) {
		t.Fatalf("len(Tracks) = %d, want %d", len(got.Tracks), len(want.Tracks))
	}
	for i, wtr := range want.Tracks {
		tr := got.Tracks[i]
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

// checkCueSheetLocate verifies the interval attribution of the reference
// sheet: each sample position maps to the track whose interval contains it
// and to the nearest index point at or before it.
func checkCueSheetLocate(t *testing.T, cs *flac.CueSheet) {
	t.Helper()
	cases := []struct {
		sample uint64
		track  int
		index  int
		ok     bool
	}{
		{0, 0, 0, true},
		{44100, 0, 1, true},
		{176399, 0, 1, true},
		{176400, 1, 0, true},
		{198450, 1, 1, true},
		{352799, 1, 1, true},
		{352800, 0, 0, false}, // the lead-out belongs to no track
	}
	for _, c := range cases {
		track, index, ok := cs.Locate(c.sample)
		if track != c.track || index != c.index || ok != c.ok {
			t.Errorf("Locate(%d) = (%d, %d, %v), want (%d, %d, %v)",
				c.sample, track, index, ok, c.track, c.index, c.ok)
		}
	}
}

// TestDecoderCueSheetFixedStream decodes a stream carrying the fixed
// two-track CUESHEET metadata and checks the field-by-field readback, the
// interval attribution, and that the audio and tags paths are undisturbed.
func TestDecoderCueSheetFixedStream(t *testing.T) {
	cfg := Config{SampleRate: 44100, Channels: 2, BitDepth: 16, CompressionLevel: 5}
	pcmData := genPCM(cfg, 4096*3+123)

	var buf bytes.Buffer
	if err := EncodeInterleaved(&buf, cfg, pcmData); err != nil {
		t.Fatalf("EncodeInterleaved: %v", err)
	}
	stream := spliceCueSheet(t, buf.Bytes(), fixedCueBody(t))

	// The spliced stream carries exactly STREAMINFO and CUESHEET.
	types := metaBlockTypes(t, stream)
	if len(types) != 2 || types[0] != 0 || types[1] != meta.TypeCueSheet {
		t.Fatalf("metadata block types = %v, want [STREAMINFO, CUESHEET]", types)
	}

	d, err := NewDecoder(bytes.NewReader(stream))
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	cs := d.CueSheet()
	checkCueSheetReadback(t, cs)
	checkCueSheetLocate(t, cs)

	// The returned sheet is a copy: mutating it must not leak into the decoder.
	cs.Tracks[0].Number = 99
	cs.Tracks[0].Indices[0].Number = 99
	cs.Catalog = "MUTATED"
	checkCueSheetReadback(t, d.CueSheet())

	// The audio decodes exactly as without the cue sheet (the one-shot encode
	// finalized the MD5, so WriteTo verifies it end to end).
	var out bytes.Buffer
	if _, err := d.WriteTo(&out); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	if !bytes.Equal(out.Bytes(), pcmData) {
		t.Errorf("decoded PCM differs from input with a CUESHEET present")
	}
}

// TestEncoderCueSheetRoundTrip writes a cue sheet through Config.CueSheet on
// a non-seekable sink and reads it back.
func TestEncoderCueSheetRoundTrip(t *testing.T) {
	cfg := Config{
		SampleRate: 44100, Channels: 2, BitDepth: 16, CompressionLevel: 5,
		CueSheet: cueTestSheet(),
	}
	pcmData := genPCM(cfg, 4096*2+321)

	var buf bytes.Buffer // non-seekable: the up-front metadata region is final
	enc, err := NewEncoder(&buf, cfg)
	if err != nil {
		t.Fatalf("NewEncoder: %v", err)
	}
	if _, err := enc.Write(pcmData); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := enc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	types := metaBlockTypes(t, buf.Bytes())
	if len(types) != 2 || types[0] != 0 || types[1] != meta.TypeCueSheet {
		t.Fatalf("metadata block types = %v, want [STREAMINFO, CUESHEET]", types)
	}

	d, err := NewDecoder(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	checkCueSheetReadback(t, d.CueSheet())
	var out bytes.Buffer
	if _, err := d.WriteTo(&out); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	if !bytes.Equal(out.Bytes(), pcmData) {
		t.Errorf("decoded PCM differs from input")
	}
}

// TestEncoderCueSheetWithTagsAndSeekTable pins the block order STREAMINFO,
// VORBIS_COMMENT, CUESHEET, SEEKTABLE, PADDING on a seekable sink, and that
// tags, seeking, and the cue sheet all survive together.
func TestEncoderCueSheetWithTagsAndSeekTable(t *testing.T) {
	cfg := Config{
		SampleRate: 44100, Channels: 2, BitDepth: 16, CompressionLevel: 5,
		SeekTableInterval: 4096, SeekTableMaxPoints: 64,
		Tags:     []flac.Tag{{Name: tagTitle, Value: "Live set"}},
		CueSheet: cueTestSheet(),
	}
	pcmData := genPCM(cfg, 4096*4+100)

	var sb seekBuffer
	enc, err := NewEncoder(&sb, cfg)
	if err != nil {
		t.Fatalf("NewEncoder: %v", err)
	}
	if _, err := enc.Write(pcmData); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := enc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	types := metaBlockTypes(t, sb.Bytes())
	want := []int{0, meta.TypeVorbisComment, meta.TypeCueSheet, meta.TypeSeekTable, meta.TypePadding}
	if len(types) != len(want) {
		t.Fatalf("metadata block types = %v, want %v", types, want)
	}
	for i := range want {
		if types[i] != want[i] {
			t.Fatalf("metadata block types = %v, want %v", types, want)
		}
	}

	d, err := NewDecoder(bytes.NewReader(sb.Bytes()))
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	if got := d.Tags(); len(got) != 1 || got[0] != cfg.Tags[0] {
		t.Errorf("Tags() = %v, want %v", got, cfg.Tags)
	}
	checkCueSheetReadback(t, d.CueSheet())

	// A wrong SEEKTABLE body offset (the cue sheet shifted it) would break the
	// seek or corrupt the audio.
	target := int64(4096*2 + 500)
	landed, err := d.SeekToSample(target)
	if err != nil {
		t.Fatalf("SeekToSample(%d): %v", target, err)
	}
	if landed > target {
		t.Fatalf("SeekToSample landed at %d, past the target %d", landed, target)
	}
	got := make([]byte, 4) // one stereo 16-bit sample
	if _, err := d.Read(got); err != nil {
		t.Fatalf("Read after seek: %v", err)
	}
	frameLen := (cfg.BitDepth / 8) * cfg.Channels
	if want := pcmData[landed*int64(frameLen) : landed*int64(frameLen)+4]; !bytes.Equal(got, want) {
		t.Errorf("sample at %d = % x, want % x", landed, got, want)
	}

	// Full decode on a fresh decoder runs the MD5 check end to end.
	dfull, err := NewDecoder(bytes.NewReader(sb.Bytes()))
	if err != nil {
		t.Fatalf("NewDecoder (full): %v", err)
	}
	var out bytes.Buffer
	if _, err := dfull.WriteTo(&out); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	if !bytes.Equal(out.Bytes(), pcmData) {
		t.Errorf("decoded PCM differs from input")
	}
}

// TestEncoderCueSheetOneShot covers the EncodeInterleaved path, which builds
// the CUESHEET block through the same init funnel.
func TestEncoderCueSheetOneShot(t *testing.T) {
	cfg := Config{
		SampleRate: 48000, Channels: 1, BitDepth: 16, CompressionLevel: 3,
		CueSheet: cueTestSheet(),
	}
	pcmData := genPCM(cfg, 5000)

	var buf bytes.Buffer
	if err := EncodeInterleaved(&buf, cfg, pcmData); err != nil {
		t.Fatalf("EncodeInterleaved: %v", err)
	}
	d, err := NewDecoder(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	checkCueSheetReadback(t, d.CueSheet())
}

// TestDecoderNoCueSheet confirms a stream without a CUESHEET block reports
// nil and is otherwise unchanged.
func TestDecoderNoCueSheet(t *testing.T) {
	cfg := Config{SampleRate: 44100, Channels: 2, BitDepth: 16, CompressionLevel: 5}
	pcmData := genPCM(cfg, 4096+7)

	var buf bytes.Buffer
	if err := EncodeInterleaved(&buf, cfg, pcmData); err != nil {
		t.Fatalf("EncodeInterleaved: %v", err)
	}
	types := metaBlockTypes(t, buf.Bytes())
	if len(types) != 1 || types[0] != 0 {
		t.Fatalf("metadata block types = %v, want [STREAMINFO] only", types)
	}
	d, err := NewDecoder(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	if got := d.CueSheet(); got != nil {
		t.Errorf("CueSheet() = %+v, want nil for a stream without a CUESHEET", got)
	}
}

// TestDecoderRejectsMalformedCueSheet splices structurally invalid CUESHEET
// blocks into an otherwise valid stream: the decoder must reject them with an
// error wrapping flac.ErrUnsupported rather than locating passages against a
// contradictory table of contents.
func TestDecoderRejectsMalformedCueSheet(t *testing.T) {
	cfg := Config{SampleRate: 44100, Channels: 2, BitDepth: 16, CompressionLevel: 5}
	pcmData := genPCM(cfg, 4096+50)

	var buf bytes.Buffer
	if err := EncodeInterleaved(&buf, cfg, pcmData); err != nil {
		t.Fatalf("EncodeInterleaved: %v", err)
	}
	base := buf.Bytes()

	// Non-monotonic track offsets: track 2 moves past the lead-out (track
	// records start at 396, each two-index track is 60 bytes).
	bad := fixedCueBody(t)
	binary.BigEndian.PutUint64(bad[396+60:], 400000) // track 2 offset 176400 -> 400000

	// Missing lead-out: the last track keeps an ordinary track number. The
	// lead-out record is the final 36 bytes; its number byte is 8 bytes in.
	noLeadOut := fixedCueBody(t)
	noLeadOut[len(noLeadOut)-36+8] = 3

	// A declared block length longer than the bytes present: truncation.
	truncated := fixedCueBody(t)

	for name, body := range map[string][]byte{
		"non-monotonic offsets": bad,
		"missing lead-out":      noLeadOut,
	} {
		stream := spliceCueSheet(t, base, body)
		if _, err := NewDecoder(bytes.NewReader(stream)); err == nil {
			t.Errorf("%s: NewDecoder accepted an invalid CUESHEET", name)
		} else if !errors.Is(err, flac.ErrUnsupported) {
			t.Errorf("%s: error %v does not wrap flac.ErrUnsupported", name, err)
		}
	}

	// The block header declares the full body but the stream ends early.
	var cut bytes.Buffer
	cut.WriteString(flacMarker)
	hdr := bytes.Clone(base[4:42])
	hdr[0] &^= 0x80
	cut.Write(hdr)
	cut.Write(meta.EncodeBlockHeader(true, meta.TypeCueSheet, len(truncated)))
	cut.Write(truncated[:len(truncated)/2]) // half the body, then nothing
	if _, err := NewDecoder(bytes.NewReader(cut.Bytes())); err == nil {
		t.Error("truncated CUESHEET: NewDecoder accepted a cut-short block")
	}
}

// TestEncoderRejectsInvalidCueSheet confirms the encoder validates the sheet
// before any bytes reach the sink, through all three construction paths.
func TestEncoderRejectsInvalidCueSheet(t *testing.T) {
	base := Config{SampleRate: 44100, Channels: 1, BitDepth: 16}

	noLeadOut := cueTestSheet()
	noLeadOut.Tracks[len(noLeadOut.Tracks)-1].Number = 3

	nonMonotonic := cueTestSheet()
	nonMonotonic.Tracks[1].Offset = nonMonotonic.Tracks[0].Offset

	for name, cs := range map[string]*flac.CueSheet{
		"missing lead-out":      noLeadOut,
		"non-monotonic offsets": nonMonotonic,
	} {
		cfg := base
		cfg.CueSheet = cs
		if _, err := NewEncoder(&bytes.Buffer{}, cfg); !errors.Is(err, flac.ErrUnsupported) {
			t.Errorf("%s: NewEncoder error = %v, want flac.ErrUnsupported", name, err)
		}
		if err := EncodeInterleaved(&bytes.Buffer{}, cfg, genPCM(cfg, 64)); !errors.Is(err, flac.ErrUnsupported) {
			t.Errorf("%s: EncodeInterleaved error = %v, want flac.ErrUnsupported", name, err)
		}
		enc, err := NewEncoder(&bytes.Buffer{}, base) // valid config first
		if err != nil {
			t.Fatalf("NewEncoder(base): %v", err)
		}
		if err := enc.Reset(&bytes.Buffer{}, cfg); !errors.Is(err, flac.ErrUnsupported) {
			t.Errorf("%s: Reset error = %v, want flac.ErrUnsupported", name, err)
		}
	}
}
