// Package account orchestrates user account lifecycle operations that span more
// than one storage call: deactivate, restore, and purge. The web handlers, the
// CLI, and the background sweep all go through here so the guardrails and the
// pre-purge CANCEL step live in exactly one place.
package account

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/furryfoxcorp/calshare/internal/scheduling"
	"github.com/furryfoxcorp/calshare/internal/storage"
)

// GracePeriod is how long a self-service deactivation waits before the sweep
// hard-purges the account. An admin can restore within this window.
const GracePeriod = 30 * 24 * time.Hour

var (
	// ErrLastAdmin blocks removing the only remaining administrator.
	ErrLastAdmin = errors.New("account: cannot remove the last admin")
	// ErrSelfPurge blocks an admin from purging their own account.
	ErrSelfPurge = errors.New("account: an admin cannot purge their own account")
)

// Drainer sends queued outbound iMIP messages. *imip.Sender satisfies this;
// the interface lives here so this package does not need to import imip.
type Drainer interface {
	Drain(ctx context.Context) (int, error)
}

// Service performs account lifecycle operations.
type Service struct {
	db      *storage.DB
	sched   *scheduling.Scheduler // may be nil when scheduling is disabled
	log     *slog.Logger          // may be nil
	drainer Drainer               // may be nil
}

// New builds a Service. sched and log may be nil.
func New(db *storage.DB, sched *scheduling.Scheduler, log *slog.Logger) *Service {
	return &Service{db: db, sched: sched, log: log}
}

// SetDrainer wires in the outbound iMIP sender so Purge can synchronously
// drain queued CANCELs before the target row (and its queue rows) are
// deleted. Leaving it unset is safe: Purge simply skips the drain step.
func (s *Service) SetDrainer(d Drainer) {
	s.drainer = d
}

// Deactivate blocks a user's access reversibly. selfService arms the auto-purge
// timer (GracePeriod from now); an admin-initiated deactivate leaves it unset.
func (s *Service) Deactivate(ctx context.Context, target *storage.User, selfService bool) error {
	if last, err := s.db.IsLastAdmin(ctx, target.ID); err != nil {
		return err
	} else if last {
		return ErrLastAdmin
	}
	var purgeAfter *time.Time
	if selfService {
		t := time.Now().UTC().Add(GracePeriod)
		purgeAfter = &t
	}
	return s.db.DeactivateUser(ctx, target.ID, purgeAfter)
}

// Restore reverses a deactivation.
func (s *Service) Restore(ctx context.Context, target *storage.User) error {
	return s.db.RestoreUser(ctx, target.ID)
}

// Purge irreversibly deletes a user. actor is the user performing the purge (nil
// for the system sweep). It refuses to remove the last admin or to let an admin
// purge themselves, sends best-effort CANCELs for the target's organized events,
// drains them out synchronously so they leave before the queue rows are
// cascade-deleted, then deletes the row.
func (s *Service) Purge(ctx context.Context, target, actor *storage.User) error {
	if last, err := s.db.IsLastAdmin(ctx, target.ID); err != nil {
		return err
	} else if last {
		return ErrLastAdmin
	}
	if actor != nil && actor.ID == target.ID {
		return ErrSelfPurge
	}
	s.cancelOrganizedEvents(ctx, target)
	s.drainOutbound(ctx)
	return s.db.PurgeUser(ctx, target.ID)
}

// maxDrainRounds bounds the pre-purge drain so a large backlog cannot spin
// forever. Each Drain call flushes a batch; a target organizing many events can
// enqueue more CANCELs than one batch sends, so we loop until nothing more is
// due (or the cap is hit), otherwise the overflow would be cascade-deleted
// unsent when the user row goes.
const maxDrainRounds = 100

// drainOutbound best-effort flushes the outbound queue so freshly enqueued
// CANCELs leave before the purge cascade-deletes them. It is a no-op when no
// drainer is wired (CLI and tests). Errors are logged, never fatal.
func (s *Service) drainOutbound(ctx context.Context) {
	if s.drainer == nil {
		return
	}
	for i := 0; i < maxDrainRounds; i++ {
		n, err := s.drainer.Drain(ctx)
		if err != nil {
			s.warn("drain cancels before purge", err)
			return
		}
		if n == 0 {
			return
		}
	}
}

// cancelOrganizedEvents enqueues CANCEL for every scheduled event the target
// organizes so attendees are notified before the events are deleted. Best
// effort: failures are logged, not fatal, and depend on SMTP being configured.
func (s *Service) cancelOrganizedEvents(ctx context.Context, target *storage.User) {
	if s.sched == nil {
		return
	}
	cals, err := s.db.CalendarsForUser(ctx, target.ID)
	if err != nil {
		s.warn("list calendars for purge cancel", err)
		return
	}
	for i := range cals {
		objs, err := s.db.ListObjects(ctx, cals[i].ID)
		if err != nil {
			s.warn("list objects for purge cancel", err)
			continue
		}
		for j := range objs {
			if !objs[j].HasScheduling {
				continue
			}
			if err := s.sched.OnDelete(ctx, &objs[j], target); err != nil {
				s.warn("enqueue cancel for purge", err)
			}
		}
	}
}

// SweepDuePurges hard-purges every account whose grace timer has elapsed. It is
// the system actor, so the self-purge guard does not apply, but the last-admin
// guard still does (a stuck last admin is logged and skipped). Returns the count
// purged.
func (s *Service) SweepDuePurges(ctx context.Context, now time.Time) (int, error) {
	due, err := s.db.UsersDueForPurge(ctx, now)
	if err != nil {
		return 0, err
	}
	purged := 0
	for i := range due {
		u := due[i]
		if err := s.Purge(ctx, &u, nil); err != nil {
			s.warn("sweep purge", err)
			continue
		}
		purged++
	}
	return purged, nil
}

func (s *Service) warn(msg string, err error) {
	if s.log != nil {
		s.log.Warn(msg, "err", err)
	}
}
