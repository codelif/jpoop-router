package daemon

import (
	"testing"

	"github.com/codelif/pi-router/internal/store"
)

func TestBucketMinutesKeepsTheWorstAndWeighsTheAverage(t *testing.T) {
	minutes := []store.LinkMinute{
		{At: 0, SignalAvg: -70, SignalMin: -72, GwSent: 60, GwLost: 0, GwRTTAvgUs: 2000, GwRTTMaxUs: 5000},
		{At: 60, SignalAvg: -80, SignalMin: -88, GwSent: 60, GwLost: 30, GwRTTAvgUs: 8000, GwRTTMaxUs: 90000},
		{At: 900, SignalAvg: -60, GwSent: 60},
	}
	if got := bucketMinutes(minutes, 1); len(got) != 3 {
		t.Fatalf("an hour stays per minute, got %d points", len(got))
	}
	got := bucketMinutes(minutes, 168)
	if len(got) != 2 {
		t.Fatalf("a week of these is two 14 minute buckets, got %+v", got)
	}
	b := got[0]
	if b.GwSent != 120 || b.GwLost != 30 || b.SignalMin != -88 || b.GwRTTMaxUs != 90000 || b.SignalAvg != -75 {
		t.Fatalf("bucket = %+v", b)
	}
	// 60 answers at 2ms and 30 at 8ms
	if b.GwRTTAvgUs != 4000 {
		t.Fatalf("rtt avg = %d, want 4000", b.GwRTTAvgUs)
	}
}
