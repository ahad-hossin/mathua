package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/chuma-beep/mathua/internal/blobs"
	"github.com/chuma-beep/mathua/internal/leaderboard"
	"github.com/chuma-beep/mathua/internal/storage"
	"github.com/chuma-beep/mathua/internal/wrapped"
	"github.com/chuma-beep/mathua/internal/wrappedfilm"
)

type wrappedVideoRequestBody struct {
	Year        int    `json:"year"`
	StudentID   string `json:"student_id"`
	FilmVersion int    `json:"film_version"`
}

func (s *Server) handleAdminWrappedVideos(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ws, ok := s.wrappedStore()
	if !ok {
		writeError(w, "wrapped store is not available", http.StatusServiceUnavailable)
		return
	}
	year, err := parseWrappedYear(r.URL.Query().Get("year"))
	if err != nil {
		writeError(w, err.Error(), http.StatusBadRequest)
		return
	}
	filmVersion := wrapped.FilmVersion
	if raw := strings.TrimSpace(r.URL.Query().Get("film_version")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			writeError(w, "invalid film_version", http.StatusBadRequest)
			return
		}
		filmVersion = v
	}
	limit := 100
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			limit = v
		}
	}
	videos, err := ws.ListWrappedVideos(year, limit)
	if err != nil {
		writeError(w, "could not list wrapped videos", http.StatusInternalServerError)
		return
	}
	coverage, err := ws.WrappedVideoCoverage(year, filmVersion)
	if err != nil {
		writeError(w, "could not read wrapped video coverage", http.StatusInternalServerError)
		return
	}
	queue, qerr := ws.WrappedFilmQueueStats()
	if qerr != nil {
		log.Printf("admin wrapped video queue stats: %v", qerr)
		queue = nil
	}
	writeJSON(w, map[string]any{
		"year":              year,
		"film_version":      filmVersion,
		"coverage":          coverage,
		"queue":             queue,
		"videos":            videos,
		"jobs_enabled":      s.jobsEnabled && s.jobQueue != nil,
		"artifacts_enabled": s.wrappedArtifacts != nil,
	})
}

