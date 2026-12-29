package metricstore

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"

	"github.com/klauspost/compress/zstd"
)

type TDigest struct {
	compression float64
	centroids   []centroid
	count       float64
	min, max    float64
	processed   bool
}

type centroid struct {
	mean, weight float64
}

const (
	defaultTDigestCompression = 30.0
	tdigestMagic0             = 'T'
	tdigestMagic1             = 'D'
	tdigestVersion            = 1

	storedDigestTypeZstd   = 'Z'
	storedDigestTypeRaw    = 'U'
	storedDigestVersion    = 1
	storedDigestHeaderSize = 3
)

func NewTDigest(compression float64) *TDigest {
	if compression <= 1 {
		compression = defaultTDigestCompression
	}
	return &TDigest{compression: compression, min: math.Inf(1), max: math.Inf(-1), processed: true}
}

func (t *TDigest) clone() *TDigest {
	if t == nil {
		return nil
	}
	c := *t
	c.centroids = append([]centroid(nil), t.centroids...)
	return &c
}

func (t *TDigest) Add(x, w float64) {
	if w <= 0 || math.IsNaN(x) || math.IsInf(x, 0) {
		return
	}
	t.centroids = append(t.centroids, centroid{mean: x, weight: w})
	t.count += w
	if x < t.min {
		t.min = x
	}
	if x > t.max {
		t.max = x
	}
	t.processed = false
	if len(t.centroids) > int(8*t.compression)+16 {
		t.process()
	}
}

func (t *TDigest) Merge(other *TDigest) {
	if other == nil || other.count == 0 {
		return
	}
	t.centroids = append(t.centroids, other.centroids...)
	t.count += other.count
	if other.min < t.min {
		t.min = other.min
	}
	if other.max > t.max {
		t.max = other.max
	}
	t.processed = false
	if len(t.centroids) > int(8*t.compression)+16 {
		t.process()
	}
}

func (t *TDigest) Count() float64 { return t.count }

func (t *TDigest) process() {
	if t.processed {
		return
	}
	if len(t.centroids) == 0 {
		t.processed = true
		return
	}
	slices.SortFunc(t.centroids, func(a, b centroid) int { return cmp.Compare(a.mean, b.mean) })
	total := t.count
	merged := t.centroids[:0]
	cur := t.centroids[0]
	weightBefore := 0.0
	for i := 1; i < len(t.centroids); i++ {
		next := t.centroids[i]
		proposed := cur.weight + next.weight
		q := (weightBefore + proposed/2) / total
		limit := 4 * total * q * (1 - q) / t.compression
		// Keep the -1 failure sentinel and the fastest successful ping
		// separate when compacting mixed rollups.
		boundary := t.min == -1 && (cur.mean == -1 || (len(merged) > 0 && merged[len(merged)-1].mean == -1))
		if (!boundary || cur.mean == next.mean) && (proposed <= limit || (limit < 1 && proposed <= 1)) {
			cur.mean += next.weight * (next.mean - cur.mean) / proposed
			cur.weight = proposed
		} else {
			merged = append(merged, cur)
			weightBefore += cur.weight
			cur = next
		}
	}
	t.centroids = append(merged, cur)
	t.processed = true
}

func (t *TDigest) compact() {
	if t == nil {
		return
	}
	t.process()
	t.centroids = slices.Clip(t.centroids)
}

func (t *TDigest) Quantile(q float64) float64 {
	t.process()
	n := len(t.centroids)
	if n == 0 {
		return math.NaN()
	}
	if q <= 0 {
		return t.min
	}
	if q >= 1 {
		return t.max
	}
	if n == 1 {
		return t.centroids[0].mean
	}
	index := q * t.count
	c0 := t.centroids[0]
	if index < c0.weight/2 {
		return t.min + (c0.mean-t.min)*(index/(c0.weight/2))
	}
	weightSoFar := c0.weight / 2
	for i := 0; i < n-1; i++ {
		c, next := t.centroids[i], t.centroids[i+1]
		dw := (c.weight + next.weight) / 2
		if index < weightSoFar+dw {
			z := (index - weightSoFar) / dw
			return c.mean*(1-z) + next.mean*z
		}
		weightSoFar += dw
	}
	cl := t.centroids[n-1]
	z := min((index-weightSoFar)/(cl.weight/2), 1.0)
	return cl.mean + (t.max-cl.mean)*z
}

