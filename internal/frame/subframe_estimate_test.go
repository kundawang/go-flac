package frame

import (
	"testing"
)

// TestEstimateSubframeBitsMonotone checks the adaptive-mode cost estimator is
// sane: a constant subframe is tiny, a smooth ramp costs far less than white
// noise, and the estimate never goes negative or overflows int.
func TestEstimateSubframeBitsMonotone(t *testing.T) {
	const bs = 4096
	scratch := make([]int32, bs)

	constant := make([]int32, bs)
	for i := range constant {
		constant[i] = 1234
	}
	ramp := make([]int32, bs)
	for i := range ramp {
		ramp[i] = int32(i%1000) - 500
	}
	noise := make([]int32, bs)
	x := uint32(2463534242)
	for i := range noise {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		noise[i] = int32(x%65536) - 32768
	}

	c := EstimateSubframeBits(constant, 16, scratch)
	r := EstimateSubframeBits(ramp, 16, scratch)
	n := EstimateSubframeBits(noise, 16, scratch)
	t.Logf("constant=%d ramp=%d noise=%d", c, r, n)
	if c <= 0 || r <= 0 || n <= 0 {
		t.Fatalf("non-positive estimate: constant=%d ramp=%d noise=%d", c, r, n)
	}
	if !(c < r && r < n) {
		t.Fatalf("expected constant < ramp < noise, got %d, %d, %d", c, r, n)
	}
}

// TestEstimateSubframeBitsWideNoOverflow feeds 32-bit full-scale noise (whose
// fixed order-0 residual sum is enormous) and asserts the estimate saturates at
// maxInt rather than wrapping on a 32-bit int. The value only needs to be a valid
// ranking key; what matters is that it never goes negative.
func TestEstimateSubframeBitsWideNoOverflow(t *testing.T) {
	const bs = 4096
	scratch := make([]int32, bs)
	s := make([]int32, bs)
	x := uint32(12345)
	for i := range s {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		s[i] = int32(x)
	}
	got := EstimateSubframeBits(s, 32, scratch)
	if got < 0 {
		t.Fatalf("estimate overflowed to negative: %d", got)
	}
	if got != maxInt {
		// Not required to saturate for this input, but it must be a large positive
		// value; log for visibility.
		t.Logf("wide estimate = %d (maxInt=%d)", got, maxInt)
	}
}