func (s *Server) handleAdminWrappedVideoRender(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ws, ok := s.wrappedStore()
	if !ok {
		writeError(w, "wrapped store is not available", http.StatusServiceUnavailable)
		return
	}
	req, ok := decodeWrappedVideoRequest(w, r)
	if !ok {
		return
	}
	year, studentID, filmVersion, ok := validateWrappedVideoTarget(w, req)
	if !ok {
		return
	}
	campaign, cerr := ws.GetWrappedCampaign(year)
	if cerr != nil {
		writeError(w, "could not load wrapped campaign", http.StatusInternalServerError)
		return
	}
	if campaign == nil || campaign.FrozenAt.IsZero() {
		writeError(w, "freeze and approve Wrapped before rendering films", http.StatusConflict)
		return
	}
	snapshot, err := ws.GetWrappedSnapshot(year, studentID)
	if err != nil {
		writeError(w, "could not load wrapped snapshot", http.StatusInternalServerError)
		return
	}
	if snapshot == nil {
		writeError(w, "wrapped snapshot not found", http.StatusNotFound)
		return
	}
	existing, err := ws.GetWrappedVideo(year, studentID, filmVersion)
	if err != nil {
		writeError(w, "could not load wrapped video", http.StatusInternalServerError)
		return
	}
	if existing != nil && (existing.Status == storage.WrappedVideoStatusQueued || existing.Status == storage.WrappedVideoStatusRendering) {
		writeError(w, "video is already queued or rendering", http.StatusConflict)
		return
	}
	if s.jobQueue == nil || !s.jobsEnabled {
		writeError(w, "background jobs are not enabled", http.StatusServiceUnavailable)
		return
	}
	now := time.Now().UTC()
	video := storage.WrappedVideo{
		Year:               year,
		StudentID:          studentID,
		FilmVersion:        filmVersion,
		CalculationVersion: snapshot.CalculationVersion,
		Status:             storage.WrappedVideoStatusQueued,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	if existing != nil && !existing.CreatedAt.IsZero() {
		video.CreatedAt = existing.CreatedAt
	}
	if err := ws.UpsertWrappedVideo(video); err != nil {
		writeError(w, "could not queue wrapped video", http.StatusInternalServerError)
		return
	}
	suffix := fmt.Sprintf("render-%d", now.UnixNano())
	job, err := wrappedfilm.EnqueueJob(r.Context(), s.jobQueue, year, studentID, filmVersion, snapshot.CalculationVersion, suffix, now)
	if err != nil {
		video.Status = storage.WrappedVideoStatusFailed
		video.Error = "could not enqueue render job"
		video.UpdatedAt = time.Now().UTC()
		_ = ws.UpsertWrappedVideo(video)
		writeError(w, "could not enqueue wrapped video render", http.StatusInternalServerError)
		return
	}
	a := actorFrom(r)
	auditJSON, _ := json.Marshal(map[string]any{"year": year, "student_id": studentID, "film_version": filmVersion, "job_id": job.ID})
	if _, aerr := s.repo.RecordAdminAudit(storage.AdminAuditRecord{
		ActorID:    a.ID,
		Action:     "wrapped.video_render",
		EntityType: "wrapped_video",
		EntityID:   wrappedVideoEntityID(year, studentID, filmVersion),
		AfterJSON:  string(auditJSON),
	}); aerr != nil {
		log.Printf("admin wrapped video render audit: %v", aerr)
	}
	writeJSONWithStatus(w, map[string]any{"video": video, "job": job}, http.StatusAccepted)
}

func (s *Server) handleAdminWrappedVideoRetry(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ws, ok := s.wrappedStore()
	if !ok {
		writeError(w, "wrapped store is not available", http.StatusServiceUnavailable)
		return
	}
	req, ok := decodeWrappedVideoRequest(w, r)
	if !ok {
		return
	}
	year, studentID, filmVersion, ok := validateWrappedVideoTarget(w, req)
	if !ok {
		return
	}
	campaign, cerr := ws.GetWrappedCampaign(year)
	if cerr != nil {
		writeError(w, "could not load wrapped campaign", http.StatusInternalServerError)
		return
	}
	if campaign == nil || campaign.FrozenAt.IsZero() {
		writeError(w, "freeze and approve Wrapped before rendering films", http.StatusConflict)
		return
	}
	existing, err := ws.GetWrappedVideo(year, studentID, filmVersion)
	if err != nil {
		writeError(w, "could not load wrapped video", http.StatusInternalServerError)
		return
	}
	if existing == nil {
		writeError(w, "wrapped video not found", http.StatusNotFound)
		return
	}
	if existing.Status == storage.WrappedVideoStatusQueued || existing.Status == storage.WrappedVideoStatusRendering {
		writeError(w, "video is already queued or rendering", http.StatusConflict)
		return
	}
	snapshot, err := ws.GetWrappedSnapshot(year, studentID)
	if err != nil {
		writeError(w, "could not load wrapped snapshot", http.StatusInternalServerError)
		return
	}
	if snapshot == nil {
		writeError(w, "wrapped snapshot not found", http.StatusNotFound)
		return
	}
	if s.jobQueue == nil || !s.jobsEnabled {
		writeError(w, "background jobs are not enabled", http.StatusServiceUnavailable)
		return
	}
	now := time.Now().UTC()
	beforeJSON, _ := json.Marshal(existing)
	video := *existing
	video.Status = storage.WrappedVideoStatusQueued
	video.Error = ""
	video.Attempts = 0
	video.FilmObjectID = ""
	video.PosterObjectID = ""
	video.RenderedAt = time.Time{}
	video.UpdatedAt = now
	if err := ws.UpsertWrappedVideo(video); err != nil {
		writeError(w, "could not queue wrapped video retry", http.StatusInternalServerError)
		return
	}
	suffix := fmt.Sprintf("retry-%d", now.UnixNano())
	job, err := wrappedfilm.EnqueueJob(r.Context(), s.jobQueue, year, studentID, filmVersion, snapshot.CalculationVersion, suffix, now)
	if err != nil {
		video.Status = storage.WrappedVideoStatusFailed
		video.Error = "could not enqueue retry job"
		video.UpdatedAt = time.Now().UTC()
		_ = ws.UpsertWrappedVideo(video)
		writeError(w, "could not enqueue wrapped video retry", http.StatusInternalServerError)
		return
	}
	a := actorFrom(r)
	afterJSON, _ := json.Marshal(map[string]any{"year": year, "student_id": studentID, "film_version": filmVersion, "job_id": job.ID})
	if _, aerr := s.repo.RecordAdminAudit(storage.AdminAuditRecord{
		ActorID:    a.ID,
		Action:     "wrapped.video_retry",
		EntityType: "wrapped_video",
		EntityID:   wrappedVideoEntityID(year, studentID, filmVersion),
		BeforeJSON: string(beforeJSON),
		AfterJSON:  string(afterJSON),
	}); aerr != nil {
		log.Printf("admin wrapped video retry audit: %v", aerr)
	}
	writeJSONWithStatus(w, map[string]any{"video": video, "job": job}, http.StatusAccepted)
}

type wrappedVideoBatchRequest struct {
	Year        int `json:"year"`
	FilmVersion int `json:"film_version"`
}

type wrappedVideoBatchResult struct {
	Year              int `json:"year"`
	FilmVersion       int `json:"film_version"`
	TotalSnapshots    int `json:"total_snapshots"`
	EligibleLearners  int `json:"eligible_learners"`
	Queued            int `json:"queued"`
	SkippedReady      int `json:"skipped_ready"`
	SkippedActive     int `json:"skipped_active"`
	SkippedGuest      int `json:"skipped_guest"`
	SkippedIneligible int `json:"skipped_ineligible"`
	SkippedCorrupt    int `json:"skipped_corrupt"`
	FailedEnqueue     int `json:"failed_enqueue"`
	Materialized      int `json:"materialized"`
	MaterializeFailed int `json:"materialize_failed"`
}

// handleAdminWrappedVideoBatch ensures every learner with activity in the
// frozen window has a snapshot, then queues render jobs for every eligible
// registered learner. Ready films at the snapshot's current calculation
// version and already active jobs are skipped.
func (s *Server) handleAdminWrappedVideoBatch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ws, ok := s.wrappedStore()
	if !ok {
		writeError(w, "wrapped store is not available", http.StatusServiceUnavailable)
		return
	}
	var req wrappedVideoBatchRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&req); err != nil {
		writeError(w, "invalid request body", http.StatusBadRequest)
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
	filmVersion := req.FilmVersion
	if filmVersion == 0 {
		filmVersion = wrapped.FilmVersion
	}
	if filmVersion < 1 || filmVersion > 1000 {
		writeError(w, "invalid film_version", http.StatusBadRequest)
		return
	}
	campaign, err := ws.GetWrappedCampaign(year)
	if err != nil {
		writeError(w, "could not load wrapped campaign", http.StatusInternalServerError)
		return
	}
	if campaign == nil || campaign.FrozenAt.IsZero() {
		writeError(w, "freeze and approve Wrapped before rendering films", http.StatusConflict)
		return
	}
	if s.jobQueue == nil || !s.jobsEnabled {
		writeError(w, "background jobs are not enabled", http.StatusServiceUnavailable)
		return
	}
	materialized := s.startWrappedMaterialization(ws, campaign, s.wrappedMaterializationWait())
	if materialized.InProgress {
		writeError(w, fmt.Sprintf(
			"wrapped snapshots are still materializing in the background (%d/%d processed); wait for completion and try again",
			materialized.Processed, materialized.Candidates,
		), http.StatusConflict)
		return
	}
	snapshots, err := ws.ListWrappedSnapshots(year)
	if err != nil {
		writeError(w, "could not list wrapped snapshots", http.StatusInternalServerError)
		return
	}
	result := wrappedVideoBatchResult{
		Year:              year,
		FilmVersion:       filmVersion,
		TotalSnapshots:    len(snapshots),
		Materialized:      materialized.Materialized,
		MaterializeFailed: materialized.Failed,
	}
	batchNow := time.Now().UTC()
	suffix := fmt.Sprintf("batch-%d", batchNow.UnixNano())
	for _, snap := range snapshots {
		if snap.IsGuest {
			result.SkippedGuest++
			continue
		}
		var payload wrapped.Payload
		if err := json.Unmarshal([]byte(snap.PayloadJSON), &payload); err != nil {
			result.SkippedCorrupt++
			continue
		}
		model := wrapped.BuildFilmModel(payload)
		if !model.Eligible {
			result.SkippedIneligible++
			continue
		}
		result.EligibleLearners++
		existing, err := ws.GetWrappedVideo(year, snap.StudentID, filmVersion)
		if err != nil {
			log.Printf("admin wrapped video batch lookup %s: %v", snap.StudentID, err)
			result.FailedEnqueue++
			continue
		}
		if existing != nil {
			if existing.Status == storage.WrappedVideoStatusQueued || existing.Status == storage.WrappedVideoStatusRendering {
				result.SkippedActive++
				continue
			}
			if existing.Status == storage.WrappedVideoStatusReady && existing.CalculationVersion == snap.CalculationVersion {
				result.SkippedReady++
				continue
			}
		}
		now := time.Now().UTC()
		video := storage.WrappedVideo{
			Year:               year,
			StudentID:          snap.StudentID,
			FilmVersion:        filmVersion,
			CalculationVersion: snap.CalculationVersion,
			Status:             storage.WrappedVideoStatusQueued,
			CreatedAt:          now,
			UpdatedAt:          now,
		}
		if existing != nil && !existing.CreatedAt.IsZero() {
			video.CreatedAt = existing.CreatedAt
		}
		if err := ws.UpsertWrappedVideo(video); err != nil {
			log.Printf("admin wrapped video batch queue %s: %v", snap.StudentID, err)
			result.FailedEnqueue++
			continue
		}
		if _, err := wrappedfilm.EnqueueJob(r.Context(), s.jobQueue, year, snap.StudentID, filmVersion, snap.CalculationVersion, suffix, now); err != nil {
			log.Printf("admin wrapped video batch enqueue %s: %v", snap.StudentID, err)
			video.Status = storage.WrappedVideoStatusFailed
			video.Error = "could not enqueue batch render job"
			video.UpdatedAt = time.Now().UTC()
			_ = ws.UpsertWrappedVideo(video)
			result.FailedEnqueue++
			continue
		}
		result.Queued++
	}
	a := actorFrom(r)
	auditJSON, _ := json.Marshal(result)
	if _, aerr := s.repo.RecordAdminAudit(storage.AdminAuditRecord{
		ActorID:    a.ID,
		Action:     "wrapped.video_batch_render",
		EntityType: "wrapped_campaign",
		EntityID:   strconv.Itoa(year),
		AfterJSON:  string(auditJSON),
	}); aerr != nil {
		log.Printf("admin wrapped video batch audit: %v", aerr)
	}
	writeJSONWithStatus(w, result, http.StatusAccepted)
}