func (t *TDigest) Encode() []byte {
	t.process()
	n := len(t.centroids)
	buf := make([]byte, 3+32+4+n*16)
	buf[0], buf[1], buf[2] = tdigestMagic0, tdigestMagic1, tdigestVersion
	off := 3
	putF := func(f float64) {
		binary.LittleEndian.PutUint64(buf[off:], math.Float64bits(f))
		off += 8
	}
	putF(t.compression)
	putF(t.min)
	putF(t.max)
	putF(t.count)
	binary.LittleEndian.PutUint32(buf[off:], uint32(n))
	off += 4
	for _, c := range t.centroids {
		putF(c.mean)
		putF(c.weight)
	}
	return buf
}

func DecodeTDigest(b []byte) (*TDigest, error) {
	if len(b) == 0 {
		return NewTDigest(defaultTDigestCompression), nil
	}
	decoded, err := decodeStoredTDigest(b)
	if err != nil {
		return nil, err
	}
	b = decoded
	if len(b) < 39 || b[0] != tdigestMagic0 || b[1] != tdigestMagic1 {
		return nil, errors.New("metric: invalid t-digest blob")
	}
	if b[2] != tdigestVersion {
		return nil, errors.New("metric: unsupported t-digest version")
	}
	off := 3
	getF := func() float64 {
		v := math.Float64frombits(binary.LittleEndian.Uint64(b[off : off+8]))
		off += 8
		return v
	}
	t := &TDigest{processed: true}
	t.compression = getF()
	t.min = getF()
	t.max = getF()
	t.count = getF()
	n := int(binary.LittleEndian.Uint32(b[off : off+4]))
	off += 4
	if n < 0 || off+n*16 > len(b) {
		return nil, errors.New("metric: truncated t-digest blob")
	}
	t.centroids = make([]centroid, n)
	for i := range t.centroids {
		t.centroids[i] = centroid{mean: getF(), weight: getF()}
	}
	if t.compression <= 1 {
		t.compression = defaultTDigestCompression
	}
	return t, nil
}

var (
	digestEncOnce sync.Once
	digestEnc     *zstd.Encoder
	digestEncErr  error
	digestDecOnce sync.Once
	digestDec     *zstd.Decoder
	digestDecErr  error
)

func encodeStoredTDigest(t *TDigest) []byte {
	if t == nil {
		return nil
	}
	raw := t.Encode()
	digestEncOnce.Do(func() {
		digestEnc, digestEncErr = zstd.NewWriter(nil,
			zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(1)),
			zstd.WithEncoderConcurrency(1),
			zstd.WithLowerEncoderMem(true),
		)
	})
	if digestEncErr != nil {
		return append([]byte(nil), raw...)
	}
	compressed := digestEnc.EncodeAll(raw, nil)
	if len(compressed)+storedDigestHeaderSize < len(raw) {
		out := make([]byte, storedDigestHeaderSize+len(compressed))
		out[0], out[1], out[2] = tdigestMagic0, storedDigestTypeZstd, storedDigestVersion
		copy(out[storedDigestHeaderSize:], compressed)
		return out
	}
	out := make([]byte, storedDigestHeaderSize+len(raw))
	out[0], out[1], out[2] = tdigestMagic0, storedDigestTypeRaw, storedDigestVersion
	copy(out[storedDigestHeaderSize:], raw)
	return out
}

func decodeStoredTDigest(blob []byte) ([]byte, error) {
	if len(blob) < storedDigestHeaderSize || blob[0] != tdigestMagic0 {
		return blob, nil
	}
	switch blob[1] {
	case tdigestMagic1:
		return blob, nil
	case storedDigestTypeRaw:
		if blob[2] != storedDigestVersion {
			return nil, fmt.Errorf("metric: unsupported stored t-digest version %d", blob[2])
		}
		return blob[storedDigestHeaderSize:], nil
	case storedDigestTypeZstd:
		if blob[2] != storedDigestVersion {
			return nil, fmt.Errorf("metric: unsupported stored t-digest version %d", blob[2])
		}
		digestDecOnce.Do(func() {
			digestDec, digestDecErr = zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true))
		})
		if digestDecErr != nil {
			return nil, digestDecErr
		}
		raw, err := digestDec.DecodeAll(blob[storedDigestHeaderSize:], nil)
		if err != nil {
			return nil, fmt.Errorf("metric: decode compressed t-digest: %w", err)
		}
		return raw, nil
	default:
		return nil, fmt.Errorf("metric: invalid stored t-digest type %q", blob[1])
	}
}
