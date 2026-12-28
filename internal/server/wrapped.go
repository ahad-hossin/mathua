package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chuma-beep/mathua/internal/admin"
	"github.com/chuma-beep/mathua/internal/leaderboard"
	"github.com/chuma-beep/mathua/internal/mailer"
	"github.com/chuma-beep/mathua/internal/notifications"
	"github.com/chuma-beep/mathua/internal/storage"
	"github.com/chuma-beep/mathua/internal/wrapped"
)

const defaultWrappedYear = 2026

func (s *Server) wrappedStore() (storage.WrappedStore, bool) {
	ws, ok := s.repo.(storage.WrappedStore)
	return ws, ok
}

// wrappedNavConfig returns the newest published campaign featured in the main
// sidebar (or 0 when off-season) plus all published campaign years descending
// for the permanent /profile Wrapped Archive shelf.
func (s *Server) wrappedNavConfig() (int, []int) {
	featuredYear := 0
	publishedYears := make([]int, 0)
	ws, ok := s.wrappedStore()
	if !ok {
		return featuredYear, publishedYears
	}
	camps, err := ws.ListWrappedCampaigns()
	if err != nil {
		return featuredYear, publishedYears
	}
	for _, c := range camps {
		if c.Status != wrapped.CampaignStatusPublished {
			continue
		}
		publishedYears = append(publishedYears, c.Year)
		if c.FeaturedInNav && featuredYear == 0 {
			featuredYear = c.Year
		}
	}
	return featuredYear, publishedYears
}

func (s *Server) leaderboardHistoryStore() (storage.LeaderboardHistoryStore, bool) {
	ls, ok := s.repo.(storage.LeaderboardHistoryStore)
	return ls, ok
}

func parseWrappedYear(raw string) (int, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultWrappedYear, nil
	}
	y, err := strconv.Atoi(raw)
	if err != nil || y < 2024 || y > 2100 {
		return 0, errors.New("year must be between 2024 and 2100")
	}
	return y, nil
}

// loadOrMaterializeWrapped resolves a learner's Wrapped snapshot for a campaign.
// Frozen snapshots at the current calculation_version are returned as-is;
// stale or missing snapshots are materialized once and saved idempotently.
func (s *Server) loadOrMaterializeWrapped(
	ws storage.WrappedStore,
	camp *storage.WrappedCampaign,
	studentID string,
	forceRecompute bool,
) (*storage.WrappedSnapshot, wrapped.Payload, error) {
	return s.loadOrMaterializeWrappedMode(ws, camp, studentID, forceRecompute, false)
}

// loadOrMaterializeWrappedMode is the shared compute-and-save path. With
// eligibleOnly set, an ineligible learner is computed but not persisted so
// bulk materialization only stores full and light recaps.
func (s *Server) loadOrMaterializeWrappedMode(
	ws storage.WrappedStore,
	camp *storage.WrappedCampaign,
	studentID string,
	forceRecompute bool,
	eligibleOnly bool,
) (*storage.WrappedSnapshot, wrapped.Payload, error) {
	if !forceRecompute {
		existing, err := ws.GetWrappedSnapshot(camp.Year, studentID)
		if err != nil {
			return nil, wrapped.Payload{}, err
		}
		// If a guest viewed Wrapped and subsequently adopted their account via
		// AdoptGuestAsUser, refresh once so is_guest flips to false and cohort
		// rank/share links unlock cleanly without duplicating events.
		adoptedUpgrade := existing != nil && existing.IsGuest && s.registeredAccount(studentID)
		if existing != nil && existing.CalculationVersion >= camp.CalculationVersion && !adoptedUpgrade {
			payload, err := wrapped.ParsePayload(existing.PayloadJSON)
			if err == nil {
				return existing, payload, nil
			}
		}
	}

	raw, err := ws.LoadWrappedRawActivity(studentID, camp.WindowStart, camp.WindowEnd)
	if err != nil {
		return nil, wrapped.Payload{}, err
	}
	if raw == nil {
		return nil, wrapped.Payload{}, sql.ErrNoRows
	}

	cohort, _ := wrapped.ParseCohortStats(camp.CohortStatsJSON)
	payload, elig, annualXP, annualRank := wrapped.ComputeLearnerPayload(
		camp.Year, camp.WindowStart, camp.WindowEnd,
		raw, s.eng.GetDAG(), cohort, time.Now().UTC(),
	)
	payload.CalculationVersion = camp.CalculationVersion
	if eligibleOnly && elig == wrapped.EligibilityIneligible {
		return nil, payload, nil
	}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, wrapped.Payload{}, err
	}

	cohortSize := 0
	if cohort != nil && raw.IsRegistered && raw.Role == storage.RoleStudent && !payload.Competitive.HiddenByPrivacy {
		cohortSize = cohort.RankedLearners
	}

	saved, err := ws.SaveWrappedSnapshot(storage.WrappedSnapshot{
		Year:                  camp.Year,
		StudentID:             studentID,
		CalculationVersion:    camp.CalculationVersion,
		Eligibility:           elig,
		IsGuest:               !raw.IsRegistered,
		AnnualXP:              annualXP,
		AnnualRank:            annualRank,
		CohortSize:            cohortSize,
		PayloadJSON:           string(payloadBytes),
		ShareApprovedSections: wrapped.SanitizeApprovedSections(nil, payload.Identity.LeaderboardPrivacy),
		ComputedAt:            time.Now().UTC(),
	})
	if err != nil {
		return nil, wrapped.Payload{}, err
	}
	return saved, payload, nil
}

const defaultWrappedMaterializeWait = 8 * time.Second

type wrappedMaterializationResult struct {
	Year               int    `json:"year,omitempty"`
	CalculationVersion int    `json:"calculation_version,omitempty"`
	Running            bool   `json:"running,omitempty"`
	InProgress         bool   `json:"in_progress,omitempty"`
	Candidates         int    `json:"candidates"`
	Processed          int    `json:"processed,omitempty"`
	Materialized       int    `json:"materialized"`
	SkippedCurrent     int    `json:"skipped_current"`
	SkippedIneligible  int    `json:"skipped_ineligible"`
	Failed             int    `json:"failed"`
	StartedAt          string `json:"started_at,omitempty"`
	FinishedAt         string `json:"finished_at,omitempty"`
}

type wrappedMaterializationRun struct {
	mu                sync.Mutex
	year              int
	version           int
	running           bool
	candidates        int
	processed         int
	materialized      int
	skippedCurrent    int
	skippedIneligible int
	failed            int
	startedAt         time.Time
	finishedAt        time.Time
	cancel            context.CancelFunc
	done              chan struct{}
}

func (r *wrappedMaterializationRun) snapshot() wrappedMaterializationResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	res := wrappedMaterializationResult{
		Year:               r.year,
		CalculationVersion: r.version,
		Running:            r.running,
		InProgress:         r.running,
		Candidates:         r.candidates,
		Processed:          r.processed,
		Materialized:       r.materialized,
		SkippedCurrent:     r.skippedCurrent,
		SkippedIneligible:  r.skippedIneligible,
		Failed:             r.failed,
	}
	if !r.startedAt.IsZero() {
		res.StartedAt = r.startedAt.UTC().Format(time.RFC3339)
	}
	if !r.finishedAt.IsZero() {
		res.FinishedAt = r.finishedAt.UTC().Format(time.RFC3339)
	}
	return res
}

func (s *Server) wrappedMaterializationWait() time.Duration {
	if s.wrappedMatSyncWait > 0 {
		return s.wrappedMatSyncWait
	}
	return defaultWrappedMaterializeWait
}

func (s *Server) wrappedMaterializationWorkers() int {
	if _, isPG := s.repo.(*storage.PostgresStore); isPG {
		return 8
	}
	// Keep SQLite single-writer to avoid SQLITE_BUSY under concurrent upserts.
	return 1
}

func (s *Server) wrappedMaterializationSnapshot(year int) *wrappedMaterializationResult {
	s.wrappedMatMu.Lock()
	run := s.wrappedMatRuns[year]
	s.wrappedMatMu.Unlock()
	if run == nil {
		return nil
	}
	snap := run.snapshot()
	return &snap
}

