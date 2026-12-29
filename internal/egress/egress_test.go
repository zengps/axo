package egress

import "testing"

func TestRingSummarySeparatesFinishedRecordsFromRuntimeState(t *testing.T) {
	ring := NewRing(2)
	ring.Add(Event{Outcome: "ok", Session: "session-a", DurationMS: 100, FirstTokenMS: 40})
	ring.Add(Event{Outcome: "upstream_error", Session: "session-a", DurationMS: 300})

	summary := ring.Summary()
	if summary.Finished != 2 || summary.Recorded != 2 || summary.Sessions != 1 || summary.Failed != 1 {
		t.Fatalf("unexpected summary after two events: %+v", summary)
	}
	if summary.AvgDurationMS == nil || *summary.AvgDurationMS != 200 {
		t.Fatalf("unexpected average duration: %+v", summary.AvgDurationMS)
	}
	if summary.AvgFirstTokenMS == nil || *summary.AvgFirstTokenMS != 40 {
		t.Fatalf("unexpected average first token: %+v", summary.AvgFirstTokenMS)
	}

	ring.Add(Event{Outcome: "ok", Session: "session-b", DurationMS: 500})
	summary = ring.Summary()
	if summary.Finished != 3 || summary.Recorded != 2 || summary.Sessions != 2 || summary.Failed != 1 {
		t.Fatalf("unexpected summary after ring rollover: %+v", summary)
	}
}
