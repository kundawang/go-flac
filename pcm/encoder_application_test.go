package pcm

import (
	"bytes"
	"errors"
	"io"
	"testing"

	flac "github.com/tphakala/go-flac"
	"github.com/tphakala/go-flac/internal/meta"
)

// appID is the fixed four-byte application ID the round-trip tests share; using
// one ID for both blocks pins the duplicate-ID behavior (recorders reuse their
// registered ID for every private block they write).
var appID = [4]byte{'T', 'C', 'O', 'D'}

// appBlocks is the fixed pair the round-trip tests carry: two blocks with the
// same ID and different payloads, in a deliberate order.
func appBlocks() []flac.ApplicationBlock {
	return []flac.ApplicationBlock{
		{ID: appID, Data: []byte{0x00, 0x01, 0x02, 0x03, 0xFE}},
		{ID: appID, Data: []byte("timecode=01:23:45:12;rate=25")},
	}
}

// TestEncoderApplicationsRoundTrip is the requirement's core case: two fixed
// APPLICATION blocks with the same ID and different payloads are written before
// the audio and read back in order, while the PCM and STREAMINFO are unchanged
// from the same encode without the blocks.
func TestEncoderApplicationsRoundTrip(t *testing.T) {
	cfg := Config{SampleRate: 44100, Channels: 2, BitDepth: 16, CompressionLevel: 5}
	pcm := genPCM(cfg, 4096*2+321)

	// Baseline: the same stream with no APPLICATION blocks.
	var base bytes.Buffer
	if err := EncodeInterleaved(&base, cfg, pcm); err != nil {
		t.Fatalf("EncodeInterleaved (baseline): %v", err)
	}
	baseSI, basePCM := decodeAll(t, bytes.NewReader(base.Bytes()))

	cfgApps := cfg
	cfgApps.Applications = appBlocks()
	var withApps bytes.Buffer
	if err := EncodeInterleaved(&withApps, cfgApps, pcm); err != nil {
		t.Fatalf("EncodeInterleaved (with apps): %v", err)
	}

	// Layout: STREAMINFO, APPLICATION, APPLICATION, and nothing else; the second
	// APPLICATION block carries the last-block flag.
	types := metaBlockTypes(t, withApps.Bytes())
	want := []int{0, meta.TypeApplication, meta.TypeApplication}
	if len(types) != len(want) {
		t.Fatalf("metadata block types = %v, want %v", types, want)
	}
	for i := range want {
		if types[i] != want[i] {
			t.Fatalf("metadata block types = %v, want %v", types, want)
		}
	}

	d, err := NewDecoder(bytes.NewReader(withApps.Bytes()))
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	gotApps := d.Applications()
	if len(gotApps) != 2 {
		t.Fatalf("Applications() = %v, want the two blocks", gotApps)
	}
	for i, want := range appBlocks() {
		if gotApps[i].ID != want.ID {
			t.Errorf("Applications()[%d].ID = %q, want %q", i, gotApps[i].ID, want.ID)
		}
		if !bytes.Equal(gotApps[i].Data, want.Data) {
			t.Errorf("Applications()[%d].Data = %x, want %x", i, gotApps[i].Data, want.Data)
		}
	}

	// STREAMINFO and PCM are identical to the no-application encode.
	if got := d.Info(); got != baseSI {
		t.Errorf("Info() = %+v, want the baseline %+v", got, baseSI)
	}
	var out bytes.Buffer
	if _, err := d.WriteTo(&out); err != nil { // runs the MD5 check (one-shot finalized it)
		t.Fatalf("WriteTo: %v", err)
	}
	if !bytes.Equal(out.Bytes(), basePCM) {
		t.Errorf("decoded PCM differs from the baseline (%d vs %d bytes)", out.Len(), len(basePCM))
	}
}

// TestEncoderApplicationsDefaultUnchanged pins requirement 2's byte-stability
// rule: a Config that carries no APPLICATION blocks (nil or empty) produces
// exactly the bytes it always did — STREAMINFO is the only metadata block.
func TestEncoderApplicationsDefaultUnchanged(t *testing.T) {
	cfg := Config{SampleRate: 48000, Channels: 2, BitDepth: 16, CompressionLevel: 5}
	pcm := genPCM(cfg, 4096+7)

	var zero bytes.Buffer
	if err := EncodeInterleaved(&zero, cfg, pcm); err != nil {
		t.Fatalf("EncodeInterleaved (zero config): %v", err)
	}
	for name, apps := range map[string][]flac.ApplicationBlock{
		"nil":   nil,
		"empty": {},
	} {
		c := cfg
		c.Applications = apps
		var buf bytes.Buffer
		if err := EncodeInterleaved(&buf, c, pcm); err != nil {
			t.Fatalf("EncodeInterleaved (%s applications): %v", name, err)
		}
		if !bytes.Equal(buf.Bytes(), zero.Bytes()) {
			t.Errorf("%s Applications changed the output bytes", name)
		}
	}
	if types := metaBlockTypes(t, zero.Bytes()); len(types) != 1 || types[0] != 0 {
		t.Errorf("default metadata block types = %v, want [STREAMINFO] only", types)
	}
}

