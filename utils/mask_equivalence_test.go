package utils

// Function index: L12 referenceMask L68 TestMaskReference

// referenceMask uses a fresh edit-distance matrix for every window to check the optimized implementation.
import (
	"math/rand"
	"strings"
	"testing"
)

func referenceMask(s string, words []string) string {
	if s == "" || len(words) == 0 {
		return s
	}
	r := []rune(s)
	mask := make([]bool, len(r))
	for _, word := range words {
		w := []rune(strings.TrimSpace(word))
		n := len(w)
		if n == 0 {
			continue
		}
		for start := 0; start+n <= len(r); start++ {
			d := make([][]int, n+1)
			for i := range d {
				d[i] = make([]int, n+1)
				d[i][0] = i
				d[0][i] = i
			}
			for i, x := range r[start : start+n] {
				for j, y := range w {
					cost := 1
					if x == y {
						cost = 0
					}
					d[i+1][j+1] = min(d[i][j]+cost, d[i][j+1]+1, d[i+1][j]+1)
				}
			}
			if 1-float64(d[n][n])/float64(n) >= 0.8 {
				for j := range n {
					mask[start+j] = true
				}
			}
		}
	}
	var b strings.Builder
	for i := 0; i < len(r); {
		if !mask[i] {
			b.WriteRune(r[i])
			i++
			continue
		}
		start := i
		for i < len(r) && mask[i] {
			i++
		}
		if i-start > 5 {
			b.WriteRune(r[start])
		}
		b.WriteString("********")
		if i-start > 5 {
			b.WriteRune(r[i-1])
		}
	}
	return b.String()
}
func TestMaskReference(t *testing.T) {
	rng := rand.New(rand.NewSource(31))
	alphabet := []rune("台ab😊 ")
	for i := range 300 {
		r := make([]rune, 5+rng.Intn(12))
		for j := range r {
			r[j] = alphabet[rng.Intn(len(alphabet))]
		}
		a := rng.Intn(len(r))
		b := a + 1 + rng.Intn(len(r)-a)
		word := string(r[a:b])
		s := string(r)
		if i%13 == 0 {
			s += "\xff\xff"
		}
		words := []string{word, word, "ab", " aab台b "}
		if got, want := DataMasking(s, words), referenceMask(s, words); got != want {
			t.Fatalf("%q, %q: got %q want %q", s, words, got, want)
		}
	}
}