// startWrappedMaterialization ensures a deduplicated background sweep is
// running for the campaign's current calculation version, waits up to
// waitBudget for it to finish and returns the current progress snapshot.
// Small cohorts finish synchronously inside the budget; large cohorts return
// cleanly before proxy or browser timeouts while workers finish in the
// background.
func (s *Server) startWrappedMaterialization(
	ws storage.WrappedStore,
	camp *storage.WrappedCampaign,
	waitBudget time.Duration,
) wrappedMaterializationResult {
	if camp == nil || camp.FrozenAt.IsZero() {
		return wrappedMaterializationResult{}
	}
	campCopy := *camp

	var run *wrappedMaterializationRun

	s.wrappedMatMu.Lock()
	if s.wrappedMatRuns == nil {
		s.wrappedMatRuns = make(map[int]*wrappedMaterializationRun)
	}
	existing := s.wrappedMatRuns[campCopy.Year]
	if existing != nil {
		existing.mu.Lock()
		sameRunning := existing.running && existing.version == campCopy.CalculationVersion
		olderRunning := existing.running && existing.version < campCopy.CalculationVersion
		cancelOlder := existing.cancel
		existing.mu.Unlock()
		if sameRunning {
			run = existing
		} else if olderRunning && cancelOlder != nil {
			cancelOlder()
		}
	}
	if run == nil {
		ctx, cancel := context.WithCancel(context.Background())
		run = &wrappedMaterializationRun{
			year:      campCopy.Year,
			version:   campCopy.CalculationVersion,
			running:   true,
			startedAt: time.Now().UTC(),
			cancel:    cancel,
			done:      make(chan struct{}),
		}
		s.wrappedMatRuns[campCopy.Year] = run
		go s.runWrappedMaterialization(ctx, ws, &campCopy, run)
	}
	s.wrappedMatMu.Unlock()

	if waitBudget > 0 {
		timer := time.NewTimer(waitBudget)
		defer timer.Stop()
		select {
		case <-run.done:
		case <-timer.C:
		}
	}
	return run.snapshot()
}

// runWrappedMaterialization creates or refreshes frozen Wrapped snapshots for
// every learner with verified activity in the frozen window. It is idempotent:
// snapshots already at the campaign calculation version are skipped in one
// lightweight metadata query, while a refreeze version bump recomputes them in
// place and preserves share settings. Empty accounts are skipped rather than
// stored as ineligible.
func (s *Server) runWrappedMaterialization(
	ctx context.Context,
	ws storage.WrappedStore,
	camp *storage.WrappedCampaign,
	run *wrappedMaterializationRun,
) {
	defer func() {
		run.mu.Lock()
		run.running = false
		run.finishedAt = time.Now().UTC()
		snap := wrappedMaterializationResult{
			Year:               run.year,
			CalculationVersion: run.version,
			Candidates:         run.candidates,
			Processed:          run.processed,
			Materialized:       run.materialized,
			SkippedCurrent:     run.skippedCurrent,
			SkippedIneligible:  run.skippedIneligible,
			Failed:             run.failed,
		}
		run.mu.Unlock()
		log.Printf(
			"wrapped: materialize %d v%d finished: candidates=%d processed=%d materialized=%d skipped_current=%d skipped_ineligible=%d failed=%d",
			snap.Year, snap.CalculationVersion, snap.Candidates, snap.Processed,
			snap.Materialized, snap.SkippedCurrent, snap.SkippedIneligible, snap.Failed,
		)
		close(run.done)
	}()

	ids, err := ws.ListWrappedActivityStudentIDs(camp.WindowStart, camp.WindowEnd)
	if err != nil {
		log.Printf("wrapped: list activity learners for %d: %v", camp.Year, err)
		run.mu.Lock()
		run.failed = 1
		run.mu.Unlock()
		return
	}
	existingMeta, err := ws.ListWrappedSnapshotMeta(camp.Year)
	if err != nil {
		log.Printf("wrapped: list snapshot meta for %d: %v", camp.Year, err)
		existingMeta = nil
	}

	run.mu.Lock()
	run.candidates = len(ids)
	run.mu.Unlock()

	// Partition pending learners so registered accounts materialize before
	// anonymous guests without issuing per-learner registration lookups.
	pendingRegistered := make([]string, 0, len(ids))
	pendingGuests := make([]string, 0)
	skippedCurrent := 0
	for _, studentID := range ids {
		if ctx.Err() != nil {
			return
		}
		meta, hasMeta := existingMeta[studentID]
		if hasMeta && meta.CalculationVersion >= camp.CalculationVersion {
			if !(meta.IsGuest && meta.IsRegistered) {
				skippedCurrent++
				continue
			}
		}
		isGuestCandidate := strings.HasPrefix(studentID, "guest_") && (!hasMeta || !meta.IsRegistered)
		if isGuestCandidate {
			pendingGuests = append(pendingGuests, studentID)
		} else {
			pendingRegistered = append(pendingRegistered, studentID)
		}
	}
	pending := append(pendingRegistered, pendingGuests...)
	if skippedCurrent > 0 {
		run.mu.Lock()
		run.skippedCurrent += skippedCurrent
		run.processed += skippedCurrent
		run.mu.Unlock()
	}
	if len(pending) == 0 {
		return
	}

	workers := s.wrappedMaterializationWorkers()
	if workers > len(pending) {
		workers = len(pending)
	}
	jobs := make(chan string, workers*2)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for studentID := range jobs {
				if ctx.Err() != nil {
					return
				}
				// Force recompute skips a redundant GetWrappedSnapshot read;
				// SaveWrappedSnapshot preserves existing share settings.
				snap, payload, err := s.loadOrMaterializeWrappedMode(ws, camp, studentID, true, true)
				run.mu.Lock()
				run.processed++
				if err != nil {
					log.Printf("wrapped: bulk materialize (%d, %s): %v", camp.Year, studentID, err)
					run.failed++
				} else if snap == nil {
					if payload.Eligibility == wrapped.EligibilityIneligible {
						run.skippedIneligible++
					} else {
						run.failed++
					}
				} else {
					run.materialized++
				}
				run.mu.Unlock()
			}
		}()
	}

enqueueLoop:
	for _, studentID := range pending {
		select {
		case <-ctx.Done():
			break enqueueLoop
		case jobs <- studentID:
		}
	}
	close(jobs)
	wg.Wait()
}

type wrappedNotificationResult struct {
	Year                int    `json:"year,omitempty"`
	Running             bool   `json:"running,omitempty"`
	InProgress          bool   `json:"in_progress,omitempty"`
	Candidates          int    `json:"candidates"`
	Processed           int    `json:"processed,omitempty"`
	Notified            int    `json:"notified"`
	InAppSent           int    `json:"in_app_sent"`
	EmailQueued         int    `json:"email_queued"`
	PushQueued          int    `json:"push_queued"`
	SkippedAlreadySent  int    `json:"skipped_already_sent"`
	Failed              int    `json:"failed"`
	AnnouncementCreated bool   `json:"announcement_created"`
	AnnouncementExists  bool   `json:"announcement_exists"`
	StartedAt           string `json:"started_at,omitempty"`
	FinishedAt          string `json:"finished_at,omitempty"`
}

type wrappedNotificationRun struct {
	mu                  sync.Mutex
	year                int
	running             bool
	candidates          int
	processed           int
	notified            int
	inAppSent           int
	emailQueued         int
	pushQueued          int
	skippedAlreadySent  int
	failed              int
	announcementCreated bool
	announcementExists  bool
	startedAt           time.Time
	finishedAt          time.Time
	done                chan struct{}
}

func (r *wrappedNotificationRun) snapshot() wrappedNotificationResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	res := wrappedNotificationResult{
		Year:                r.year,
		Running:             r.running,
		InProgress:          r.running,
		Candidates:          r.candidates,
		Processed:           r.processed,
		Notified:            r.notified,
		InAppSent:           r.inAppSent,
		EmailQueued:         r.emailQueued,
		PushQueued:          r.pushQueued,
		SkippedAlreadySent:  r.skippedAlreadySent,
		Failed:              r.failed,
		AnnouncementCreated: r.announcementCreated,
		AnnouncementExists:  r.announcementExists,
	}
	if !r.startedAt.IsZero() {
		res.StartedAt = r.startedAt.UTC().Format(time.RFC3339)
	}
	if !r.finishedAt.IsZero() {
		res.FinishedAt = r.finishedAt.UTC().Format(time.RFC3339)
	}
	return res
}

func (s *Server) wrappedNotificationSnapshot(year int) *wrappedNotificationResult {
	s.wrappedNotifMu.Lock()
	run := s.wrappedNotifRuns[year]
	s.wrappedNotifMu.Unlock()
	if run == nil {
		return nil
	}
	snap := run.snapshot()
	return &snap
}

