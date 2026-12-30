package maintenance

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func memLock() func(context.Context) (func(), bool, error) {
	var mu sync.Mutex
	var held bool
	return func(context.Context) (func(), bool, error) {
		mu.Lock()
		defer mu.Unlock()
		if held {
			return nil, false, nil
		}
		held = true
		var once sync.Once
		return func() {
			once.Do(func() {
				mu.Lock()
				held = false
				mu.Unlock()
			})
		}, true, nil
	}
}

func TestPauseAcquireStatusRelease(t *testing.T) {
	ctx := context.Background()
	pm := &PauseManager{Lock: memLock()}
	defer pm.Close()

	st, err := pm.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Paused || st.RepackActive || st.Lease != nil {
		t.Fatalf("initial status = %+v, want unpaused/inactive", st)
	}

	lease, err := pm.Acquire(ctx, 5*time.Minute, time.Second, "nightly backup")
	if err != nil {
		t.Fatal(err)
	}
	if lease.LeaseID == "" || lease.Reason != "nightly backup" || lease.TTL != 5*time.Minute {
		t.Fatalf("unexpected lease: %+v", lease)
	}

	st, err = pm.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Paused || st.RepackActive || st.Lease == nil || st.Lease.LeaseID != lease.LeaseID {
		t.Fatalf("paused status = %+v", st)
	}

	// Duplicate acquire fails immediately with ErrPauseHeld.
	if _, err := pm.Acquire(ctx, time.Minute, time.Second, "second"); !errors.Is(err, ErrPauseHeld) {
		t.Fatalf("duplicate acquire err = %v, want ErrPauseHeld", err)
	}

	// Wrong lease ID is rejected and keeps the active lease.
	if _, err := pm.Release("rp-wrong"); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("wrong release err = %v, want ErrLeaseNotFound", err)
	}

	// Correct release unlocks.
	released, err := pm.Release(lease.LeaseID)
	if err != nil || !released {
		t.Fatalf("release = (%v, %v), want (true, nil)", released, err)
	}

	// Second release is idempotent.
	released, err = pm.Release(lease.LeaseID)
	if err != nil || released {
		t.Fatalf("idempotent release = (%v, %v), want (false, nil)", released, err)
	}

	st, err = pm.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Paused || st.RepackActive || st.Lease != nil {
		t.Fatalf("post-release status = %+v, want unpaused/inactive", st)
	}
}

func TestPauseAutoExpires(t *testing.T) {
	ctx := context.Background()
	pm := &PauseManager{Lock: memLock()}
	defer pm.Close()

	if _, err := pm.Acquire(ctx, 60*time.Millisecond, 0, "short"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(120 * time.Millisecond)

	st, err := pm.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Paused || st.RepackActive || st.Lease != nil {
		t.Fatalf("expired status = %+v, want unpaused/inactive", st)
	}

	// A new lease can now be acquired.
	if _, err := pm.Acquire(ctx, time.Minute, 0, "after expiry"); err != nil {
		t.Fatalf("acquire after expiry: %v", err)
	}
}

func TestPauseDefersRepacker(t *testing.T) {
	ctx := context.Background()
	lock := memLock()
	s := store(t)
	repo, err := s.Create(ctx, "r1", "main")
	if err != nil {
		t.Fatal(err)
	}
	commits(t, repo, 5, "")
	if !needsRepack(t, repo) {
		t.Fatal("expected repo to need repack")
	}

	pm := &PauseManager{Lock: lock}
	defer pm.Close()
	r := &Repacker{Store: s, Lock: lock, Debounce: 50 * time.Millisecond}

	lease, err := pm.Acquire(ctx, time.Minute, 0, "backup")
	if err != nil {
		t.Fatal(err)
	}

	// While paused, Repack defers without error and leaves the repo unpacked.
	if err := r.Repack(ctx, "r1"); err != nil {
		t.Fatalf("repack while paused returned error: %v", err)
	}
	if !needsRepack(t, repo) {
		t.Fatal("repo was repacked while pause lease was held")
	}

	// After release, Repack proceeds.
	if _, err := pm.Release(lease.LeaseID); err != nil {
		t.Fatal(err)
	}
	if err := r.Repack(ctx, "r1"); err != nil {
		t.Fatalf("repack after release: %v", err)
	}
	if needsRepack(t, repo) {
		t.Fatal("repo still needs repack after release and Repack")
	}
}

func TestPauseWaitsForInFlightRepack(t *testing.T) {
	ctx := context.Background()
	lock := memLock()
	pm := &PauseManager{Lock: lock, PollInterval: 10 * time.Millisecond}
	defer pm.Close()

	// Simulate an in-flight repack holding the lock.
	unlock, ok, err := lock(ctx)
	if err != nil || !ok {
		t.Fatalf("lock: ok=%v err=%v", ok, err)
	}

	// Status reports RepackActive while the lock is held externally.
	st, err := pm.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Paused || !st.RepackActive {
		t.Fatalf("status during in-flight repack = %+v, want RepackActive=true", st)
	}

	// With a short wait that expires before unlock, Acquire returns ErrRepackInProgress.
	if _, err := pm.Acquire(ctx, time.Minute, 30*time.Millisecond, "too soon"); !errors.Is(err, ErrRepackInProgress) {
		t.Fatalf("acquire during in-flight repack err = %v, want ErrRepackInProgress", err)
	}

	// Release the in-flight repack shortly after Acquire starts waiting.
	go func() {
		time.Sleep(50 * time.Millisecond)
		unlock()
	}()
	lease, err := pm.Acquire(ctx, time.Minute, 500*time.Millisecond, "waited")
	if err != nil {
		t.Fatalf("acquire after in-flight repack finished: %v", err)
	}
	if lease.LeaseID == "" {
		t.Fatal("expected non-empty lease ID")
	}
}