// TestEncoderApplicationsEmptyPayload pins the empty-payload behavior: a block
// whose body is exactly the 4-byte ID round-trips with a zero-length payload.
func TestEncoderApplicationsEmptyPayload(t *testing.T) {
	cfg := Config{
		SampleRate: 44100, Channels: 1, BitDepth: 16,
		Applications: []flac.ApplicationBlock{
			{ID: appID, Data: nil},
			{ID: appID, Data: []byte{0x2A}},
		},
	}
	pcm := genPCM(cfg, 1000)

	var buf bytes.Buffer
	if err := EncodeInterleaved(&buf, cfg, pcm); err != nil {
		t.Fatalf("EncodeInterleaved: %v", err)
	}
	d, err := NewDecoder(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	got := d.Applications()
	if len(got) != 2 {
		t.Fatalf("Applications() = %v, want the two blocks", got)
	}
	if got[0].ID != appID || len(got[0].Data) != 0 {
		t.Errorf("Applications()[0] = %+v, want ID %q with an empty payload", got[0], appID)
	}
	if got[1].ID != appID || !bytes.Equal(got[1].Data, []byte{0x2A}) {
		t.Errorf("Applications()[1] = %+v, want ID %q with payload 0x2A", got[1], appID)
	}
}

// TestEncoderApplicationsWithTagsAndSeekTable checks the block ordering when
// every optional block is present, and that the seek table still works (a wrong
// SEEKTABLE body offset would corrupt the audio offsets).
func TestEncoderApplicationsWithTagsAndSeekTable(t *testing.T) {
	cfg := Config{
		SampleRate: 44100, Channels: 2, BitDepth: 16, CompressionLevel: 5,
		SeekTableInterval: 4096, SeekTableMaxPoints: 64,
		Tags:         []flac.Tag{{Name: "TITLE", Value: "clip"}},
		Applications: appBlocks(),
	}
	pcm := genPCM(cfg, 4096*4+100)

	var sb seekBuffer
	enc, err := NewEncoder(&sb, cfg)
	if err != nil {
		t.Fatalf("NewEncoder: %v", err)
	}
	if _, err := enc.Write(pcm); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := enc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	types := metaBlockTypes(t, sb.Bytes())
	want := []int{0, meta.TypeApplication, meta.TypeApplication, meta.TypeVorbisComment, meta.TypeSeekTable, meta.TypePadding}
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
	if got := d.Applications(); len(got) != 2 || got[0].ID != appID || got[1].ID != appID {
		t.Fatalf("Applications() = %v, want the two %q blocks", got, appID)
	}
	if got := d.Tags(); len(got) != 1 || got[0] != cfg.Tags[0] {
		t.Errorf("Tags() = %v, want %v", got, cfg.Tags)
	}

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
	if wantSample := pcm[landed*int64(frameLen) : landed*int64(frameLen)+4]; !bytes.Equal(got, wantSample) {
		t.Errorf("sample at %d = % x, want % x", landed, got, wantSample)
	}
}

// TestEncoderRejectsApplicationLimits pins the encode-side limits: a payload
// that overflows the 24-bit block length, more blocks than the decoder retains,
// or a total payload beyond the retention budget is an error before any bytes
// reach the sink.
func TestEncoderRejectsApplicationLimits(t *testing.T) {
	base := Config{SampleRate: 44100, Channels: 1, BitDepth: 16}

	oversized := base
	oversized.Applications = []flac.ApplicationBlock{
		{ID: appID, Data: make([]byte, meta.MaxMetadataBodyLen-4+1)},
	}
	if _, err := NewEncoder(&bytes.Buffer{}, oversized); err == nil {
		t.Error("NewEncoder accepted a payload exceeding the 24-bit block length")
	}

	tooMany := base
	tooMany.Applications = make([]flac.ApplicationBlock, meta.MaxApplicationBlocks+1)
	for i := range tooMany.Applications {
		tooMany.Applications[i] = flac.ApplicationBlock{ID: appID}
	}
	if _, err := NewEncoder(&bytes.Buffer{}, tooMany); err == nil {
		t.Error("NewEncoder accepted more APPLICATION blocks than the retention limit")
	}

	tooMuch := base
	half := meta.MaxApplicationPayloadBytes/2 + 1
	tooMuch.Applications = []flac.ApplicationBlock{
		{ID: appID, Data: make([]byte, half)},
		{ID: appID, Data: make([]byte, half)},
	}
	if _, err := NewEncoder(&bytes.Buffer{}, tooMuch); err == nil {
		t.Error("NewEncoder accepted a total payload beyond the retention budget")
	}

	// Exactly at the limits is legal.
	atLimit := base
	atLimit.Applications = []flac.ApplicationBlock{
		{ID: appID, Data: make([]byte, meta.MaxApplicationPayloadBytes)},
	}
	if _, err := NewEncoder(&bytes.Buffer{}, atLimit); err != nil {
		t.Errorf("NewEncoder rejected a payload exactly at the budget: %v", err)
	}
}

// spliceApplications builds a stream from base (a no-metadata-extras encode) with
// the given raw APPLICATION block bodies inserted after STREAMINFO, so tests can
// craft blocks the encoder would never emit. Each body becomes one APPLICATION
// block; the last block flag is moved to the final inserted block.
func spliceApplications(t *testing.T, base []byte, bodies ...[]byte) []byte {
	t.Helper()
	if string(base[:4]) != "fLaC" || base[4] != 0x80 {
		t.Fatalf("unexpected base layout: marker %q, first header byte %#x", base[:4], base[4])
	}
	var out bytes.Buffer
	out.WriteString("fLaC")
	hdr := bytes.Clone(base[4:42]) // STREAMINFO header + body
	hdr[0] &^= 0x80                // STREAMINFO is no longer the last block
	out.Write(hdr)
	for i, body := range bodies {
		out.Write(meta.EncodeBlockHeader(i == len(bodies)-1, meta.TypeApplication, len(body)))
		out.Write(body)
	}
	out.Write(base[42:]) // audio
	return out.Bytes()
}

// TestDecoderApplicationRetentionCaps pins the decode-side limits: blocks past
// the count cap or the payload budget are consumed and dropped, in stream order,
// without failing the decode or growing memory with the declared block lengths.
func TestDecoderApplicationRetentionCaps(t *testing.T) {
	cfg := Config{SampleRate: 44100, Channels: 1, BitDepth: 16}
	pcm := genPCM(cfg, 4096+50)
	var base bytes.Buffer
	if err := EncodeInterleaved(&base, cfg, pcm); err != nil {
		t.Fatalf("EncodeInterleaved: %v", err)
	}

	t.Run("count cap", func(t *testing.T) {
		bodies := make([][]byte, meta.MaxApplicationBlocks+8)
		for i := range bodies {
			// 4-byte ID + one payload byte whose value is the block index.
			bodies[i] = []byte{'T', 'C', 'O', 'D', byte(i)}
		}
		stream := spliceApplications(t, base.Bytes(), bodies...)
		d, err := NewDecoder(bytes.NewReader(stream))
		if err != nil {
			t.Fatalf("NewDecoder: %v", err)
		}
		got := d.Applications()
		if len(got) != meta.MaxApplicationBlocks {
			t.Fatalf("Applications() retained %d blocks, want the %d-block cap", len(got), meta.MaxApplicationBlocks)
		}
		for i := range got {
			if got[i].ID != appID || !bytes.Equal(got[i].Data, []byte{byte(i)}) {
				t.Fatalf("Applications()[%d] = %+v, want the first %d blocks in order", i, got[i], meta.MaxApplicationBlocks)
			}
		}
		var out bytes.Buffer
		if _, err := d.WriteTo(&out); err != nil {
			t.Fatalf("WriteTo: %v", err)
		}
		if !bytes.Equal(out.Bytes(), pcm) {
			t.Error("decoded PCM differs after dropping over-cap blocks")
		}
	})

	t.Run("payload budget", func(t *testing.T) {
		big := make([]byte, 0, 4+meta.MaxApplicationPayloadBytes)
		big = append(big, 'T', 'C', 'O', 'D')
		big = append(big, make([]byte, meta.MaxApplicationPayloadBytes)...) // exactly the budget
		small := []byte{'T', 'C', 'O', 'D', 0x7F}
		// The first block consumes the whole budget; the second is dropped.
		stream := spliceApplications(t, base.Bytes(), big, small)
		d, err := NewDecoder(bytes.NewReader(stream))
		if err != nil {
			t.Fatalf("NewDecoder: %v", err)
		}
		got := d.Applications()
		if len(got) != 1 || len(got[0].Data) != meta.MaxApplicationPayloadBytes {
			t.Fatalf("Applications() retained %d blocks, want only the budget-filling first one", len(got))
		}
	})

	t.Run("short body dropped", func(t *testing.T) {
		// A 3-byte body cannot hold the 4-byte ID: dropped, not fatal.
		stream := spliceApplications(t, base.Bytes(), []byte{0x01, 0x02, 0x03})
		d, err := NewDecoder(bytes.NewReader(stream))
		if err != nil {
			t.Fatalf("NewDecoder rejected a short APPLICATION body: %v", err)
		}
		if got := d.Applications(); got != nil {
			t.Errorf("Applications() = %v, want nil (short body dropped)", got)
		}
		var out bytes.Buffer
		if _, err := d.WriteTo(&out); err != nil {
			t.Fatalf("WriteTo: %v", err)
		}
		if !bytes.Equal(out.Bytes(), pcm) {
			t.Error("decoded PCM differs after dropping a short APPLICATION body")
		}
	})
}

// TestDecoderTruncatedApplication pins truncation behavior: a stream cut inside
// an APPLICATION body is a corrupt stream and fails construction with an
// unexpected-EOF error, rather than silently dropping the block.
func TestDecoderTruncatedApplication(t *testing.T) {
	cfg := Config{SampleRate: 44100, Channels: 1, BitDepth: 16}
	pcm := genPCM(cfg, 100)
	var base bytes.Buffer
	if err := EncodeInterleaved(&base, cfg, pcm); err != nil {
		t.Fatalf("EncodeInterleaved: %v", err)
	}
	stream := spliceApplications(t, base.Bytes(), []byte{'T', 'C', 'O', 'D', 1, 2, 3, 4})
	// Cut two bytes off the APPLICATION body (the block header still declares it).
	truncated := stream[:42+4+6]
	_, err := NewDecoder(bytes.NewReader(truncated))
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("NewDecoder error = %v, want io.ErrUnexpectedEOF", err)
	}
}