// startWrappedNotificationBroadcast idempotently broadcasts a published
// Wrapped campaign across all supported channels: site-wide announcement,
// in-app /notifications item (and toast), queued email and browser web push.
// Every learner is deduplicated on (student_id, "wrapped:<year>").
func (s *Server) startWrappedNotificationBroadcast(
	ws storage.WrappedStore,
	camp *storage.WrappedCampaign,
	actorID string,
	waitBudget time.Duration,
) wrappedNotificationResult {
	if camp == nil || camp.Status != wrapped.CampaignStatusPublished || camp.FrozenAt.IsZero() {
		return wrappedNotificationResult{}
	}
	campCopy := *camp

	var run *wrappedNotificationRun
	s.wrappedNotifMu.Lock()
	if s.wrappedNotifRuns == nil {
		s.wrappedNotifRuns = make(map[int]*wrappedNotificationRun)
	}
	if existing := s.wrappedNotifRuns[campCopy.Year]; existing != nil {
		existing.mu.Lock()
		running := existing.running
		existing.mu.Unlock()
		if running {
			run = existing
		}
	}
	if run == nil {
		run = &wrappedNotificationRun{
			year:      campCopy.Year,
			running:   true,
			startedAt: time.Now().UTC(),
			done:      make(chan struct{}),
		}
		s.wrappedNotifRuns[campCopy.Year] = run
		go s.runWrappedNotificationBroadcast(ws, &campCopy, actorID, run)
	}
	s.wrappedNotifMu.Unlock()

	if waitBudget > 0 {
		timer := time.NewTimer(waitBudget)
		defer timer.Stop()
		select {
		case <-run.done:
		case <-timer.C:
		}
	}
	return run.snapshot()
}

func (s *Server) ensureWrappedAnnouncement(year int, actorID string, now time.Time) (created, exists bool) {
	aStore, ok := s.repo.(storage.AnnouncementStore)
	if !ok {
		return false, false
	}
	title, _ := notifications.WrappedReadyText(year)
	items, err := aStore.ListAnnouncements()
	if err != nil {
		log.Printf("wrapped: list announcements for %d: %v", year, err)
		return false, false
	}
	for _, item := range items {
		if item.Published && strings.EqualFold(strings.TrimSpace(item.Title), title) {
			return false, true
		}
	}
	body := fmt.Sprintf(
		"Your %d Mathua Wrapped is live. Open /wrapped?year=%d to walk through your learning story, 3D skyline, consistency map and shareable cards.",
		year, year,
	)
	item, err := aStore.CreateAnnouncement(storage.Announcement{
		Title:     title,
		Body:      body,
		Published: true,
		CreatedAt: now,
		CreatedBy: actorID,
	})
	if err != nil {
		log.Printf("wrapped: create announcement for %d: %v", year, err)
		return false, false
	}
	afterJSON, _ := json.Marshal(map[string]any{
		"title": item.Title, "body": item.Body, "published": item.Published, "source": "wrapped.notify",
	})
	_, _ = s.repo.RecordAdminAudit(storage.AdminAuditRecord{
		ActorID: actorID, Action: storage.ActionAnnouncementCreate,
		EntityType: "announcement", EntityID: item.ID,
		AfterJSON: string(afterJSON), CreatedAt: now.Format(time.RFC3339),
	})
	return true, true
}

func (s *Server) runWrappedNotificationBroadcast(
	ws storage.WrappedStore,
	camp *storage.WrappedCampaign,
	actorID string,
	run *wrappedNotificationRun,
) {
	defer func() {
		run.mu.Lock()
		run.running = false
		run.finishedAt = time.Now().UTC()
		snap := wrappedNotificationResult{
			Year:                run.year,
			Candidates:          run.candidates,
			Processed:           run.processed,
			Notified:            run.notified,
			InAppSent:           run.inAppSent,
			EmailQueued:         run.emailQueued,
			PushQueued:          run.pushQueued,
			SkippedAlreadySent:  run.skippedAlreadySent,
			Failed:              run.failed,
			AnnouncementCreated: run.announcementCreated,
			AnnouncementExists:  run.announcementExists,
		}
		run.mu.Unlock()
		log.Printf(
			"wrapped: notify %d finished: candidates=%d notified=%d in_app=%d email_queued=%d push_queued=%d skipped=%d failed=%d announcement_created=%t",
			snap.Year, snap.Candidates, snap.Notified, snap.InAppSent, snap.EmailQueued,
			snap.PushQueued, snap.SkippedAlreadySent, snap.Failed, snap.AnnouncementCreated,
		)
		close(run.done)
	}()

	now := time.Now().UTC()
	createdAnn, existsAnn := s.ensureWrappedAnnouncement(camp.Year, actorID, now)
	run.mu.Lock()
	run.announcementCreated = createdAnn
	run.announcementExists = existsAnn
	run.mu.Unlock()

	nStore, ok := s.repo.(storage.NotificationStore)
	if !ok {
		return
	}
	recipients, err := ws.ListWrappedRegisteredRecipients(camp.WindowStart, camp.WindowEnd)
	if err != nil {
		log.Printf("wrapped: list notify recipients for %d: %v", camp.Year, err)
		run.mu.Lock()
		run.failed = 1
		run.mu.Unlock()
		return
	}
	run.mu.Lock()
	run.candidates = len(recipients)
	run.mu.Unlock()
	if len(recipients) == 0 {
		return
	}

	title, body := notifications.WrappedReadyText(camp.Year)
	dedupeKey := fmt.Sprintf("wrapped:%d", camp.Year)
	href := fmt.Sprintf("/wrapped?year=%d", camp.Year)
	emailAvailable := mailer.Configured()

	workers := s.wrappedMaterializationWorkers()
	if workers > len(recipients) {
		workers = len(recipients)
	}
	jobs := make(chan storage.WrappedNotifyRecipient, workers*2)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for rec := range jobs {
				notifID := randomNotificationID()
				created, err := nStore.CreateNotification(&storage.Notification{
					ID:        notifID,
					StudentID: rec.StudentID,
					Kind:      notifications.WrappedKind,
					DedupeKey: dedupeKey,
					Title:     title,
					Body:      body,
					Href:      href,
					CreatedAt: now,
				})
				if err != nil {
					log.Printf("wrapped: notify create (%d, %s): %v", camp.Year, rec.StudentID, err)
					run.mu.Lock()
					run.processed++
					run.failed++
					run.mu.Unlock()
					continue
				}
				if !created {
					run.mu.Lock()
					run.processed++
					run.skippedAlreadySent++
					run.mu.Unlock()
					continue
				}

				prefs, prefsErr := nStore.EnsureNotificationPreferences(rec.StudentID, now)
				if prefsErr != nil {
					log.Printf("wrapped: notify prefs (%d, %s): %v", camp.Year, rec.StudentID, prefsErr)
				}

				inAppSent := 0
				if prefs == nil || prefs.InAppEnabled {
					if _, derr := nStore.CreateNotificationDelivery(&storage.NotificationDelivery{
						NotificationID: notifID,
						Channel:        storage.NotificationChannelInApp,
						Status:         storage.NotificationDeliverySent,
						SentAt:         now,
						ProviderID:     "app",
					}); derr != nil {
						log.Printf("wrapped: notify in-app delivery (%d, %s): %v", camp.Year, rec.StudentID, derr)
					} else {
						inAppSent = 1
					}
				}

				paused := prefs != nil && prefs.PausedUntil != nil && prefs.PausedUntil.After(now)
				emailQueued := 0
				if !paused && emailAvailable && prefs != nil && prefs.EmailEnabled && rec.HasVerifiedEmail {
					if _, derr := nStore.CreateNotificationDelivery(&storage.NotificationDelivery{
						NotificationID: notifID,
						Channel:        storage.NotificationChannelEmail,
						Status:         storage.NotificationDeliveryPending,
						NextAttemptAt:  now,
					}); derr != nil {
						log.Printf("wrapped: notify email delivery (%d, %s): %v", camp.Year, rec.StudentID, derr)
					} else {
						emailQueued = 1
					}
				}

				pushQueued := 0
				if !paused && prefs != nil && prefs.PushEnabled {
					if _, derr := nStore.CreateNotificationDelivery(&storage.NotificationDelivery{
						NotificationID: notifID,
						Channel:        storage.NotificationChannelPush,
						Status:         storage.NotificationDeliveryPending,
						NextAttemptAt:  now,
					}); derr != nil {
						log.Printf("wrapped: notify push delivery (%d, %s): %v", camp.Year, rec.StudentID, derr)
					} else {
						pushQueued = 1
					}
				}

				run.mu.Lock()
				run.processed++
				run.notified++
				run.inAppSent += inAppSent
				run.emailQueued += emailQueued
				run.pushQueued += pushQueued
				run.mu.Unlock()
			}
		}()
	}

	for _, rec := range recipients {
		jobs <- rec
	}
	close(jobs)
	wg.Wait()
}

