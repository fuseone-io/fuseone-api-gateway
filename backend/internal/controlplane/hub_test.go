// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/fuseone/api-gateway/internal/repository"
)

// fakeSource serves a settable revision per environment. `reads` counts
// the reads, `builds` those that made a snapshot (the revision was newer
// than the one known).
type fakeSource struct {
	mu     sync.Mutex
	revs   map[uuid.UUID]int64
	reads  int
	builds int
	// body, if set, is the configuration of env at rev.
	body func(env uuid.UUID, rev int64) string
}

func (f *fakeSource) set(env uuid.UUID, rev int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revs[env] = rev
}

func (f *fakeSource) SnapshotSince(_ context.Context, env uuid.UUID, known int64) (repository.ConfigSnapshot, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	rev := f.revs[env]
	if rev <= known {
		return repository.ConfigSnapshot{Revision: rev}, false, nil
	}
	f.builds++
	if f.body != nil {
		return repository.ConfigSnapshot{Revision: rev, JSON: json.RawMessage(f.body(env, rev))}, true, nil
	}
	return repository.ConfigSnapshot{Revision: rev, JSON: json.RawMessage(fmt.Sprintf(`{"rev":%d}`, rev))}, true, nil
}

func (f *fakeSource) counts() (reads, builds int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads, f.builds
}

// Hold the new revision between its read and publication, so the extra
// subscriber always joins during Changed.
type heldUpdate struct {
	*fakeSource
	read, release chan struct{}
}

func (h *heldUpdate) SnapshotSince(ctx context.Context, env uuid.UUID, known int64) (repository.ConfigSnapshot, bool, error) {
	snap, changed, err := h.fakeSource.SnapshotSince(ctx, env, known)
	if changed && known == 7 {
		close(h.read)
		select {
		case <-h.release:
		case <-ctx.Done():
			return repository.ConfigSnapshot{}, false, ctx.Err()
		}
	}
	return snap, changed, err
}