// collectWrappedVideoArtifactKeys lists the stored film and poster objects for
// a learner before the account row and wrapped_videos rows are deleted.
func collectWrappedVideoArtifactKeys(ws storage.WrappedStore, studentID string) []blobs.Key {
	if ws == nil || strings.TrimSpace(studentID) == "" {
		return nil
	}
	videos, err := ws.ListWrappedVideosForStudent(studentID)
	if err != nil {
		log.Printf("wrapped video account cleanup list %s: %v", studentID, err)
		videos = nil
	}
	publicVideos, err := ws.ListWrappedPublicVideosForStudent(studentID)
	if err != nil {
		log.Printf("wrapped public video account cleanup list %s: %v", studentID, err)
		publicVideos = nil
	}
	keys := make([]blobs.Key, 0, (len(videos)+len(publicVideos))*2)
	seen := map[string]bool{}
	addObject := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			return
		}
		key := blobs.Key{TenantID: wrappedfilm.ArtifactTenant(studentID), State: blobs.StateLibrary, ID: id}
		if err := key.Validate(); err != nil {
			log.Printf("wrapped video account cleanup invalid key %s: %v", id, err)
			return
		}
		seen[id] = true
		keys = append(keys, key)
	}
	for _, v := range videos {
		addObject(v.FilmObjectID)
		addObject(v.PosterObjectID)
	}
	for _, v := range publicVideos {
		addObject(v.FilmObjectID)
		addObject(v.PosterObjectID)
	}
	return keys
}

