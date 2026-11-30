package bitio

import (
	"bytes"
	"testing"
)

// TestAppendUnreadWholeBytes recovers every buffered byte after some have been
// consumed, including bytes the reader read ahead but never touched.
func TestAppendUnreadWholeBytes(t *testing.T) {
	data := []byte{0x10, 0x20, 0x30, 0x40, 0x50, 0x60, 0x70, 0x80, 0x90, 0xA0}
	r := NewReaderSize(bytes.NewReader(data), 64)
	// Consume three whole bytes (24 bits).
	for range 3 {
		if _, err := r.ReadBits(8); err != nil {
			t.Fatal(err)
		}
	}
	got := r.AppendUnread(nil)
	want := data[3:]
	if !bytes.Equal(got, want) {
		t.Fatalf("AppendUnread = %v, want %v", got, want)
	}
}

// TestAppendUnreadPartialByte keeps a partially consumed byte in the accumulator
// and checks the properties the resync scan depends on: the damaged lead byte's
// consumed low bits come back zero (so it can never be a 0xFF frame-sync lead),
// while whole bytes still in the owned buffer are returned verbatim.
func TestAppendUnreadPartialByte(t *testing.T) {
	// 12 bytes: the bulk 8-byte load moves the first eight into the accumulator,
	// leaving the last four whole and untouched in the owned buffer.
	data := []byte{0xB2, 0xCD, 0xEF, 0x01, 0x02, 0x03, 0x04, 0x05, 0x11, 0x22, 0x33, 0x44}
	r := NewReaderSize(bytes.NewReader(data), 16)
	if v, err := r.ReadBits(3); err != nil || v != 0b101 {
		t.Fatalf("ReadBits(3) = %#x, %v", v, err)
	}
	got := r.AppendUnread(nil)
	if len(got) != 12 {
		t.Fatalf("len=%d want 12", len(got))
	}
	// The lead byte keeps its five unconsumed high bits; the three consumed high
	// bits read back as zero, reconstructing 0b10010110 == 0x96. The key resync
	// invariant is that it can never equal the 0xFF lead of a frame sync.
	if got[0] != 0x96 {
		t.Fatalf("unconsumed lead byte = %08b, want %08b", got[0], 0x96)
	}
	if got[0] == 0xFF {
		t.Fatal("damaged lead byte reconstructed as a 0xFF sync lead")
	}
	// Whole bytes that never entered the accumulator are returned verbatim.
	if !bytes.Equal(got[8:], data[8:]) {
		t.Fatalf("buffered whole tail = %v, want %v", got[8:], data[8:])
	}
}

// TestAppendUnreadAcrossRefill forces the unread tail to span an accumulator
// refill, so both the accumulator bytes and the owned-buffer tail are present and
// ordered.
func TestAppendUnreadAcrossRefill(t *testing.T) {
	data := make([]byte, 40)
	for i := range data {
		data[i] = byte(i + 1)
	}
	r := NewReaderSize(bytes.NewReader(data), 64)
	// Consume 10 whole bytes; several refill boundaries are behind us.
	for range 10 {
		if _, err := r.ReadBits(8); err != nil {
			t.Fatal(err)
		}
	}
	got := r.AppendUnread(nil)
	want := data[10:]
	if !bytes.Equal(got, want) {
		t.Fatalf("AppendUnread len=%d, want %d; first=%#x want=%#x", len(got), len(want), got[0], want[0])
	}
}

// TestAppendUnreadEmpty returns nil (or empty) once everything is consumed, so the
// resync scan does not treat a clean frame boundary as buffered junk.
func TestAppendUnreadEmpty(t *testing.T) {
	r := NewReaderSize(bytes.NewReader([]byte{0xAA, 0xBB}), 64)
	if _, err := r.ReadBits(16); err != nil {
		t.Fatal(err)
	}
	if got := r.AppendUnread(nil); len(got) != 0 {
		t.Fatalf("AppendUnread = %v, want empty", got)
	}
}