// With a hundred data planes on an environment, checks that find nothing
// new build no snapshot; a change made while one more subscribes reaches
// every one of them.
func TestUnchangedRevisionsBuildNoSnapshot(t *testing.T) {
	src := &heldUpdate{
		fakeSource: &fakeSource{revs: map[uuid.UUID]int64{}},
		read:       make(chan struct{}), release: make(chan struct{}),
	}
	hub := NewHub(src)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	env := uuid.New()
	src.set(env, 7)
	subs := make([]*Sub, 100)
	for i := range subs {
		sub, snap, err := hub.Subscribe(ctx, env, fmt.Sprint("dp-", i))
		if err != nil || snap.Revision != 7 {
			t.Fatalf("subscribe %d: %d %v", i, snap.Revision, err)
		}
		defer hub.Unsubscribe(sub)
		subs[i] = sub
	}
	reads, builds := src.counts()
	for range 20 {
		hub.RefreshAll(ctx)
		if err := hub.Changed(ctx, env); err != nil {
			t.Fatal(err)
		}
	}
	r, b := src.counts()
	if b != builds {
		t.Fatalf("%d snapshots built in 20 cycles without a change", b-builds)
	}
	if r-reads != 40 {
		t.Fatalf("%d revision reads for 40 checks", r-reads)
	}
	// Both calls are synchronous. All sends to the buffered channels have
	// completed, so there is no need for a timeout per subscriber.
	for i, s := range subs {
		select {
		case snap := <-s.Updates():
			t.Fatalf("subscriber %d unexpectedly received %d", i, snap.Revision)
		default:
		}
	}

	src.set(env, 8)
	done := make(chan error, 1)
	go func() { done <- hub.Changed(ctx, env) }()
	select {
	case <-src.read:
	case err := <-done:
		t.Fatalf("change finished before the read barrier: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	sub, first, err := hub.Subscribe(ctx, env, "dp-late")
	if err != nil {
		t.Fatal(err)
	}
	defer hub.Unsubscribe(sub)
	if first.Revision != 7 || string(first.JSON) != `{"rev":7}` {
		t.Fatalf("late subscriber started at %d %s", first.Revision, first.JSON)
	}
	close(src.release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	for i, s := range append(subs, sub) {
		if got := next(t, s); got.Revision != 8 || string(got.JSON) != `{"rev":8}` {
			t.Fatalf("subscriber %d got %d %s", i, got.Revision, got.JSON)
		}
	}
	if _, b2 := src.counts(); b2-b != 1 {
		t.Fatalf("%d snapshots built for one change", b2-b)
	}
}

func next(t *testing.T, s *Sub) repository.ConfigSnapshot {
	t.Helper()
	select {
	case snap := <-s.Updates():
		return snap
	case <-time.After(2 * time.Second):
		t.Fatal("no update")
	}
	return repository.ConfigSnapshot{}
}

func none(t *testing.T, s *Sub) {
	t.Helper()
	select {
	case snap := <-s.Updates():
		t.Fatalf("unexpected update %d", snap.Revision)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestSubscribersGetTheCurrentThenNewerRevisions(t *testing.T) {
	src := &fakeSource{revs: map[uuid.UUID]int64{}}
	hub := NewHub(src)
	ctx := context.Background()
	env := uuid.New()
	src.set(env, 3)

	sub, first, err := hub.Subscribe(ctx, env, "s1")
	if err != nil || first.Revision != 3 {
		t.Fatalf("first: %d %v", first.Revision, err)
	}
	defer hub.Unsubscribe(sub)

	src.set(env, 4)
	_ = hub.Changed(ctx, env)
	if got := next(t, sub); got.Revision != 4 {
		t.Fatalf("got %d", got.Revision)
	}
	// Nothing new: nothing sent.
	_ = hub.Changed(ctx, env)
	none(t, sub)
}

func TestASlowSubscriberGetsOnlyTheLatest(t *testing.T) {
	src := &fakeSource{revs: map[uuid.UUID]int64{}}
	hub := NewHub(src)
	ctx := context.Background()
	env := uuid.New()
	sub, _, _ := hub.Subscribe(ctx, env, "s1")
	defer hub.Unsubscribe(sub)

	for rev := int64(1); rev <= 5; rev++ {
		src.set(env, rev)
		_ = hub.Changed(ctx, env)
	}
	if got := next(t, sub); got.Revision != 5 {
		t.Fatalf("got %d, want the latest (5)", got.Revision)
	}
	none(t, sub)
}

func TestEnvironmentsAreSeparateAndSnapshotsShared(t *testing.T) {
	src := &fakeSource{revs: map[uuid.UUID]int64{}}
	hub := NewHub(src)
	ctx := context.Background()
	a, b := uuid.New(), uuid.New()
	subA1, _, _ := hub.Subscribe(ctx, a, "a1")
	subA2, _, _ := hub.Subscribe(ctx, a, "a2")
	subB, _, _ := hub.Subscribe(ctx, b, "b1")
	defer hub.Unsubscribe(subA1)
	defer hub.Unsubscribe(subA2)
	defer hub.Unsubscribe(subB)

	reads := src.reads
	src.set(a, 9)
	_ = hub.Changed(ctx, a)
	if next(t, subA1).Revision != 9 || next(t, subA2).Revision != 9 {
		t.Fatal("a's subscribers missed the change")
	}
	none(t, subB)
	if src.reads-reads != 1 {
		t.Fatalf("%d reads for one change: the snapshot should be read once", src.reads-reads)
	}
}

func TestKickEndsTheSubscriptionsOfASerial(t *testing.T) {
	src := &fakeSource{revs: map[uuid.UUID]int64{}}
	hub := NewHub(src)
	ctx := context.Background()
	env := uuid.New()
	kept, _, _ := hub.Subscribe(ctx, env, "keep")
	gone, _, _ := hub.Subscribe(ctx, env, "revoked")
	defer hub.Unsubscribe(kept)
	defer hub.Unsubscribe(gone)

	hub.Kick([]string{"revoked"})
	select {
	case <-gone.Kicked():
	case <-time.After(time.Second):
		t.Fatal("not kicked")
	}
	select {
	case <-kept.Kicked():
		t.Fatal("the other subscription was kicked too")
	default:
	}
}

func TestRefreshAllCatchesUpMissedChanges(t *testing.T) {
	src := &fakeSource{revs: map[uuid.UUID]int64{}}
	hub := NewHub(src)
	ctx := context.Background()
	env := uuid.New()
	sub, _, _ := hub.Subscribe(ctx, env, "s1")
	defer hub.Unsubscribe(sub)

	src.set(env, 2) // no Changed: the notification was lost
	hub.RefreshAll(ctx)
	if got := next(t, sub); got.Revision != 2 {
		t.Fatalf("got %d", got.Revision)
	}
}

// A data plane reconnecting: its new stream subscribes while the old one,
// the environment's last, goes away. The new one must stay registered and
// get the next revision.
func TestAReconnectingSubscriberKeepsGettingUpdates(t *testing.T) {
	src := &fakeSource{revs: map[uuid.UUID]int64{}}
	hub := NewHub(src)
	ctx := context.Background()
	env := uuid.New()
	src.set(env, 1)

	old, _, err := hub.Subscribe(ctx, env, "s")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5000; i++ {
		var fresh *Sub
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); hub.Unsubscribe(old) }()
		go func() {
			defer wg.Done()
			s, _, err := hub.Subscribe(ctx, env, "s")
			if err != nil {
				t.Error(err)
			}
			fresh = s
		}()
		wg.Wait()
		hub.mu.Lock()
		registered := false
		if st, ok := hub.envs[env]; ok {
			_, registered = st.subs[fresh]
		}
		hub.mu.Unlock()
		if !registered {
			src.set(env, int64(i+2))
			hub.RefreshAll(ctx)
			select {
			case <-fresh.Updates():
			case <-time.After(100 * time.Millisecond):
				t.Fatalf("after %d reconnections the new subscriber gets no updates", i+1)
			}
		}
		old = fresh
	}
}

// pausedSource answers its first read with revision 1 only after the test
// changed the revision to 2 and notified the hub: the notification arrives
// while the first subscriber of the environment is still reading.
type pausedSource struct {
	fakeSource
	once    sync.Once
	reading chan struct{}
	resume  chan struct{}
}

func (p *pausedSource) SnapshotSince(ctx context.Context, env uuid.UUID, known int64) (repository.ConfigSnapshot, bool, error) {
	first := false
	p.once.Do(func() { first = true })
	if !first {
		return p.fakeSource.SnapshotSince(ctx, env, known)
	}
	snap, changed, err := p.fakeSource.SnapshotSince(ctx, env, known)
	close(p.reading)
	<-p.resume
	return snap, changed, err
}

func TestAChangeDuringTheFirstSubscriptionIsNotMissed(t *testing.T) {
	env := uuid.New()
	src := &pausedSource{fakeSource: fakeSource{revs: map[uuid.UUID]int64{env: 1}},
		reading: make(chan struct{}), resume: make(chan struct{})}
	hub := NewHub(src)
	ctx := context.Background()

	type subscribed struct {
		sub  *Sub
		snap repository.ConfigSnapshot
	}
	done := make(chan subscribed)
	go func() {
		sub, snap, err := hub.Subscribe(ctx, env, "dp-1")
		if err != nil {
			t.Error(err)
		}
		done <- subscribed{sub, snap}
	}()
	<-src.reading
	src.set(env, 2)
	if err := hub.Changed(ctx, env); err != nil {
		t.Fatal(err)
	}
	close(src.resume)
	got := <-done
	if got.snap.Revision == 2 {
		return // it read the change itself
	}
	if snap := next(t, got.sub); snap.Revision != 2 {
		t.Fatalf("revision %d, want 2", snap.Revision)
	}
}

// revokedSerials is a Revocations of a fixed set.
type revokedSerials []string

func (r revokedSerials) InactiveSerials(_ context.Context, serials []string) ([]string, error) {
	var out []string
	for _, s := range serials {
		for _, revoked := range r {
			if s == revoked {
				out = append(out, s)
			}
		}
	}
	return out, nil
}

// A refresh ends the subscriptions of certificates revoked meanwhile
// before it hands a new revision: they get none.
func TestARefreshEndsRevokedSubscriptionsBeforeUpdating(t *testing.T) {
	ctx := context.Background()
	src := &fakeSource{revs: map[uuid.UUID]int64{}}
	env := uuid.New()
	src.set(env, 1)
	hub := NewHub(src)
	hub.WatchRevocations(revokedSerials{"revoked"})
	gone, _, _ := hub.Subscribe(ctx, env, "revoked")
	kept, _, _ := hub.Subscribe(ctx, env, "active")
	defer hub.Unsubscribe(gone)
	defer hub.Unsubscribe(kept)

	src.set(env, 2)
	hub.RefreshAll(ctx)
	select {
	case <-gone.Kicked():
	default:
		t.Fatal("the revoked subscription was not ended")
	}
	select {
	case snap := <-gone.Updates():
		t.Fatalf("the revoked subscription got revision %d", snap.Revision)
	default:
	}
	select {
	case <-kept.Kicked():
		t.Fatal("an active subscription was ended")
	case snap := <-kept.Updates():
		if snap.Revision != 2 {
			t.Fatalf("revision %d", snap.Revision)
		}
	case <-time.After(time.Second):
		t.Fatal("the active subscription got no update")
	}
}