// GET /api/wrapped?year=2026
// Serves the authenticated learner's (or unclaimed guest's) Wrapped recap.
// Non-staff callers can view only published campaigns; staff can preview draft campaigns.
func (s *Server) handleWrappedGet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ws, ok := s.wrappedStore()
	if !ok {
		writeError(w, "wrapped store unavailable", http.StatusServiceUnavailable)
		return
	}
	studentID, _ := r.Context().Value(authStudentKey{}).(string)
	if studentID == "" {
		writeError(w, "authentication required", http.StatusUnauthorized)
		return
	}
	year, err := parseWrappedYear(r.URL.Query().Get("year"))
	if err != nil {
		writeError(w, err.Error(), http.StatusBadRequest)
		return
	}

	camp, err := ws.GetWrappedCampaign(year)
	if err != nil {
		writeError(w, "failed to load wrapped campaign", http.StatusInternalServerError)
		return
	}

	isStaff := false
	if role, rerr := s.repo.GetStudentRole(studentID); rerr == nil && admin.Permitted(role, admin.Access) {
		isStaff = true
	}

	if camp == nil || (camp.Status != wrapped.CampaignStatusPublished && !isStaff) {
		writeJSON(w, map[string]any{
			"available": false,
			"year":      year,
			"status":    campaignStatusOrPending(camp),
		})
		return
	}

	snap, payload, err := s.loadOrMaterializeWrapped(ws, camp, studentID, false)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, "learner not found", http.StatusNotFound)
		return
	}
	if err != nil {
		log.Printf("wrapped: materialize (%d, %s): %v", year, studentID, err)
		writeError(w, "failed to compute wrapped recap", http.StatusInternalServerError)
		return
	}

	var video *storage.WrappedVideo
	if got, verr := ws.GetWrappedVideo(year, studentID, wrapped.FilmVersion); verr != nil {
		log.Printf("wrapped: load video year=%d student=%s: %v", year, studentID, verr)
	} else {
		video = got
	}
	writeJSON(w, map[string]any{
		"available": true,
		"year":      year,
		"campaign": map[string]any{
			"year":                camp.Year,
			"status":              camp.Status,
			"calculation_version": camp.CalculationVersion,
			"window_start":        camp.WindowStart.UTC().Format(time.RFC3339),
			"window_end":          camp.WindowEnd.UTC().Format(time.RFC3339),
			"frozen_at":           formatOptionalTime(camp.FrozenAt),
			"published_at":        formatOptionalTime(camp.PublishedAt),
			"featured_in_nav":     camp.FeaturedInNav,
		},
		"wrapped": payload,
		"video":   wrappedVideoState(year, video, s.wrappedArtifacts != nil),
		"share": map[string]any{
			"enabled":           snap.ShareEnabled,
			"token":             snap.ShareToken,
			"approved_sections": snap.ShareApprovedSections,
			"can_share_link":    !payload.IsGuest && payload.Eligibility != wrapped.EligibilityIneligible,
		},
	})
}

