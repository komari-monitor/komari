package metric

// Function index: L11 TestWindowRetentionCost

// TestWindowRetentionCost covers compressed tails, live labels and direct sample buffers.
import (
	"slices"
	"testing"
)

func TestWindowRetentionCost(t *testing.T) {
	samples := make([]rawSample, 1024)
	for i := range samples {
		samples[i] = rawSample{timestamp: int64(i-512) * 1000, value: float64(i), labelID: uint32(i % 64)}
	}
	t.Run("R81CompressedTail", func(t *testing.T) {
		var block compressedRawSamples
		block.append(samples)
		if dropped := pruneCompressedRawSamples(&block, samples[1020].timestamp); dropped != 1020 || block.count != 4 {
			t.Fatal(dropped, block.count)
		}
		decoder := newRawSampleDecoder(block)
		for _, want := range samples[1020:] {
			if got, ok := decoder.next(); !ok || got != want {
				t.Fatal(got, want)
			}
		}
		t.Logf("retained capacity %d bytes", cap(block.data))
		if cap(block.data) > 128 {
			t.Fatal("retaining expired compressed storage")
		}
	})
	t.Run("R82LiveLabels", func(t *testing.T) {
		s := rawSeries{samples: samples, labelHashes: make([]string, 64)}
		n := testing.AllocsPerRun(50, func() { compactRawLabels(&s) })
		t.Logf("allocs/op %.0f", n)
		if n != 0 || len(s.labelHashes) != 64 || s.samples[63].labelID != 63 {
			t.Fatal(n, len(s.labelHashes))
		}
	})
	t.Run("R90DirectTail", func(t *testing.T) {
		s := rawSeries{samples: slices.Clone(samples)}
		if n := pruneRawSeries(&s, samples[1020].timestamp); n != 1020 || !slices.Equal(s.samples, samples[1020:]) {
			t.Fatal(n, s.samples)
		}
		t.Logf("retained capacity %d samples", cap(s.samples))
		if cap(s.samples) > 16 {
			t.Fatal("retaining expired direct storage")
		}
	})
}