// TestDecoderApplicationsNoBlocks confirms a stream without APPLICATION blocks
// reports none.
func TestDecoderApplicationsNoBlocks(t *testing.T) {
	cfg := Config{SampleRate: 44100, Channels: 1, BitDepth: 16}
	var buf bytes.Buffer
	if err := EncodeInterleaved(&buf, cfg, genPCM(cfg, 100)); err != nil {
		t.Fatalf("EncodeInterleaved: %v", err)
	}
	d, err := NewDecoder(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	if got := d.Applications(); got != nil {
		t.Errorf("Applications() = %v, want nil", got)
	}
}

// TestEncoderApplicationsStreamingNonSeekable covers the streaming Encoder on a
// non-seekable sink, where the header is finalized up front.
func TestEncoderApplicationsStreamingNonSeekable(t *testing.T) {
	cfg := Config{
		SampleRate: 44100, Channels: 2, BitDepth: 16, CompressionLevel: 5,
		Applications: appBlocks(),
	}
	pcm := genPCM(cfg, 4096*3+17)

	var buf bytes.Buffer // not seekable
	enc, err := NewEncoder(&buf, cfg)
	if err != nil {
		t.Fatalf("NewEncoder: %v", err)
	}
	for off := 0; off < len(pcm); off += 1000 { // odd-sized writes cross block boundaries
		end := min(off+1000, len(pcm))
		if _, err := enc.Write(pcm[off:end]); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}
	if err := enc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	d, err := NewDecoder(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	got := d.Applications()
	if len(got) != 2 {
		t.Fatalf("Applications() = %v, want the two blocks", got)
	}
	for i, want := range appBlocks() {
		if got[i].ID != want.ID || !bytes.Equal(got[i].Data, want.Data) {
			t.Errorf("Applications()[%d] = %+v, want %+v", i, got[i], want)
		}
	}
	var out bytes.Buffer
	if _, err := d.WriteTo(&out); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	if !bytes.Equal(out.Bytes(), pcm) {
		t.Errorf("decoded PCM differs from input (%d vs %d bytes)", out.Len(), len(pcm))
	}
}

// TestEncoderApplicationsResetReuse confirms a pooled/Reset encoder does not
// leak one stream's APPLICATION blocks into the next stream.
func TestEncoderApplicationsResetReuse(t *testing.T) {
	cfgApps := Config{
		SampleRate: 44100, Channels: 1, BitDepth: 16,
		Applications: appBlocks(),
	}
	cfgPlain := Config{SampleRate: 44100, Channels: 1, BitDepth: 16}
	pcm := genPCM(cfgPlain, 500)

	enc, err := NewEncoder(&bytes.Buffer{}, cfgApps)
	if err != nil {
		t.Fatalf("NewEncoder: %v", err)
	}
	if _, err := enc.Write(pcm); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := enc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	var plain bytes.Buffer
	if err := enc.Reset(&plain, cfgPlain); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if _, err := enc.Write(pcm); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := enc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if types := metaBlockTypes(t, plain.Bytes()); len(types) != 1 || types[0] != 0 {
		t.Errorf("metadata block types after Reset = %v, want [STREAMINFO] only", types)
	}
	d, err := NewDecoder(bytes.NewReader(plain.Bytes()))
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	if got := d.Applications(); got != nil {
		t.Errorf("Applications() after Reset = %v, want nil", got)
	}
}

// TestDecoderApplicationsOrderAcrossIDs uses interleaved IDs to confirm the
// decoder preserves stream order rather than grouping or deduplicating by ID.
func TestDecoderApplicationsOrderAcrossIDs(t *testing.T) {
	idA := [4]byte{'A', 'A', 'A', 'A'}
	idB := [4]byte{'B', 'B', 'B', 'B'}
	cfg := Config{
		SampleRate: 8000, Channels: 1, BitDepth: 16,
		Applications: []flac.ApplicationBlock{
			{ID: idA, Data: []byte{1}},
			{ID: idB, Data: []byte{2}},
			{ID: idA, Data: []byte{3}},
		},
	}
	var buf bytes.Buffer
	if err := EncodeInterleaved(&buf, cfg, genPCM(cfg, 200)); err != nil {
		t.Fatalf("EncodeInterleaved: %v", err)
	}
	d, err := NewDecoder(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	got := d.Applications()
	want := cfg.Applications
	if len(got) != len(want) {
		t.Fatalf("Applications() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i].ID != want[i].ID || !bytes.Equal(got[i].Data, want[i].Data) {
			t.Errorf("Applications()[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// TestDecoderApplicationsManyBlocksAllocBound is a cheap guard against the
// retention caps regressing: a stream carrying far more APPLICATION data than
// the budget must not retain it. The allocation check is indirect (retained
// bytes are what Applications returns), which keeps the test deterministic.
func TestDecoderApplicationsManyBlocksAllocBound(t *testing.T) {
	cfg := Config{SampleRate: 44100, Channels: 1, BitDepth: 16}
	pcm := genPCM(cfg, 100)
	var base bytes.Buffer
	if err := EncodeInterleaved(&base, cfg, pcm); err != nil {
		t.Fatalf("EncodeInterleaved: %v", err)
	}
	// 4 MiB of declared APPLICATION payload, 4x the retention budget.
	var bodies [][]byte
	for range 8 {
		body := make([]byte, 4+(1<<19)) // 512 KiB payload each
		copy(body, []byte{'T', 'C', 'O', 'D'})
		bodies = append(bodies, body)
	}
	stream := spliceApplications(t, base.Bytes(), bodies...)
	d, err := NewDecoder(bytes.NewReader(stream))
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	retained := 0
	for _, a := range d.Applications() {
		retained += len(a.Data)
	}
	if retained > meta.MaxApplicationPayloadBytes {
		t.Fatalf("retained %d APPLICATION payload bytes, budget is %d", retained, meta.MaxApplicationPayloadBytes)
	}
	var out bytes.Buffer
	if _, err := d.WriteTo(&out); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	if !bytes.Equal(out.Bytes(), pcm) {
		t.Error("decoded PCM differs after dropping over-budget blocks")
	}
}

// TestEncoderApplicationsErrorLeavesSinkEmpty confirms a rejected Applications
// config fails before any bytes reach the sink.
func TestEncoderApplicationsErrorLeavesSinkEmpty(t *testing.T) {
	cfg := Config{
		SampleRate: 44100, Channels: 1, BitDepth: 16,
		Applications: []flac.ApplicationBlock{
			{ID: appID, Data: make([]byte, meta.MaxMetadataBodyLen)},
		},
	}
	var buf bytes.Buffer
	if _, err := NewEncoder(&buf, cfg); err == nil {
		t.Fatal("NewEncoder accepted an oversized APPLICATION block")
	}
	if buf.Len() != 0 {
		t.Errorf("sink received %d bytes before the config error", buf.Len())
	}
}