// deleteWrappedVideoArtifacts removes collected blobs, tolerating already
// missing objects and logging storage failures.
func deleteWrappedVideoArtifacts(ctx context.Context, artifacts blobs.Store, keys []blobs.Key) int {
	if artifacts == nil || len(keys) == 0 {
		return 0
	}
	deleted := 0
	for _, key := range keys {
		if err := artifacts.Delete(ctx, key); err != nil && !errors.Is(err, blobs.ErrNotFound) {
			log.Printf("wrapped video account cleanup delete %s: %v", key.String(), err)
			continue
		}
		deleted++
	}
	return deleted
}

func (s *Server) handleAdminWrappedVideoArtifact(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ws, ok := s.wrappedStore()
	if !ok {
		writeError(w, "wrapped store is not available", http.StatusServiceUnavailable)
		return
	}
	year, err := parseWrappedYear(r.URL.Query().Get("year"))
	if err != nil {
		writeError(w, err.Error(), http.StatusBadRequest)
		return
	}
	studentID := strings.TrimSpace(r.URL.Query().Get("student_id"))
	if studentID == "" {
		writeError(w, "student_id is required", http.StatusBadRequest)
		return
	}
	filmVersion := wrapped.FilmVersion
	if raw := strings.TrimSpace(r.URL.Query().Get("film_version")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			writeError(w, "invalid film_version", http.StatusBadRequest)
			return
		}
		filmVersion = v
	}
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	if kind == "" {
		kind = wrappedfilm.ArtifactKindFilm
	}
	if kind != wrappedfilm.ArtifactKindFilm && kind != wrappedfilm.ArtifactKindPoster {
		writeError(w, "kind must be film or poster", http.StatusBadRequest)
		return
	}
	video, err := ws.GetWrappedVideo(year, studentID, filmVersion)
	if err != nil {
		writeError(w, "could not load wrapped video", http.StatusInternalServerError)
		return
	}
	if video == nil || video.Status != storage.WrappedVideoStatusReady {
		writeError(w, "wrapped video is not ready", http.StatusNotFound)
		return
	}
	objectID := video.FilmObjectID
	contentType := "video/mp4"
	ext := "mp4"
	if kind == wrappedfilm.ArtifactKindPoster {
		objectID = video.PosterObjectID
		contentType = "image/png"
		ext = "png"
	}
	if objectID == "" {
		writeError(w, "wrapped video artifact is not available", http.StatusNotFound)
		return
	}
	if s.wrappedArtifacts == nil {
		writeError(w, "wrapped video artifacts are not configured", http.StatusServiceUnavailable)
		return
	}
	key := blobs.Key{TenantID: wrappedfilm.ArtifactTenant(studentID), State: blobs.StateLibrary, ID: objectID}
	rc, info, err := s.wrappedArtifacts.Open(r.Context(), key)
	if err != nil {
		writeError(w, "wrapped video artifact not found", http.StatusNotFound)
		return
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, 256<<20))
	if err != nil {
		writeError(w, "could not read wrapped video artifact", http.StatusInternalServerError)
		return
	}
	filename := fmt.Sprintf("mathua-wrapped-%d-%s.%s", year, sanitizeWrappedFilename(studentID), ext)
	disposition := "inline"
	if download := r.URL.Query().Get("download"); download == "1" || strings.EqualFold(download, "true") {
		disposition = "attachment"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf("%s; filename=%q", disposition, filename))
	w.Header().Set("Cache-Control", "private, max-age=300")
	http.ServeContent(w, r, filename, info.ModifiedAt, bytes.NewReader(data))
}

