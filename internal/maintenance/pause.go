package maintenance

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

const (
	// DefaultPauseTTL is how long a repack-pause lease stays active when the caller omits ttlSeconds.
	DefaultPauseTTL = 10 * time.Minute
	// MinPauseTTL is the shortest permitted repack-pause lease duration.
	MinPauseTTL = 1 * time.Second
	// MaxPauseTTL bounds a repack-pause lease so a crashed caller never leaves repacks paused indefinitely.
	MaxPauseTTL = 1 * time.Hour
	// DefaultPauseWait is how long Acquire waits for an in-flight repack to finish by default.
	DefaultPauseWait = 5 * time.Second
	// MaxPauseWait caps how long Acquire waits for an in-flight repack.
	MaxPauseWait = 30 * time.Second

	defaultPollInterval = 50 * time.Millisecond
)

var (
	// ErrPauseHeld reports that a repack-pause lease is already active.
	ErrPauseHeld = errors.New("repack pause already held")
	// ErrRepackInProgress reports that a background repack holds the lock and did not finish within the wait window.
	ErrRepackInProgress = errors.New("repack in progress")
	// ErrLeaseNotFound reports that another lease is active and does not match the caller's lease ID.
	ErrLeaseNotFound = errors.New("repack pause lease not found")
)

// PauseLease describes an active advisory lease pausing background repacks.
type PauseLease struct {
	LeaseID    string
	AcquiredAt time.Time
	ExpiresAt  time.Time
	TTL        time.Duration
	Reason     string
}

// PauseStatus reports whether background repacks are currently paused or running.
type PauseStatus struct {
	Paused       bool
	RepackActive bool
	Lease        *PauseLease
}

// PauseManager coordinates short-lived advisory leases that defer background
// repacks (git pack-refs, git repack, git commit-graph) while live bare-repo
// backups read the storage volume. It reuses Repacker.Lock (the shared Postgres
// advisory lock), so holding a pause lease defers repacks across all processes
// sharing the database, and an in-flight repack blocks lease acquisition until
// it finishes or Wait expires.
type PauseManager struct {
	// Lock acquires the shared repack lock (non-blocking). When nil, an
	// in-process mutex lock is used (tests).
	Lock func(ctx context.Context) (unlock func(), ok bool, err error)
	// Log records lease lifecycle events.
	Log *slog.Logger
	// Now, when set, replaces time.Now (tests).
	Now func() time.Time
	// PollInterval is how often Acquire retries Lock while waiting for an
	// in-flight repack. Zero defaults to 50ms.
	PollInterval time.Duration

	mu             sync.Mutex
	active         *activePause
	fallbackLocked bool
}

type activePause struct {
	lease  PauseLease
	unlock func()
	timer  *time.Timer
}

// Acquire obtains an exclusive repack-pause lease for ttl, waiting up to wait
// for any in-flight repack to finish. When ttl elapses without an explicit
// Release, the lease expires automatically and unlocks the repack lock.
func (m *PauseManager) Acquire(ctx context.Context, ttl, wait time.Duration, reason string) (PauseLease, error) {
	if ttl <= 0 {
		ttl = DefaultPauseTTL
	}
	if wait < 0 {
		wait = 0
	}

	// Fast-path check for an already active local lease (and sweep if expired).
	if err := m.checkLocalHeld(); err != nil {
		return PauseLease{}, err
	}

	poll := m.PollInterval
	if poll <= 0 {
		poll = defaultPollInterval
	}
	deadline := time.Now().Add(wait)

	for {
		unlock, ok, err := m.tryLock(ctx)
		if err != nil {
			return PauseLease{}, err
		}
		if ok {
			return m.installLease(unlock, ttl, reason)
		}

		// Lock is held: either by another local pause lease or by an in-flight repack.
		if err := m.checkLocalHeld(); err != nil {
			return PauseLease{}, err
		}

		remaining := time.Until(deadline)
		if wait <= 0 || remaining <= 0 {
			return PauseLease{}, ErrRepackInProgress
		}

		sleep := min(poll, remaining)
		timer := time.NewTimer(sleep)
		select {
		case <-ctx.Done():
			timer.Stop()
			return PauseLease{}, ctx.Err()
		case <-timer.C:
		}
	}
}

func (m *PauseManager) checkLocalHeld() error {
	m.mu.Lock()
	ap := m.active
	if ap == nil {
		m.mu.Unlock()
		return nil
	}
	if !m.now().Before(ap.lease.ExpiresAt) {
		m.active = nil
		m.mu.Unlock()
		ap.timer.Stop()
		ap.unlock()
		return nil
	}
	lease := ap.lease
	m.mu.Unlock()
	return fmt.Errorf("%w (lease %s expires at %s)", ErrPauseHeld, lease.LeaseID, lease.ExpiresAt.UTC().Format(time.RFC3339))
}