// POST /api/wrapped/share
// Enables, disables, rotates or updates approved sections for the caller's
// public Wrapped share token. Unclaimed guests cannot publish public share URLs
// (they can still export local PNG cards or sign up via password to preserve progress).
func (s *Server) handleWrappedShare(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ws, ok := s.wrappedStore()
	if !ok {
		writeError(w, "wrapped store unavailable", http.StatusServiceUnavailable)
		return
	}
	studentID, _ := r.Context().Value(authStudentKey{}).(string)
	if studentID == "" {
		writeError(w, "authentication required", http.StatusUnauthorized)
		return
	}
	if !s.registeredAccount(studentID) {
		writeError(w, "create an account to publish a shareable link", http.StatusForbidden)
		return
	}

	var req struct {
		Year             int      `json:"year"`
		Enabled          bool     `json:"enabled"`
		Rotate           bool     `json:"rotate"`
		ApprovedSections []string `json:"approved_sections"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, "invalid request", http.StatusBadRequest)
		return
	}
	year := req.Year
	if year == 0 {
		year = defaultWrappedYear
	}
	if year < 2024 || year > 2100 {
		writeError(w, "year must be between 2024 and 2100", http.StatusBadRequest)
		return
	}

	camp, err := ws.GetWrappedCampaign(year)
	if err != nil {
		writeError(w, "failed to load wrapped campaign", http.StatusInternalServerError)
		return
	}
	if camp == nil || camp.Status != wrapped.CampaignStatusPublished {
		writeError(w, "wrapped campaign is not published", http.StatusConflict)
		return
	}

	snap, payload, err := s.loadOrMaterializeWrapped(ws, camp, studentID, false)
	if err != nil {
		writeError(w, "failed to load wrapped snapshot", http.StatusInternalServerError)
		return
	}
	if payload.Eligibility == wrapped.EligibilityIneligible {
		writeError(w, "no eligible wrapped activity to share", http.StatusConflict)
		return
	}

	approved := wrapped.SanitizeApprovedSections(req.ApprovedSections, payload.Identity.LeaderboardPrivacy)
	if len(req.ApprovedSections) == 0 && len(snap.ShareApprovedSections) > 0 {
		approved = wrapped.SanitizeApprovedSections(snap.ShareApprovedSections, payload.Identity.LeaderboardPrivacy)
	}

	token := snap.ShareToken
	if !req.Enabled {
		// Revoke token immediately on disable so old URLs stop resolving.
		token = ""
	} else if token == "" || req.Rotate {
		minted, err := wrapped.NewShareToken()
		if err != nil {
			writeError(w, "failed to mint share token", http.StatusInternalServerError)
			return
		}
		token = minted
	}

	updated, err := ws.UpdateWrappedShare(year, studentID, req.Enabled, token, approved)
	if err != nil {
		writeError(w, "failed to update wrapped share", http.StatusInternalServerError)
		return
	}
	response := map[string]any{
		"year":              year,
		"enabled":           updated.ShareEnabled,
		"token":             updated.ShareToken,
		"approved_sections": updated.ShareApprovedSections,
	}
	if updated.ShareEnabled && updated.ShareToken != "" {
		if rawSettings, serr := s.repo.GetSettings(studentID); serr == nil {
			payload.Identity.LeaderboardPrivacy = leaderboard.Privacy(rawSettings)
			if payload.Identity.LeaderboardPrivacy == leaderboard.PrivacyHidden {
				payload.Competitive.HiddenByPrivacy = true
			}
		}
		row, fp := s.ensurePublicFilmRender(r.Context(), ws, updated, payload, year, studentID)
		response["video"] = wrappedPublicVideoState(updated.ShareToken, year, row, fp, s.wrappedArtifacts != nil)
	}
	writeJSON(w, response)
}

// GET /api/wrapped/share/{token}
// Public read-only endpoint returning only user-approved celebratory aggregates.
func (s *Server) handleWrappedSharePublic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ws, ok := s.wrappedStore()
	if !ok {
		writeError(w, "wrapped store unavailable", http.StatusServiceUnavailable)
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/wrapped/share/"), "/")
	parts := strings.Split(rest, "/")
	if len(parts) == 2 && parts[1] == "video" {
		s.handleWrappedSharePublicVideo(w, r, parts[0])
		return
	}
	if len(parts) != 1 || parts[0] == "" {
		writeError(w, "invalid share token", http.StatusBadRequest)
		return
	}
	token := parts[0]
	snap, err := ws.GetWrappedSnapshotByShareToken(token)
	if err != nil {
		writeError(w, "failed to load shared wrapped", http.StatusInternalServerError)
		return
	}
	if snap == nil || !snap.ShareEnabled {
		writeError(w, "wrapped share link not found or disabled", http.StatusNotFound)
		return
	}
	camp, err := ws.GetWrappedCampaign(snap.Year)
	if err != nil || camp == nil || camp.Status != wrapped.CampaignStatusPublished {
		writeError(w, "wrapped share link not found or disabled", http.StatusNotFound)
		return
	}
	payload, err := wrapped.ParsePayload(snap.PayloadJSON)
	if err != nil {
		writeError(w, "failed to decode shared wrapped", http.StatusInternalServerError)
		return
	}
	// Re-read current learner privacy so an opt-out takes effect immediately on
	// existing share links without waiting for a re-freeze.
	if rawSettings, serr := s.repo.GetSettings(snap.StudentID); serr == nil {
		payload.Identity.LeaderboardPrivacy = leaderboard.Privacy(rawSettings)
		if payload.Identity.LeaderboardPrivacy == leaderboard.PrivacyHidden {
			payload.Competitive.HiddenByPrivacy = true
		}
	}

	pub := wrapped.BuildPublicSharePayload(payload, snap.ShareApprovedSections, snap.StudentID)
	pub.Video = s.publicShareVideoStateFor(ws, snap, payload, token)
	writeJSON(w, pub)
}

// GET /api/leaderboard/history
// Returns the authenticated learner's forward-looking rank snapshots, permanent
// earned titles and instrumentation start timestamp.
func (s *Server) handleLeaderboardHistory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ls, ok := s.leaderboardHistoryStore()
	if !ok {
		writeError(w, "leaderboard history unavailable", http.StatusServiceUnavailable)
		return
	}
	studentID, _ := r.Context().Value(authStudentKey{}).(string)
	if studentID == "" {
		writeError(w, "authentication required", http.StatusUnauthorized)
		return
	}
	rawSettings, _ := s.repo.GetSettings(studentID)
	privacy := leaderboard.Privacy(rawSettings)

	var startedAt string
	if rec, err := ls.GetLeaderboardRecord(storage.LeaderboardRecordInstrumentationStart); err == nil && rec != nil && !rec.RecordedAt.IsZero() {
		startedAt = rec.RecordedAt.UTC().Format(time.RFC3339)
	}
	if privacy == leaderboard.PrivacyHidden {
		writeJSON(w, map[string]any{
			"hidden_by_privacy": true,
			"started_at":        startedAt,
			"titles":            []any{},
			"snapshots":         []any{},
		})
		return
	}

	board := strings.TrimSpace(r.URL.Query().Get("board"))
	titles, err := ls.ListStudentLeaderboardTitles(studentID)
	if err != nil {
		writeError(w, "failed to read leaderboard titles", http.StatusInternalServerError)
		return
	}
	snaps, err := ls.ListStudentLeaderboardSnapshots(studentID, board, time.Time{}, time.Time{})
	if err != nil {
		writeError(w, "failed to read leaderboard snapshots", http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{
		"hidden_by_privacy": false,
		"started_at":        startedAt,
		"titles":            titles,
		"snapshots":         snaps,
	})
}

// GET /api/admin/wrapped?year=2026
func (s *Server) handleAdminWrapped(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ws, ok := s.wrappedStore()
	if !ok {
		writeError(w, "wrapped store unavailable", http.StatusServiceUnavailable)
		return
	}
	year, err := parseWrappedYear(r.URL.Query().Get("year"))
	if err != nil {
		writeError(w, err.Error(), http.StatusBadRequest)
		return
	}

	camp, err := ws.GetWrappedCampaign(year)
	if err != nil {
		writeError(w, "failed to read wrapped campaign", http.StatusInternalServerError)
		return
	}
	campaigns, err := ws.ListWrappedCampaigns()
	if err != nil {
		writeError(w, "failed to list wrapped campaigns", http.StatusInternalServerError)
		return
	}

	currentVersion := wrapped.CalculationVersion
	if camp != nil && camp.CalculationVersion > 0 {
		currentVersion = camp.CalculationVersion
	}
	coverage, err := ws.WrappedCampaignCoverage(year, currentVersion)
	if err != nil {
		writeError(w, "failed to read wrapped coverage", http.StatusInternalServerError)
		return
	}

	var cohortSummary map[string]any
	if camp != nil {
		if cs, perr := wrapped.ParseCohortStats(camp.CohortStatsJSON); perr == nil && cs != nil {
			cohortSummary = map[string]any{
				"eligible_learners":       cs.EligibleLearners,
				"active_learners":         cs.ActiveLearners,
				"ranked_learners":         cs.RankedLearners,
				"median_xp":               cs.MedianXP,
				"p75_xp":                  cs.P75XP,
				"p90_xp":                  cs.P90XP,
				"p95_xp":                  cs.P95XP,
				"p99_xp":                  cs.P99XP,
				"total_platform_attempts": cs.TotalPlatformAttempts,
				"total_platform_xp":       cs.TotalPlatformXP,
				"total_platform_mastered": cs.TotalPlatformMastered,
				"frozen_at":               cs.FrozenAt.UTC().Format(time.RFC3339),
			}
		}
	}

	lbHistory := map[string]any{
		"started_at":  "",
		"records":     []storage.LeaderboardRecordRow{},
		"titles":      []storage.LeaderboardTitleRow{},
		"corrections": []storage.LeaderboardCorrectionRow{},
	}
	revokedTitlesCount := 0
	correctionsCount := 0
	startedAtSet := false
	if ls, ok := s.leaderboardHistoryStore(); ok {
		if rec, err := ls.GetLeaderboardRecord(storage.LeaderboardRecordInstrumentationStart); err == nil && rec != nil && !rec.RecordedAt.IsZero() {
			lbHistory["started_at"] = rec.RecordedAt.UTC().Format(time.RFC3339)
			startedAtSet = true
		}
		if recs, err := ls.ListGlobalLeaderboardRecords(); err == nil {
			lbHistory["records"] = recs
		}
		if titles, err := ls.ListAllLeaderboardTitles(50); err == nil {
			lbHistory["titles"] = titles
			for _, t := range titles {
				if !t.RevokedAt.IsZero() {
					revokedTitlesCount++
				}
			}
		}
		if corrs, err := ls.ListLeaderboardCorrections(50); err == nil {
			lbHistory["corrections"] = corrs
			correctionsCount = len(corrs)
		}
	}

	corruptPayloads, _ := ws.CountCorruptWrappedPayloads(year)
	warnings := make([]string, 0)
	if !startedAtSet {
		warnings = append(warnings, "Daily leaderboard rank snapshot instrumentation has not run yet; historical rank durations prior to start are omitted.")
	}
	if coverage.StaleVersionRows > 0 {
		warnings = append(warnings, strconv.Itoa(coverage.StaleVersionRows)+" learner snapshot(s) are behind campaign version v"+strconv.Itoa(currentVersion)+" and will refresh on read or regeneration.")
	}
	if corruptPayloads > 0 {
		warnings = append(warnings, strconv.Itoa(corruptPayloads)+" snapshot(s) have invalid payload JSON and should be regenerated.")
	}
	if camp == nil {
		warnings = append(warnings, "Campaign for "+strconv.Itoa(year)+" has not been frozen yet; learners see the pre-release coming-soon state.")
	}

	writeJSON(w, map[string]any{
		"year":                   year,
		"campaign":               campaignAdminProjection(camp),
		"campaigns":              campaignListProjection(campaigns),
		"coverage":               coverage,
		"cohort":                 cohortSummary,
		"materialization":        s.wrappedMaterializationSnapshot(year),
		"notification_broadcast": s.wrappedNotificationSnapshot(year),
		"leaderboard_history":    lbHistory,
		"health": map[string]any{
			"stale_version_rows":      coverage.StaleVersionRows,
			"corrupt_payload_rows":    corruptPayloads,
			"missing_instrumentation": !startedAtSet,
			"revoked_titles_count":    revokedTitlesCount,
			"corrections_count":       correctionsCount,
			"active_share_links":      coverage.SharedCount,
			"integrity_warnings":      warnings,
		},
	})
}

// POST /api/admin/wrapped/freeze
// Freezes or version-bumps & re-freezes the Wrapped cohort for a year, audited to admin_audit.
func (s *Server) handleAdminWrappedFreeze(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ws, ok := s.wrappedStore()
	if !ok {
		writeError(w, "wrapped store unavailable", http.StatusServiceUnavailable)
		return
	}
	var req struct {
		Year     int  `json:"year"`
		Refreeze bool `json:"refreeze"`
	}
	if err := decodeOptionalJSON(w, r, &req); err != nil {
		writeError(w, "invalid request", http.StatusBadRequest)
		return
	}
	year := req.Year
	if year == 0 {
		year = defaultWrappedYear
	}
	if year < 2024 || year > 2100 {
		writeError(w, "year must be between 2024 and 2100", http.StatusBadRequest)
		return
	}

	existing, err := ws.GetWrappedCampaign(year)
	if err != nil {
		writeError(w, "failed to load campaign", http.StatusInternalServerError)
		return
	}
	if existing != nil && !existing.FrozenAt.IsZero() && !req.Refreeze {
		writeError(w, "campaign is already frozen; pass refreeze=true to bump calculation_version", http.StatusConflict)
		return
	}

	now := time.Now().UTC()
	winStart, canonicalEnd := wrapped.YearWindow(year)
	winEnd := wrapped.FreezeWindowEnd(year, now)

	cohortRows, err := ws.LoadWrappedCohort(winStart, winEnd)
	if err != nil {
		log.Printf("admin wrapped freeze %d: load cohort: %v", year, err)
		writeError(w, "failed to compute cohort benchmarks", http.StatusInternalServerError)
		return
	}
	cohortStats := wrapped.ComputeCohortStats(year, winStart, winEnd, now, cohortRows)
	cohortJSON, err := json.Marshal(cohortStats)
	if err != nil {
		writeError(w, "failed to encode cohort benchmarks", http.StatusInternalServerError)
		return
	}

	a := actorFrom(r)
	nextVersion := wrapped.CalculationVersion
	status := wrapped.CampaignStatusDraft
	featuredInNav := true
	var pubAt time.Time
	var pubBy string
	if existing != nil {
		status = existing.Status
		featuredInNav = existing.FeaturedInNav
		pubAt = existing.PublishedAt
		pubBy = existing.PublishedBy
		if existing.CalculationVersion >= nextVersion {
			nextVersion = existing.CalculationVersion + 1
		}
	}

	beforeJSON, _ := json.Marshal(campaignAdminProjection(existing))
	saved, err := ws.UpsertWrappedCampaign(storage.WrappedCampaign{
		Year:               year,
		Status:             status,
		CalculationVersion: nextVersion,
		WindowStart:        winStart,
		WindowEnd:          winEnd,
		FrozenAt:           now,
		FrozenBy:           a.ID,
		PublishedAt:        pubAt,
		PublishedBy:        pubBy,
		FeaturedInNav:      featuredInNav,
		CohortStatsJSON:    string(cohortJSON),
		UpdatedAt:          now,
	})
	if err != nil {
		log.Printf("admin wrapped freeze %d: save: %v", year, err)
		writeError(w, "failed to save frozen campaign", http.StatusInternalServerError)
		return
	}

	// Award permanent annual_champion titles once the full UTC calendar year has closed.
	annualTitlesAwarded := 0
	if !winEnd.Before(canonicalEnd) {
		if ls, ok := s.leaderboardHistoryStore(); ok {
			runner := leaderboard.NewSnapshotRunner(ls, func() time.Time { return now })
			if n, terr := runner.AwardAnnualChampions(year, winStart, winEnd); terr == nil {
				annualTitlesAwarded = n
			}
		}
	}

	materialized := s.startWrappedMaterialization(ws, saved, s.wrappedMaterializationWait())
	afterJSON, _ := json.Marshal(map[string]any{
		"campaign":              campaignAdminProjection(saved),
		"ranked_learners":       cohortStats.RankedLearners,
		"eligible_learners":     cohortStats.EligibleLearners,
		"annual_titles_awarded": annualTitlesAwarded,
		"materialization":       materialized,
	})
	if _, aerr := s.repo.RecordAdminAudit(storage.AdminAuditRecord{
		ActorID:    a.ID,
		Action:     "wrapped.freeze",
		EntityType: "wrapped_campaign",
		EntityID:   strconv.Itoa(year),
		BeforeJSON: string(beforeJSON),
		AfterJSON:  string(afterJSON),
	}); aerr != nil {
		log.Printf("admin wrapped freeze audit: %v", aerr)
	}

	writeJSON(w, map[string]any{
		"campaign":              campaignAdminProjection(saved),
		"ranked_learners":       cohortStats.RankedLearners,
		"eligible_learners":     cohortStats.EligibleLearners,
		"annual_titles_awarded": annualTitlesAwarded,
		"materialization":       materialized,
	})
}

// POST /api/admin/wrapped/publish
// Toggles campaign published/draft status, requiring a frozen cohort first.
func (s *Server) handleAdminWrappedPublish(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ws, ok := s.wrappedStore()
	if !ok {
		writeError(w, "wrapped store unavailable", http.StatusServiceUnavailable)
		return
	}
	var req struct {
		Year          int   `json:"year"`
		Published     *bool `json:"published"`
		FeaturedInNav *bool `json:"featured_in_nav"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, "invalid request", http.StatusBadRequest)
		return
	}
	year := req.Year
	if year == 0 {
		year = defaultWrappedYear
	}
	existing, err := ws.GetWrappedCampaign(year)
	if err != nil {
		writeError(w, "failed to read campaign", http.StatusInternalServerError)
		return
	}
	if existing == nil || existing.FrozenAt.IsZero() {
		writeError(w, "freeze the campaign before publishing", http.StatusConflict)
		return
	}

	a := actorFrom(r)
	now := time.Now().UTC()
	beforeJSON, _ := json.Marshal(campaignAdminProjection(existing))

	next := *existing
	action := "wrapped.feature"
	if req.Published != nil {
		if *req.Published {
			next.Status = wrapped.CampaignStatusPublished
			if next.PublishedAt.IsZero() {
				next.PublishedAt = now
			}
			next.PublishedBy = a.ID
			action = "wrapped.publish"
		} else {
			next.Status = wrapped.CampaignStatusDraft
			action = "wrapped.unpublish"
		}
	}
	if req.FeaturedInNav != nil {
		next.FeaturedInNav = *req.FeaturedInNav
	}
	next.UpdatedAt = now

	saved, err := ws.UpsertWrappedCampaign(next)
	if err != nil {
		writeError(w, "failed to update campaign status", http.StatusInternalServerError)
		return
	}
	var materialized wrappedMaterializationResult
	var broadcast *wrappedNotificationResult
	if saved.Status == wrapped.CampaignStatusPublished {
		materialized = s.startWrappedMaterialization(ws, saved, s.wrappedMaterializationWait())
		if req.Published != nil && *req.Published {
			res := s.startWrappedNotificationBroadcast(ws, saved, a.ID, s.wrappedMaterializationWait())
			broadcast = &res
		}
	}
	afterJSON, _ := json.Marshal(campaignAdminProjection(saved))
	if _, aerr := s.repo.RecordAdminAudit(storage.AdminAuditRecord{
		ActorID:    a.ID,
		Action:     action,
		EntityType: "wrapped_campaign",
		EntityID:   strconv.Itoa(year),
		BeforeJSON: string(beforeJSON),
		AfterJSON:  string(afterJSON),
	}); aerr != nil {
		log.Printf("admin wrapped publish audit: %v", aerr)
	}

	writeJSON(w, map[string]any{
		"campaign":               campaignAdminProjection(saved),
		"materialization":        materialized,
		"notification_broadcast": broadcast,
	})
}

