// Package progress lets a long operation tell how far it has got.
//
// The command handler puts a Reporter in the context of the command; the code that does the
// work calls Report, which does nothing when nobody listens (tests, the fake agent without a
// stream). Progress is only information: the command still ends with one result, and a
// report that cannot be sent is dropped.
package progress

import (
	"context"
	"sync"
	"time"
)

// Update is one report. Percent is -1 when the operation cannot tell how far it is.
type Update struct {
	// Step is a short stable name ("copying", "defining"), Message a sentence for people.
	Step, Message string
	// Percent is 0 to 100, or -1 for unknown.
	Percent int
	// BytesDone and BytesTotal are set when the step moves data; zero otherwise.
	BytesDone, BytesTotal uint64
	// Index and Count give the position in a sequence of steps ("2 of 5"); zero when unknown.
	Index, Count int
}

// Reporter receives updates. It must not block for long.
type Reporter func(Update)

type ctxKey struct{}

// WithReporter returns a context whose operations report to r.
func WithReporter(ctx context.Context, r Reporter) context.Context {
	return context.WithValue(ctx, ctxKey{}, r)
}

// Report sends u to the context's reporter, if any.
func Report(ctx context.Context, u Update) {
	if r, ok := ctx.Value(ctxKey{}).(Reporter); ok && r != nil {
		r(u)
	}
}

// Bytes reports done of total bytes in a step, with the percentage worked out. A total of
// zero is "unknown size": the percentage is -1.
func Bytes(ctx context.Context, step, message string, done, total uint64) {
	pct := -1
	if total > 0 {
		pct = int(min(done, total) * 100 / total)
	}
	Report(ctx, Update{Step: step, Message: message, Percent: pct, BytesDone: done, BytesTotal: total})
}

// Sequence reports a fixed number of steps one after the other.
type Sequence struct {
	ctx   context.Context
	count int
	index int
}

// NewSequence starts a sequence of count steps.
func NewSequence(ctx context.Context, count int) *Sequence { return &Sequence{ctx: ctx, count: count} }

// Next reports that the next step has begun. The percentage is the share of steps finished.
func (s *Sequence) Next(step, message string) {
	if s == nil {
		return
	}
	s.index++
	Report(s.ctx, Update{
		Step: step, Message: message, Index: s.index, Count: s.count,
		Percent: (s.index - 1) * 100 / max(s.count, 1),
	})
}

// Throttle wraps r so that it is called at most once per interval, except when the step
// changes (that is always passed on). The updates in between are dropped, which is fine:
// the next one says where the operation is.
func Throttle(r Reporter, interval time.Duration, now func() time.Time) Reporter {
	var (
		mu       sync.Mutex
		last     time.Time
		lastStep string
	)
	return func(u Update) {
		mu.Lock()
		t := now()
		pass := u.Step != lastStep || t.Sub(last) >= interval
		if pass {
			last, lastStep = t, u.Step
		}
		mu.Unlock()
		if pass {
			r(u)
		}
	}
}
