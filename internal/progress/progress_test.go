package progress_test

import (
	"context"
	"testing"
	"time"

	"github.com/virtmm/svmm-agent/internal/progress"
)

func collect() (progress.Reporter, *[]progress.Update) {
	var got []progress.Update
	return func(u progress.Update) { got = append(got, u) }, &got
}

func TestReportWithoutAReporterDoesNothing(t *testing.T) {
	progress.Report(context.Background(), progress.Update{Step: "x"}) // must not panic
	progress.Bytes(context.Background(), "x", "", 1, 2)
	progress.NewSequence(context.Background(), 2).Next("a", "")
}

func TestBytesWorksOutThePercentage(t *testing.T) {
	r, got := collect()
	ctx := progress.WithReporter(context.Background(), r)
	progress.Bytes(ctx, "copying", "", 25, 100)
	progress.Bytes(ctx, "copying", "", 500, 100) // more than expected stays at 100
	progress.Bytes(ctx, "copying", "", 5, 0)     // unknown size
	want := []int{25, 100, -1}
	for i, u := range *got {
		if u.Percent != want[i] {
			t.Errorf("update %d percent = %d, want %d", i, u.Percent, want[i])
		}
	}
}

func TestSequenceCountsSteps(t *testing.T) {
	r, got := collect()
	s := progress.NewSequence(progress.WithReporter(context.Background(), r), 4)
	s.Next("a", "first")
	s.Next("b", "second")
	if len(*got) != 2 || (*got)[1].Index != 2 || (*got)[1].Count != 4 || (*got)[1].Percent != 25 {
		t.Fatalf("updates = %+v", *got)
	}
}

func TestThrottleDropsQuickUpdatesButNotANewStep(t *testing.T) {
	r, got := collect()
	clock := time.Unix(0, 0)
	th := progress.Throttle(r, time.Second, func() time.Time { return clock })

	th(progress.Update{Step: "copy", Percent: 1})
	clock = clock.Add(100 * time.Millisecond)
	th(progress.Update{Step: "copy", Percent: 2}) // too soon
	th(progress.Update{Step: "sync", Percent: 3}) // a new step always passes
	clock = clock.Add(2 * time.Second)
	th(progress.Update{Step: "sync", Percent: 4})

	var pcts []int
	for _, u := range *got {
		pcts = append(pcts, u.Percent)
	}
	if len(pcts) != 3 || pcts[0] != 1 || pcts[1] != 3 || pcts[2] != 4 {
		t.Fatalf("passed %v", pcts)
	}
}