// POST /api/admin/wrapped/notify
// Idempotently broadcasts a published Wrapped campaign across announcements,
// in-app notifications, email and browser web push.
func (s *Server) handleAdminWrappedNotify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ws, ok := s.wrappedStore()
	if !ok {
		writeError(w, "wrapped store unavailable", http.StatusServiceUnavailable)
		return
	}
	var req struct {
		Year int `json:"year"`
	}
	if err := decodeOptionalJSON(w, r, &req); err != nil {
		writeError(w, "invalid request", http.StatusBadRequest)
		return
	}
	year := req.Year
	if year == 0 {
		year = defaultWrappedYear
	}
	if year < 2024 || year > 2100 {
		writeError(w, "year must be between 2024 and 2100", http.StatusBadRequest)
		return
	}
	existing, err := ws.GetWrappedCampaign(year)
	if err != nil {
		writeError(w, "failed to read campaign", http.StatusInternalServerError)
		return
	}
	if existing == nil || existing.FrozenAt.IsZero() || existing.Status != wrapped.CampaignStatusPublished {
		writeError(w, "publish the Wrapped campaign before notifying learners", http.StatusConflict)
		return
	}

	a := actorFrom(r)
	broadcast := s.startWrappedNotificationBroadcast(ws, existing, a.ID, s.wrappedMaterializationWait())
	afterJSON, _ := json.Marshal(broadcast)
	if _, aerr := s.repo.RecordAdminAudit(storage.AdminAuditRecord{
		ActorID:    a.ID,
		Action:     "wrapped.notify",
		EntityType: "wrapped_campaign",
		EntityID:   strconv.Itoa(year),
		AfterJSON:  string(afterJSON),
	}); aerr != nil {
		log.Printf("admin wrapped notify audit: %v", aerr)
	}

	writeJSON(w, map[string]any{
		"year":                   year,
		"notification_broadcast": broadcast,
	})
}

