// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package repository

import "testing"

// A stream whose gateway reports that an earlier configuration remains in
// its cache is degraded, whatever it confirmed.
func TestAStreamWithAnUnsafeCacheIsDegraded(t *testing.T) {
	dp, dps := oneDP()
	s := confirmedStream(dp)
	s.CacheUnsafe = true
	if state, why := streamOf(t, capIn(5, dps, s)); state != StateDegraded || why != ReasonCacheUnsafe {
		t.Fatalf("state %s %s, want %s %s", state, why, StateDegraded, ReasonCacheUnsafe)
	}
}

func TestACacheErrorIsTold(t *testing.T) {
	for _, c := range []struct {
		errors []string
		want   bool
	}{
		{nil, false},
		{[]string{"route r1: no upstream"}, false},
		{[]string{"route r1: no upstream", CacheErrorPrefix + " an earlier configuration remains"}, true},
		{[]string{"routes: cache: x"}, false},
	} {
		if got := cacheUnsafe(c.errors); got != c.want {
			t.Errorf("%q: %v, want %v", c.errors, got, c.want)
		}
	}
}
