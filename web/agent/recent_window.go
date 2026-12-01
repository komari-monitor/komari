package agent

// recentWindow is a time-ordered ring of raw reports for one agent. Trimming
// and appending only move indices, so a full window never copies or grows.
//   at          L25  index into the ring
//   trimBefore  L28  drop reports older than cutoff
//   insert      L40  ordered insert; in-order appends skip the search
//   grow        L56  double the ring
//   snapshot    L65  copy the live range out in order

import (
	"sort"
	"time"

	v2 "github.com/komari-monitor/komari/protocol/v2"
)

const recentWindowInitialCap = 16

type recentWindow struct {
	buf       []v2.Report
	head, len int
}

func (w *recentWindow) at(i int) *v2.Report { return &w.buf[(w.head+i)%cap(w.buf)] }

// trimBefore drops the leading reports older than cutoff.
func (w *recentWindow) trimBefore(cutoff time.Time) {
	for w.len > 0 && w.buf[w.head].UpdatedAt.Before(cutoff) {
		w.buf[w.head] = v2.Report{}
		if w.head++; w.head == cap(w.buf) {
			w.head = 0
		}
		w.len--
	}
}

// insert keeps the window ordered by UpdatedAt. Reports usually arrive in
// order, so the search and shift only run for out-of-order timestamps.
func (w *recentWindow) insert(report v2.Report) {
	if w.len == cap(w.buf) {
		w.grow()
	}
	at := w.len
	if at > 0 && w.at(at-1).UpdatedAt.After(report.UpdatedAt) {
		at = sort.Search(w.len, func(i int) bool { return w.at(i).UpdatedAt.After(report.UpdatedAt) })
		for i := w.len; i > at; i-- {
			*w.at(i) = *w.at(i - 1)
		}
	}
	*w.at(at) = report
	w.len++
}

// grow doubles the ring and unwraps it.
func (w *recentWindow) grow() {
	grown := make([]v2.Report, max(2*cap(w.buf), recentWindowInitialCap))
	for i := range w.len {
		grown[i] = *w.at(i)
	}
	w.buf, w.head = grown, 0
}

// snapshot returns an ordered copy of the live range.
func (w *recentWindow) snapshot() []v2.Report {
	out := make([]v2.Report, w.len)
	first := min(w.len, cap(w.buf)-w.head)
	copy(out, w.buf[w.head:w.head+first])
	copy(out[first:], w.buf[:w.len-first])
	return out
}