// GET /api/admin/wrapped/preview?year=2026&student_id=...
// Computes a non-mutating staff QA preview of any learner's Wrapped payload.
func (s *Server) handleAdminWrappedPreview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ws, ok := s.wrappedStore()
	if !ok {
		writeError(w, "wrapped store unavailable", http.StatusServiceUnavailable)
		return
	}
	year, err := parseWrappedYear(r.URL.Query().Get("year"))
	if err != nil {
		writeError(w, err.Error(), http.StatusBadRequest)
		return
	}
	studentID := strings.TrimSpace(r.URL.Query().Get("student_id"))
	if studentID == "" {
		// Allow looking up by username or email convenience query when student_id not supplied.
		if q := strings.TrimSpace(r.URL.Query().Get("q")); q != "" {
			if st, err := s.repo.FindByUsername(strings.ToLower(q)); err == nil && st != nil {
				studentID = st.ID
			} else if st, err := s.repo.FindByEmail(strings.ToLower(q)); err == nil && st != nil {
				studentID = st.ID
			} else {
				studentID = q
			}
		}
	}
	if studentID == "" {
		writeError(w, "student_id is required", http.StatusBadRequest)
		return
	}

	now := time.Now().UTC()
	winStart, _ := wrapped.YearWindow(year)
	winEnd := wrapped.FreezeWindowEnd(year, now)
	var cohort *wrapped.CohortStats
	camp, err := ws.GetWrappedCampaign(year)
	if err != nil {
		writeError(w, "failed to load campaign", http.StatusInternalServerError)
		return
	}
	if camp != nil {
		winStart = camp.WindowStart
		winEnd = camp.WindowEnd
		cohort, _ = wrapped.ParseCohortStats(camp.CohortStatsJSON)
	}

	raw, err := ws.LoadWrappedRawActivity(studentID, winStart, winEnd)
	if err != nil {
		writeError(w, "failed to load learner activity", http.StatusInternalServerError)
		return
	}
	if raw == nil {
		writeError(w, "learner not found", http.StatusNotFound)
		return
	}
	payload, _, _, _ := wrapped.ComputeLearnerPayload(year, winStart, winEnd, raw, s.eng.GetDAG(), cohort, now)
	if camp != nil {
		payload.CalculationVersion = camp.CalculationVersion
	}
	video, verr := ws.GetWrappedVideo(year, studentID, wrapped.FilmVersion)
	if verr != nil {
		log.Printf("admin wrapped preview video lookup %s: %v", studentID, verr)
		video = nil
	}
	writeJSON(w, map[string]any{
		"year":       year,
		"student_id": studentID,
		"wrapped":    payload,
		"video":      adminWrappedVideoState(year, studentID, video, s.wrappedArtifacts != nil),
	})
}

// POST /api/admin/wrapped/leaderboard-snapshot
// Runs one immediate idempotent periodic leaderboard snapshot & title pass.
func (s *Server) handleAdminLeaderboardSnapshot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ls, ok := s.leaderboardHistoryStore()
	if !ok {
		writeError(w, "leaderboard history store unavailable", http.StatusServiceUnavailable)
		return
	}
	runner := leaderboard.NewSnapshotRunner(ls, nil)
	res, err := runner.RunOnce(r.Context())
	if err != nil {
		log.Printf("admin leaderboard snapshot: %v", err)
		writeError(w, "failed to capture leaderboard snapshot", http.StatusInternalServerError)
		return
	}
	a := actorFrom(r)
	afterJSON, _ := json.Marshal(res)
	if _, aerr := s.repo.RecordAdminAudit(storage.AdminAuditRecord{
		ActorID:    a.ID,
		Action:     "leaderboard.snapshot_run",
		EntityType: "leaderboard",
		EntityID:   res.SnapshotDate,
		BeforeJSON: "{}",
		AfterJSON:  string(afterJSON),
	}); aerr != nil {
		log.Printf("admin leaderboard snapshot audit: %v", aerr)
	}
	writeJSON(w, res)
}

func (s *Server) resolveAdminTargetStudentID(studentID, query string) string {
	studentID = strings.TrimSpace(studentID)
	if studentID != "" {
		return studentID
	}
	q := strings.TrimSpace(query)
	if q == "" {
		return ""
	}
	if st, err := s.repo.FindByUsername(strings.ToLower(q)); err == nil && st != nil {
		return st.ID
	}
	if st, err := s.repo.FindByEmail(strings.ToLower(q)); err == nil && st != nil {
		return st.ID
	}
	return q
}

// POST /api/admin/wrapped/regenerate
// Recomputes one learner's snapshot for a frozen campaign while preserving
// existing share settings and logging before/after metadata to admin_audit.
func (s *Server) handleAdminWrappedRegenerate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ws, ok := s.wrappedStore()
	if !ok {
		writeError(w, "wrapped store unavailable", http.StatusServiceUnavailable)
		return
	}
	var req struct {
		Year      int    `json:"year"`
		StudentID string `json:"student_id"`
		Query     string `json:"q"`
		Reason    string `json:"reason"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, "invalid request", http.StatusBadRequest)
		return
	}
	year := req.Year
	if year == 0 {
		year = defaultWrappedYear
	}
	if year < 2024 || year > 2100 {
		writeError(w, "year must be between 2024 and 2100", http.StatusBadRequest)
		return
	}
	studentID := s.resolveAdminTargetStudentID(req.StudentID, req.Query)
	if studentID == "" {
		writeError(w, "student_id or q is required", http.StatusBadRequest)
		return
	}
	camp, err := ws.GetWrappedCampaign(year)
	if err != nil {
		writeError(w, "failed to load wrapped campaign", http.StatusInternalServerError)
		return
	}
	if camp == nil || camp.FrozenAt.IsZero() {
		writeError(w, "freeze the campaign before regenerating snapshots", http.StatusConflict)
		return
	}

	prev, err := ws.GetWrappedSnapshot(year, studentID)
	if err != nil {
		writeError(w, "failed to load existing snapshot", http.StatusInternalServerError)
		return
	}
	beforeMeta := map[string]any{"existed": prev != nil}
	if prev != nil {
		beforeMeta["calculation_version"] = prev.CalculationVersion
		beforeMeta["eligibility"] = prev.Eligibility
		beforeMeta["annual_xp"] = prev.AnnualXP
		beforeMeta["annual_rank"] = prev.AnnualRank
		beforeMeta["computed_at"] = formatOptionalTime(prev.ComputedAt)
	}
	beforeJSON, _ := json.Marshal(beforeMeta)

	saved, payload, err := s.loadOrMaterializeWrapped(ws, camp, studentID, true)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, "learner not found", http.StatusNotFound)
		return
	}
	if err != nil {
		log.Printf("admin wrapped regenerate (%d, %s): %v", year, studentID, err)
		writeError(w, "failed to regenerate snapshot", http.StatusInternalServerError)
		return
	}

	afterMeta := map[string]any{
		"year":                year,
		"student_id":          studentID,
		"calculation_version": saved.CalculationVersion,
		"eligibility":         saved.Eligibility,
		"annual_xp":           saved.AnnualXP,
		"annual_rank":         saved.AnnualRank,
		"computed_at":         formatOptionalTime(saved.ComputedAt),
		"reason":              strings.TrimSpace(req.Reason),
	}
	afterJSON, _ := json.Marshal(afterMeta)
	a := actorFrom(r)
	if _, aerr := s.repo.RecordAdminAudit(storage.AdminAuditRecord{
		ActorID:    a.ID,
		Action:     "wrapped.regenerate",
		EntityType: "wrapped_snapshot",
		EntityID:   strconv.Itoa(year) + ":" + studentID,
		BeforeJSON: string(beforeJSON),
		AfterJSON:  string(afterJSON),
	}); aerr != nil {
		log.Printf("admin wrapped regenerate audit: %v", aerr)
	}

	writeJSON(w, map[string]any{
		"year":                year,
		"student_id":          studentID,
		"calculation_version": saved.CalculationVersion,
		"eligibility":         saved.Eligibility,
		"annual_xp":           saved.AnnualXP,
		"annual_rank":         saved.AnnualRank,
		"computed_at":         formatOptionalTime(saved.ComputedAt),
		"wrapped":             payload,
	})
}

// POST /api/admin/wrapped/titles/revoke
// Soft-revokes a permanent leaderboard title so it stops displaying in recaps
// and share cards while remaining auditable.
func (s *Server) handleAdminWrappedTitleRevoke(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ls, ok := s.leaderboardHistoryStore()
	if !ok {
		writeError(w, "leaderboard history store unavailable", http.StatusServiceUnavailable)
		return
	}
	var req struct {
		TitleID string `json:"title_id"`
		Reason  string `json:"reason"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, "invalid request", http.StatusBadRequest)
		return
	}
	req.TitleID = strings.TrimSpace(req.TitleID)
	req.Reason = strings.TrimSpace(req.Reason)
	if req.TitleID == "" || req.Reason == "" {
		writeError(w, "title_id and reason are required", http.StatusBadRequest)
		return
	}

	a := actorFrom(r)
	now := time.Now().UTC()
	revoked, err := ls.RevokeLeaderboardTitle(req.TitleID, a.ID, req.Reason, now)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, "title not found", http.StatusNotFound)
		return
	}
	if err != nil {
		writeError(w, "failed to revoke title", http.StatusInternalServerError)
		return
	}
	afterJSON, _ := json.Marshal(revoked)
	if _, aerr := s.repo.RecordAdminAudit(storage.AdminAuditRecord{
		ActorID:    a.ID,
		Action:     "leaderboard.title_revoke",
		EntityType: "leaderboard_title",
		EntityID:   req.TitleID,
		BeforeJSON: `{"revoked":false}`,
		AfterJSON:  string(afterJSON),
	}); aerr != nil {
		log.Printf("admin title revoke audit: %v", aerr)
	}
	writeJSON(w, map[string]any{"title": revoked})
}

