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

// fakeSource serves a settable revision per environment.
type fakeSource struct {
	mu    sync.Mutex
	revs  map[uuid.UUID]int64
	reads int
}

func (f *fakeSource) set(env uuid.UUID, rev int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revs[env] = rev
}

func (f *fakeSource) Snapshot(_ context.Context, env uuid.UUID) (repository.ConfigSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	rev := f.revs[env]
	return repository.ConfigSnapshot{Revision: rev, JSON: json.RawMessage(fmt.Sprintf(`{"rev":%d}`, rev))}, nil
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
