package retag

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

// A body whose declared length runs past EOF must be reported as truncation, not
// silently sliced (phase 1 readBody path).
func TestRewriteTruncatedBlockBody(t *testing.T) {
	var src bytes.Buffer
	src.WriteString("fLaC")
	// STREAMINFO header claims 34 bytes but only 10 follow.
	hdr := encodeBlockHeader(true, typeStreamInfo, 34)
	src.Write(hdr[:])
	src.Write(make([]byte, 10))
	var out bytes.Buffer
	_, err := Rewrite(&out, bytes.NewReader(src.Bytes()), Options{Tags: []Tag{{Name: "T", Value: "v"}}})
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("err = %v, want io.ErrUnexpectedEOF", err)
	}
}

// A writer that fails on every write surfaces the error wrapped.
type strictFailWriter struct{}

func (s *strictFailWriter) Write(p []byte) (int, error) {
	return 0, errors.New("boom")
}

func TestRewriteWriterFailureDuringMetadata(t *testing.T) {
	src := buildSampleStream(t)
	_, err := Rewrite(&strictFailWriter{}, bytes.NewReader(src), Options{Tags: []Tag{{Name: "T", Value: "v"}}})
	if err == nil || !bytes.Contains([]byte(err.Error()), []byte("boom")) {
		t.Fatalf("err = %v, want boom", err)
	}
}

// errAfterAudio faults once the reader reaches failAt bytes.
type errAfterAudio struct {
	data   []byte
	pos    int
	failAt int
}

func (e *errAfterAudio) Read(p []byte) (int, error) {
	if e.pos >= e.failAt {
		return 0, errors.New("read fault")
	}
	n := copy(p, e.data[e.pos:])
	e.pos += n
	if e.pos >= e.failAt {
		return n, errors.New("read fault")
	}
	return n, nil
}

func TestRewriteAudioReadError(t *testing.T) {
	src := buildSampleStream(t)
	blocks := walkBlocks(t, src)
	audio := 4
	for _, b := range blocks {
		audio += 4 + len(b.body)
	}
	r := &errAfterAudio{data: src, failAt: audio + 5}
	var out bytes.Buffer
	_, err := Rewrite(&out, r, Options{Tags: []Tag{{Name: "T", Value: "v"}}})
	if err == nil || !bytes.Contains([]byte(err.Error()), []byte("read fault")) {
		t.Fatalf("err = %v, want read fault", err)
	}
}