// POST /api/admin/wrapped/leaderboard-corrections
// Records an explicit, audited correction (account disqualification or published
// record adjustment) while keeping original_json distinct from corrected_json.
func (s *Server) handleAdminLeaderboardCorrections(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ls, ok := s.leaderboardHistoryStore()
	if !ok {
		writeError(w, "leaderboard history store unavailable", http.StatusServiceUnavailable)
		return
	}
	var req struct {
		CorrectionType string `json:"correction_type"`
		BoardKind      string `json:"board_kind"`
		PeriodKey      string `json:"period_key"`
		StudentID      string `json:"student_id"`
		Query          string `json:"q"`
		RecordKey      string `json:"record_key"`
		CorrectedValue *int64 `json:"corrected_value"`
		Reason         string `json:"reason"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, "invalid request", http.StatusBadRequest)
		return
	}
	req.CorrectionType = strings.TrimSpace(req.CorrectionType)
	req.Reason = strings.TrimSpace(req.Reason)
	if req.Reason == "" {
		writeError(w, "reason is required", http.StatusBadRequest)
		return
	}
	switch req.CorrectionType {
	case "disqualify_account", "record_correction", "ranking_note":
	default:
		writeError(w, "correction_type must be disqualify_account, record_correction or ranking_note", http.StatusBadRequest)
		return
	}

	targetSID := s.resolveAdminTargetStudentID(req.StudentID, req.Query)
	if req.CorrectionType == "disqualify_account" && targetSID == "" {
		writeError(w, "student_id or q is required for disqualify_account", http.StatusBadRequest)
		return
	}
	if req.CorrectionType == "record_correction" && (strings.TrimSpace(req.RecordKey) == "" || req.CorrectedValue == nil) {
		writeError(w, "record_key and corrected_value are required for record_correction", http.StatusBadRequest)
		return
	}

	a := actorFrom(r)
	now := time.Now().UTC()

	originalObj := map[string]any{}
	correctedObj := map[string]any{
		"correction_type": req.CorrectionType,
		"board_kind":      strings.TrimSpace(req.BoardKind),
		"period_key":      strings.TrimSpace(req.PeriodKey),
	}

	if req.CorrectionType == "record_correction" {
		recKey := strings.TrimSpace(req.RecordKey)
		prevRec, err := ls.GetLeaderboardRecord(recKey)
		if err != nil {
			writeError(w, "failed to load record", http.StatusInternalServerError)
			return
		}
		if prevRec != nil {
			originalObj["record"] = prevRec
		}
		detail, _ := json.Marshal(map[string]any{
			"corrected_by": a.ID,
			"reason":       req.Reason,
			"corrected_at": now.Format(time.RFC3339),
		})
		if err := ls.UpsertLeaderboardRecord(storage.LeaderboardRecordRow{
			RecordKey:   recKey,
			Scope:       "global",
			StudentID:   targetSID,
			BoardKind:   strings.TrimSpace(req.BoardKind),
			PeriodKey:   strings.TrimSpace(req.PeriodKey),
			MetricValue: *req.CorrectedValue,
			DetailJSON:  string(detail),
			RecordedAt:  now,
			UpdatedAt:   now,
		}); err != nil {
			writeError(w, "failed to apply record correction", http.StatusInternalServerError)
			return
		}
		correctedObj["record_key"] = recKey
		correctedObj["metric_value"] = *req.CorrectedValue
		correctedObj["student_id"] = targetSID
	} else if req.CorrectionType == "disqualify_account" {
		originalObj["student_id"] = targetSID
		if snaps, serr := ls.ListStudentLeaderboardSnapshots(targetSID, strings.TrimSpace(req.BoardKind), time.Time{}, time.Time{}); serr == nil {
			originalObj["published_snapshot_count"] = len(snaps)
		}
		correctedObj["student_id"] = targetSID
		correctedObj["excluded_from_standings"] = true
	}

	origBytes, _ := json.Marshal(originalObj)
	corrBytes, _ := json.Marshal(correctedObj)

	saved, err := ls.RecordLeaderboardCorrection(storage.LeaderboardCorrectionRow{
		CorrectionType: req.CorrectionType,
		BoardKind:      strings.TrimSpace(req.BoardKind),
		PeriodKey:      strings.TrimSpace(req.PeriodKey),
		StudentID:      targetSID,
		RecordKey:      strings.TrimSpace(req.RecordKey),
		OriginalJSON:   string(origBytes),
		CorrectedJSON:  string(corrBytes),
		Reason:         req.Reason,
		CreatedBy:      a.ID,
		CreatedAt:      now,
		Active:         true,
	})
	if err != nil {
		writeError(w, "failed to record leaderboard correction", http.StatusInternalServerError)
		return
	}

	afterJSON, _ := json.Marshal(saved)
	if _, aerr := s.repo.RecordAdminAudit(storage.AdminAuditRecord{
		ActorID:    a.ID,
		Action:     "leaderboard.correction",
		EntityType: "leaderboard_correction",
		EntityID:   saved.ID,
		BeforeJSON: string(origBytes),
		AfterJSON:  string(afterJSON),
	}); aerr != nil {
		log.Printf("admin leaderboard correction audit: %v", aerr)
	}

	writeJSON(w, map[string]any{"correction": saved})
}

func campaignStatusOrPending(c *storage.WrappedCampaign) string {
	if c == nil {
		return "uninitialized"
	}
	return c.Status
}

func formatOptionalTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func campaignAdminProjection(c *storage.WrappedCampaign) map[string]any {
	if c == nil {
		return nil
	}
	return map[string]any{
		"year":                c.Year,
		"status":              c.Status,
		"calculation_version": c.CalculationVersion,
		"window_start":        c.WindowStart.UTC().Format(time.RFC3339),
		"window_end":          c.WindowEnd.UTC().Format(time.RFC3339),
		"frozen_at":           formatOptionalTime(c.FrozenAt),
		"frozen_by":           c.FrozenBy,
		"published_at":        formatOptionalTime(c.PublishedAt),
		"published_by":        c.PublishedBy,
		"featured_in_nav":     c.FeaturedInNav,
		"updated_at":          formatOptionalTime(c.UpdatedAt),
	}
}

func campaignListProjection(items []storage.WrappedCampaign) []map[string]any {
	out := make([]map[string]any, 0, len(items))
	for i := range items {
		out = append(out, campaignAdminProjection(&items[i]))
	}
	return out
}
