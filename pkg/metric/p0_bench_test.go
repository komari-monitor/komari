package metric

import "testing"

func BenchmarkDigestDecode(b *testing.B) {
	td := NewTDigest(defaultTDigestCompression)
	for i := 0; i < 120; i++ {
		td.Add(float64(i)*0.73+float64(i%7)*1.9, 1)
	}
	blob := encodeStoredTDigest(td)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		raw, err := decodeStoredTDigest(blob)
		if err != nil {
			b.Fatal(err)
		}
		if len(raw) == 0 {
			b.Fatal("empty decoded digest")
		}
	}
}

func BenchmarkDigestDecoderInit(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		dec, err := newDigestDecoder()
		if err != nil {
			b.Fatal(err)
		}
		dec.Close()
	}
}