func decodeWrappedVideoRequest(w http.ResponseWriter, r *http.Request) (wrappedVideoRequestBody, bool) {
	var req wrappedVideoRequestBody
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<10)).Decode(&req); err != nil {
		writeError(w, "invalid request body", http.StatusBadRequest)
		return req, false
	}
	return req, true
}

func validateWrappedVideoTarget(w http.ResponseWriter, req wrappedVideoRequestBody) (int, string, int, bool) {
	year := req.Year
	if year == 0 {
		year = defaultWrappedYear
	}
	if year < 2024 || year > 2100 {
		writeError(w, "year must be between 2024 and 2100", http.StatusBadRequest)
		return 0, "", 0, false
	}
	studentID := strings.TrimSpace(req.StudentID)
	if studentID == "" {
		writeError(w, "student_id is required", http.StatusBadRequest)
		return 0, "", 0, false
	}
	filmVersion := req.FilmVersion
	if filmVersion == 0 {
		filmVersion = wrapped.FilmVersion
	}
	if filmVersion < 1 || filmVersion > 1000 {
		writeError(w, "invalid film_version", http.StatusBadRequest)
		return 0, "", 0, false
	}
	return year, studentID, filmVersion, true
}

func wrappedVideoEntityID(year int, studentID string, filmVersion int) string {
	return fmt.Sprintf("%d:%s:%d", year, studentID, filmVersion)
}

func sanitizeWrappedFilename(value string) string {
	var b strings.Builder
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "learner"
	}
	if b.Len() > 48 {
		return b.String()[:48]
	}
	return b.String()
}

func publicFilmModelAndFingerprint(payload wrapped.Payload, approved []string, studentID string) (wrapped.FilmModel, string) {
	pub := wrapped.BuildPublicSharePayload(payload, approved, studentID)
	model := wrapped.BuildPublicFilmModel(pub)
	return model, wrappedfilm.PublicFilmFingerprint(model)
}

