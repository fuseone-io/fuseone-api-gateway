// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import (
	"context"
	"testing"
	"time"
)

func TestReviewNoConfirmationBeforeARevisionIsSent(t *testing.T) {
	for _, c := range []struct {
		name             string
		serving, refused int64
	}{
		{"future serving", 6, 0}, {"future refusal", 5, 6},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newStreamFixture(t)
			id := f.open(t, f.instance, "a:1")
			ctx := context.Background()
			if err := f.streams.Sent(ctx, id, 5); err != nil {
				t.Fatal(err)
			}
			_, err := f.report(id, "a:1", true, c.serving, c.refused)
			if err == nil {
				t.Error("acknowledged an unsent revision")
			}
			if got := f.current(t); got.AppliedRevision != nil || got.RefusedRevision != 0 {
				t.Error("future report changed the current data plane")
			}
			f.setRevision(t, 6)
			if err := f.streams.Sent(ctx, id, 6); err != nil {
				t.Fatal(err)
			}
			if v := f.view(t); v.State != StatePending {
				t.Errorf("sent 6, no report for 6: %s", v.State)
			}
			if _, err := f.report(id, "a:1", true, 6, 0); err != nil {
				t.Fatal(err)
			}
			if v := f.view(t); v.State != StateOK {
				t.Errorf("real report: %s", v.State)
			}
		})
	}
}

func TestReviewRefusalOfCurrentRevisionWithNewerCachedServing(t *testing.T) {
	f := newStreamFixture(t)
	id := f.open(t, f.instance, "a:1")
	ctx := context.Background()
	if err := f.streams.Sent(ctx, id, 5); err != nil {
		t.Fatal(err)
	}
	if _, err := f.report(id, "a:1", true, 6, 5); err != nil {
		t.Fatal(err)
	}
	if v := f.view(t); v.State != StateDegraded || v.Reasons[ReasonRefused] != 1 {
		t.Errorf("refusal of 5: %s", v.State)
	}
	f.setRevision(t, 6)
	if err := f.streams.Sent(ctx, id, 6); err != nil {
		t.Fatal(err)
	}
	if v := f.view(t); v.State == StateOK {
		t.Error("cached 6 became a confirmation without a new report")
	}
	if _, err := f.report(id, "a:1", true, 6, 0); err != nil {
		t.Fatal(err)
	}
	if v := f.view(t); v.State != StateOK {
		t.Errorf("confirmed 6: %s", v.State)
	}
}

func TestReviewWithdrawalOfRefusalOnTheSameRevision(t *testing.T) {
	f := newStreamFixture(t)
	id := f.open(t, f.instance, "a:1")
	if err := f.streams.Sent(context.Background(), id, 5); err != nil {
		t.Fatal(err)
	}
	if _, err := f.report(id, "a:1", true, 5, 5); err != nil {
		t.Fatal(err)
	}
	if v := f.view(t); v.State != StateDegraded {
		t.Fatalf("initial refusal: %s", v.State)
	}
	if _, err := f.report(id, "a:1", false, 5, 0); err != nil {
		t.Fatal(err)
	}
	if v := f.view(t); v.State != StateDegraded {
		t.Fatalf("weak report withdrew refusal: %s", v.State)
	}
	if _, err := f.report(id, "a:1", true, 5, 0); err != nil {
		t.Fatal(err)
	}
	if v := f.view(t); v.State != StateOK || f.current(t).RefusedRevision != 0 {
		t.Errorf("still refused after recovery: %s", v.State)
	}
}

func TestReviewUnsentRevisionDoesNotRestartAnOutstandingWait(t *testing.T) {
	dp, dps := oneDP()
	s := confirmedStream(dp)
	s.AppliedRevision = rev(4)
	s.ProgressAt = capNow.Add(-91 * time.Second)
	in := capIn(6, dps, s)
	in.RevisionAt = capNow.Add(-time.Second)
	if st, why := streamOf(t, in); st != StateUnknown || why != ReasonConfirmationTimeout {
		t.Fatalf("no progress on 5 for 91s, 6 not sent: %s %s", st, why)
	}
}

func TestReviewStreamExpiresWithItsInstance(t *testing.T) {
	f := newStreamFixture(t)
	f.open(t, f.instance, "a:1")
	f.exec(t, "UPDATE control_plane_instances SET seen_at=NOW()-interval '70 seconds' WHERE instance_id=$1", f.instance)
	v := f.view(t)
	left := v.DataPlanes[0].Streams[0].ExpiresAt.Sub(v.CheckedAt)
	if left < 0 || left > 20*time.Second {
		t.Fatalf("instance expires within 20 seconds, stream shows %s", left)
	}
}

func TestReviewZeroIsNotProgress(t *testing.T) {
	f := newStreamFixture(t)
	id := f.open(t, f.instance, "a:1")
	ctx := context.Background()
	if err := f.streams.Sent(ctx, id, 0); err != nil {
		t.Fatal(err)
	}
	f.exec(t, "UPDATE data_plane_streams SET progress_at=NOW()-interval '91 seconds' WHERE stream_id=$1", id)
	if _, err := f.report(id, "a:1", true, 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := f.streams.Sent(ctx, id, 5); err != nil {
		t.Fatal(err)
	}
	if v := f.view(t); v.State != StateUnknown || v.Reasons[ReasonConfirmationTimeout] != 1 {
		t.Errorf("zero reset the wait: %s", v.State)
	}
}