func (m *PauseManager) installLease(unlock func(), ttl time.Duration, reason string) (PauseLease, error) {
	leaseID := newLeaseID()
	now := m.now().UTC()
	lease := PauseLease{
		LeaseID:    leaseID,
		AcquiredAt: now,
		ExpiresAt:  now.Add(ttl),
		TTL:        ttl,
		Reason:     reason,
	}

	m.mu.Lock()
	if m.active != nil && m.now().Before(m.active.lease.ExpiresAt) {
		existing := m.active.lease
		m.mu.Unlock()
		unlock()
		return PauseLease{}, fmt.Errorf("%w (lease %s expires at %s)", ErrPauseHeld, existing.LeaseID, existing.ExpiresAt.UTC().Format(time.RFC3339))
	}
	var stale *activePause
	if m.active != nil {
		stale = m.active
	}
	timer := time.AfterFunc(ttl, func() { m.expire(leaseID) })
	m.active = &activePause{lease: lease, unlock: unlock, timer: timer}
	m.mu.Unlock()

	if stale != nil {
		stale.timer.Stop()
		stale.unlock()
	}

	m.log().Info("repack pause acquired", "lease", leaseID, "ttl", ttl.String(), "expiresAt", lease.ExpiresAt.Format(time.RFC3339), "reason", reason)
	return lease, nil
}

// Release ends the active repack-pause lease matching leaseID. If no lease is
// active (already released or expired), Release returns (false, nil). If a
// different lease is currently active, Release returns (false, ErrLeaseNotFound).
func (m *PauseManager) Release(leaseID string) (bool, error) {
	m.mu.Lock()
	ap := m.active
	if ap == nil {
		m.mu.Unlock()
		return false, nil
	}
	if !m.now().Before(ap.lease.ExpiresAt) {
		m.active = nil
		m.mu.Unlock()
		ap.timer.Stop()
		ap.unlock()
		return false, nil
	}
	if ap.lease.LeaseID != leaseID {
		m.mu.Unlock()
		return false, ErrLeaseNotFound
	}
	m.active = nil
	m.mu.Unlock()

	ap.timer.Stop()
	ap.unlock()
	m.log().Info("repack pause released", "lease", leaseID, "reason", ap.lease.Reason)
	return true, nil
}

// Status reports whether a repack-pause lease is held or a background repack
// currently holds the shared repack lock.
func (m *PauseManager) Status(ctx context.Context) (PauseStatus, error) {
	m.mu.Lock()
	ap := m.active
	if ap != nil {
		if !m.now().Before(ap.lease.ExpiresAt) {
			m.active = nil
			m.mu.Unlock()
			ap.timer.Stop()
			ap.unlock()
		} else {
			lease := ap.lease
			m.mu.Unlock()
			return PauseStatus{Paused: true, RepackActive: false, Lease: &lease}, nil
		}
	} else {
		m.mu.Unlock()
	}

	unlock, ok, err := m.tryLock(ctx)
	if err != nil {
		return PauseStatus{}, err
	}
	if ok {
		unlock()
		return PauseStatus{Paused: false, RepackActive: false}, nil
	}

	// Re-check local state in case a pause lease was acquired concurrently.
	m.mu.Lock()
	if m.active != nil && m.now().Before(m.active.lease.ExpiresAt) {
		lease := m.active.lease
		m.mu.Unlock()
		return PauseStatus{Paused: true, RepackActive: false, Lease: &lease}, nil
	}
	m.mu.Unlock()
	return PauseStatus{Paused: false, RepackActive: true}, nil
}

// Close releases any active pause lease on service shutdown.
func (m *PauseManager) Close() {
	m.mu.Lock()
	ap := m.active
	m.active = nil
	m.mu.Unlock()
	if ap != nil {
		ap.timer.Stop()
		ap.unlock()
	}
}

func (m *PauseManager) expire(leaseID string) {
	m.mu.Lock()
	if m.active == nil || m.active.lease.LeaseID != leaseID {
		m.mu.Unlock()
		return
	}
	ap := m.active
	m.active = nil
	m.mu.Unlock()

	ap.unlock()
	m.log().Warn("repack pause expired automatically", "lease", leaseID, "reason", ap.lease.Reason)
}

func (m *PauseManager) tryLock(ctx context.Context) (func(), bool, error) {
	if m.Lock != nil {
		return m.Lock(ctx)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fallbackLocked {
		return nil, false, nil
	}
	m.fallbackLocked = true
	return func() {
		m.mu.Lock()
		m.fallbackLocked = false
		m.mu.Unlock()
	}, true, nil
}

func (m *PauseManager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *PauseManager) log() *slog.Logger {
	if m.Log != nil {
		return m.Log
	}
	return slog.Default()
}

func newLeaseID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