func wrappedPublicVideoState(token string, year int, video *storage.WrappedPublicVideo, fingerprint string, hasArtifacts bool) *wrapped.PublicShareVideoState {
	status := "none"
	filmVersion := wrapped.FilmVersion
	if video != nil {
		filmVersion = video.FilmVersion
		status = video.Status
		if video.ShareFingerprint != "" && video.ShareFingerprint != fingerprint {
			status = "none"
		}
	}
	ready := video != nil && status == storage.WrappedVideoStatusReady && hasArtifacts &&
		video.FilmObjectID != "" && video.PosterObjectID != ""
	base := fmt.Sprintf("/api/wrapped/share/%s/video?film_version=%d", token, filmVersion)
	state := &wrapped.PublicShareVideoState{
		Status:      status,
		FilmVersion: filmVersion,
		CanPlay:     ready,
		CanDownload: ready,
	}
	if ready {
		state.FilmURL = base + "&kind=film"
		state.PosterURL = base + "&kind=poster"
		state.DownloadURL = base + "&kind=film&download=1"
	}
	if video != nil && status != "none" {
		state.DurationMS = video.DurationMS
		state.Width = video.Width
		state.Height = video.Height
		state.Bytes = video.Bytes
		if status == storage.WrappedVideoStatusFailed {
			state.Message = "The shared film is not available yet."
		}
	}
	return state
}

// ensurePublicFilmRender queues a privacy-scoped public film render when the
// current share configuration has no matching ready or active artifact. It is
// called after the share row is updated and is best effort: a queue failure
// must not revert a successful share update.
func (s *Server) ensurePublicFilmRender(ctx context.Context, ws storage.WrappedStore, snap *storage.WrappedSnapshot, payload wrapped.Payload, year int, studentID string) (*storage.WrappedPublicVideo, string) {
	_, fp := publicFilmModelAndFingerprint(payload, snap.ShareApprovedSections, studentID)
	existing, err := ws.GetWrappedPublicVideo(year, studentID, wrapped.FilmVersion)
	if err != nil {
		log.Printf("wrapped public video lookup: %v", err)
		return nil, fp
	}
	needsQueue := existing == nil || existing.ShareFingerprint != fp || existing.Status == storage.WrappedVideoStatusFailed
	if !needsQueue {
		return existing, fp
	}
	now := time.Now().UTC()
	row := storage.WrappedPublicVideo{
		Year:               year,
		StudentID:          studentID,
		FilmVersion:        wrapped.FilmVersion,
		CalculationVersion: snap.CalculationVersion,
		ShareFingerprint:   fp,
		Status:             storage.WrappedVideoStatusQueued,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	if existing != nil && !existing.CreatedAt.IsZero() {
		row.CreatedAt = existing.CreatedAt
	}
	if err := ws.UpsertWrappedPublicVideo(row); err != nil {
		log.Printf("wrapped public video queue row: %v", err)
		return nil, fp
	}
	if s.jobQueue != nil && s.jobsEnabled {
		suffix := fmt.Sprintf("public-%d", now.UnixNano())
		if _, jerr := wrappedfilm.EnqueuePublicJob(ctx, s.jobQueue, year, studentID, wrapped.FilmVersion, snap.CalculationVersion, fp, suffix, now); jerr != nil {
			log.Printf("wrapped public video enqueue: %v", jerr)
			row.Status = storage.WrappedVideoStatusFailed
			row.Error = "could not enqueue public film render"
			row.UpdatedAt = time.Now().UTC()
			_ = ws.UpsertWrappedPublicVideo(row)
		}
	}
	return &row, fp
}

func (s *Server) publicShareVideoStateFor(ws storage.WrappedStore, snap *storage.WrappedSnapshot, payload wrapped.Payload, token string) *wrapped.PublicShareVideoState {
	_, fp := publicFilmModelAndFingerprint(payload, snap.ShareApprovedSections, snap.StudentID)
	video, err := ws.GetWrappedPublicVideo(snap.Year, snap.StudentID, wrapped.FilmVersion)
	if err != nil {
		log.Printf("wrapped public video lookup: %v", err)
		video = nil
	}
	return wrappedPublicVideoState(token, snap.Year, video, fp, s.wrappedArtifacts != nil)
}

func wrappedVideoStateWithBase(video *storage.WrappedVideo, hasArtifacts bool, base string) map[string]any {
	filmVersion := wrapped.FilmVersion
	status := "none"
	if video != nil {
		filmVersion = video.FilmVersion
		status = video.Status
	}
	ready := video != nil && video.Status == storage.WrappedVideoStatusReady &&
		hasArtifacts && video.FilmObjectID != ""
	out := map[string]any{
		"status":       status,
		"film_version": filmVersion,
		"can_play":     ready,
		"can_download": ready,
		"film_url":     base + "&kind=film",
		"poster_url":   base + "&kind=poster",
		"download_url": base + "&kind=film&download=1",
	}
	if video != nil {
		out["duration_ms"] = video.DurationMS
		out["width"] = video.Width
		out["height"] = video.Height
		out["bytes"] = video.Bytes
		if video.Status == storage.WrappedVideoStatusFailed {
			out["message"] = "Your film could not be rendered yet."
		}
	}
	return out
}

func wrappedVideoState(year int, video *storage.WrappedVideo, hasArtifacts bool) map[string]any {
	filmVersion := wrapped.FilmVersion
	if video != nil {
		filmVersion = video.FilmVersion
	}
	base := fmt.Sprintf("/api/wrapped/video?year=%d&film_version=%d", year, filmVersion)
	return wrappedVideoStateWithBase(video, hasArtifacts, base)
}

func adminWrappedVideoState(year int, studentID string, video *storage.WrappedVideo, hasArtifacts bool) map[string]any {
	filmVersion := wrapped.FilmVersion
	if video != nil {
		filmVersion = video.FilmVersion
	}
	base := fmt.Sprintf(
		"/api/admin/wrapped/videos/artifact?year=%d&student_id=%s&film_version=%d",
		year,
		url.QueryEscape(studentID),
		filmVersion,
	)
	return wrappedVideoStateWithBase(video, hasArtifacts, base)
}

func (s *Server) handleWrappedVideo(w http.ResponseWriter, r *http.Request) {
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
	if strings.TrimSpace(studentID) == "" {
		writeError(w, "authentication required", http.StatusUnauthorized)
		return
	}
	query := r.URL.Query()
	year, err := parseWrappedYear(query.Get("year"))
	if err != nil {
		writeError(w, err.Error(), http.StatusBadRequest)
		return
	}
	campaign, cerr := ws.GetWrappedCampaign(year)
	if cerr != nil {
		log.Printf("wrapped video campaign lookup: %v", cerr)
		writeError(w, "could not load wrapped campaign", http.StatusInternalServerError)
		return
	}
	if campaign == nil || campaign.Status != wrapped.CampaignStatusPublished {
		writeError(w, "wrapped is not available", http.StatusNotFound)
		return
	}
	filmVersion := wrapped.FilmVersion
	if raw := strings.TrimSpace(query.Get("film_version")); raw != "" {
		parsed, perr := strconv.Atoi(raw)
		if perr != nil || parsed < 1 || parsed > 1000 {
			writeError(w, "film_version must be between 1 and 1000", http.StatusBadRequest)
			return
		}
		filmVersion = parsed
	}
	kind := strings.ToLower(strings.TrimSpace(query.Get("kind")))
	if kind == "" {
		kind = wrappedfilm.ArtifactKindFilm
	}
	video, err := ws.GetWrappedVideo(year, studentID, filmVersion)
	if err != nil {
		log.Printf("wrapped video lookup: %v", err)
		writeError(w, "could not load wrapped video", http.StatusInternalServerError)
		return
	}
	if video == nil || video.Status != storage.WrappedVideoStatusReady {
		writeError(w, "wrapped video is not ready", http.StatusNotFound)
		return
	}
	var objectID, contentType, ext string
	switch kind {
	case wrappedfilm.ArtifactKindFilm:
		objectID, contentType, ext = video.FilmObjectID, "video/mp4", "mp4"
	case wrappedfilm.ArtifactKindPoster:
		objectID, contentType, ext = video.PosterObjectID, "image/png", "png"
	default:
		writeError(w, "kind must be film or poster", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(objectID) == "" {
		writeError(w, "wrapped video artifact is missing", http.StatusNotFound)
		return
	}
	if s.wrappedArtifacts == nil {
		writeError(w, "wrapped video artifacts are unavailable", http.StatusServiceUnavailable)
		return
	}
	key := blobs.Key{TenantID: wrappedfilm.ArtifactTenant(studentID), State: blobs.StateLibrary, ID: objectID}
	if err := key.Validate(); err != nil {
		log.Printf("wrapped video key: %v", err)
		writeError(w, "wrapped video artifact is unavailable", http.StatusInternalServerError)
		return
	}
	rc, info, err := s.wrappedArtifacts.Open(r.Context(), key)
	if err != nil {
		writeError(w, "wrapped video artifact was not found", http.StatusNotFound)
		return
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, 256<<20))
	if err != nil {
		writeError(w, "could not read wrapped video artifact", http.StatusInternalServerError)
		return
	}
	filename := fmt.Sprintf("mathua-wrapped-%d-%s.%s", year, sanitizeWrappedFilename(studentID), ext)
	disposition := "inline"
	if download := query.Get("download"); download == "1" || strings.EqualFold(download, "true") {
		disposition = "attachment"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf("%s; filename=%q", disposition, filename))
	w.Header().Set("Cache-Control", "private, max-age=300")
	http.ServeContent(w, r, filename, info.ModifiedAt, bytes.NewReader(data))
}

// handleWrappedSharePublicVideo serves the privacy-scoped film or poster for a
// live public share token. Every request revalidates the token, campaign
// publication state, live privacy setting and share fingerprint so revocation,
// section changes and privacy opt-outs take effect immediately.
func (s *Server) handleWrappedSharePublicVideo(w http.ResponseWriter, r *http.Request, token string) {
	if r.Method != http.MethodGet {
		writeError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ws, ok := s.wrappedStore()
	if !ok {
		writeError(w, "wrapped store unavailable", http.StatusServiceUnavailable)
		return
	}
	token = strings.TrimSpace(token)
	if token == "" || strings.Contains(token, "/") {
		writeError(w, "wrapped share link not found or disabled", http.StatusNotFound)
		return
	}
	snap, err := ws.GetWrappedSnapshotByShareToken(token)
	if err != nil {
		writeError(w, "failed to load shared wrapped", http.StatusInternalServerError)
		return
	}
	if snap == nil || !snap.ShareEnabled || strings.TrimSpace(snap.ShareToken) != token {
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
	if rawSettings, serr := s.repo.GetSettings(snap.StudentID); serr == nil {
		payload.Identity.LeaderboardPrivacy = leaderboard.Privacy(rawSettings)
		if payload.Identity.LeaderboardPrivacy == leaderboard.PrivacyHidden {
			payload.Competitive.HiddenByPrivacy = true
		}
	}
	_, fp := publicFilmModelAndFingerprint(payload, snap.ShareApprovedSections, snap.StudentID)
	video, err := ws.GetWrappedPublicVideo(snap.Year, snap.StudentID, wrapped.FilmVersion)
	if err != nil {
		writeError(w, "could not load shared wrapped film", http.StatusInternalServerError)
		return
	}
	if video == nil || video.Status != storage.WrappedVideoStatusReady || video.ShareFingerprint != fp {
		writeError(w, "shared wrapped film is not available", http.StatusNotFound)
		return
	}
	filmVersion := wrapped.FilmVersion
	if raw := strings.TrimSpace(r.URL.Query().Get("film_version")); raw != "" {
		parsed, perr := strconv.Atoi(raw)
		if perr != nil || parsed != video.FilmVersion {
			writeError(w, "shared wrapped film is not available", http.StatusNotFound)
			return
		}
		filmVersion = parsed
	}
	_ = filmVersion
	kind := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("kind")))
	if kind == "" {
		kind = wrappedfilm.ArtifactKindFilm
	}
	var objectID, contentType, ext string
	switch kind {
	case wrappedfilm.ArtifactKindFilm:
		objectID, contentType, ext = video.FilmObjectID, "video/mp4", "mp4"
	case wrappedfilm.ArtifactKindPoster:
		objectID, contentType, ext = video.PosterObjectID, "image/png", "png"
	default:
		writeError(w, "kind must be film or poster", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(objectID) == "" {
		writeError(w, "shared wrapped film artifact is missing", http.StatusNotFound)
		return
	}
	if s.wrappedArtifacts == nil {
		writeError(w, "wrapped video artifacts are unavailable", http.StatusServiceUnavailable)
		return
	}
	key := blobs.Key{TenantID: wrappedfilm.ArtifactTenant(snap.StudentID), State: blobs.StateLibrary, ID: objectID}
	if err := key.Validate(); err != nil {
		log.Printf("wrapped public video key: %v", err)
		writeError(w, "shared wrapped film artifact is unavailable", http.StatusInternalServerError)
		return
	}
	rc, info, err := s.wrappedArtifacts.Open(r.Context(), key)
	if err != nil {
		writeError(w, "shared wrapped film artifact was not found", http.StatusNotFound)
		return
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, 256<<20))
	if err != nil {
		writeError(w, "could not read shared wrapped film artifact", http.StatusInternalServerError)
		return
	}
	filename := fmt.Sprintf("mathua-wrapped-%d-public.%s", snap.Year, ext)
	disposition := "inline"
	if download := r.URL.Query().Get("download"); download == "1" || strings.EqualFold(download, "true") {
		disposition = "attachment"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf("%s; filename=%q", disposition, filename))
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, filename, info.ModifiedAt, bytes.NewReader(data))
}
