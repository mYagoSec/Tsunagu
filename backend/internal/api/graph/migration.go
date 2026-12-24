package graph

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"tsunagu/backend/internal/api/graph/model"
	"tsunagu/backend/internal/db/sqlcgen"
)

func (r *Resolver) migrateOne(ctx context.Context, fromID int64, toExtensionID, toExternalID string) (sqlcgen.Medium, error) {
	ext, err := r.resolveExtension(ctx, toExtensionID)
	if err != nil { return sqlcgen.Medium{}, err }
	c, err := r.Sc.Ensure(ctx)
	if err != nil { return sqlcgen.Medium{}, err }
	// Preserve both the resolved local row and the selected source variant; package names can be shared by repositories.
	m, err := r.Sy.AttachSourceByVariantID(ctx, c, fromID, ext.ID, ext.SourceID, toExternalID, true, false)
	if err != nil { return sqlcgen.Medium{}, err }
	if r.Md != nil { go r.Md.AutoEnrich(context.Background(), m.ID) }
	go r.Tk.SyncMediaProgress(context.Background(), m.ID)
	return m, nil
}

// migrationTimeout bounds one title: fetching its new source's details and chapters can hang on a slow site.
const migrationTimeout = 3 * time.Minute

type migrations struct {
	mu            sync.Mutex
	db            *sql.DB
	job           *model.MigrationJob
	cancel        context.CancelFunc
	cancelItem    context.CancelFunc
	activeMediaID string
	seq           int
	interrupted   bool
	migrate       func(ctx context.Context, fromID int64, toExtensionID, toExternalID string) (sqlcgen.Medium, error)
}

var errMigrationRunning = errors.New("a migration is already running; wait for it or cancel it first")
var errMigrationResumeMismatch = errors.New("the interrupted migration can only be resumed with its original destinations")

func (r *Resolver) migrationJobs() *migrations {
	r.migrationsOnce.Do(func() {
		jobs := &migrations{db: r.DB, migrate: r.migrateOne}
		if err := jobs.load(); err != nil {
			slog.Error("load persisted migration job", "error", err)
		}
		r.migrationsState = jobs
	})
	return r.migrationsState
}

func (m *migrations) load() error {
	if m.db == nil { return nil }
	var payload string
	var interrupted bool
	err := m.db.QueryRowContext(context.Background(),
		`SELECT payload, interrupted FROM migration_job_state WHERE singleton = 1`,
	).Scan(&payload, &interrupted)
	if errors.Is(err, sql.ErrNoRows) { return nil }
	if err != nil { return err }

	var job model.MigrationJob
	if err := json.Unmarshal([]byte(payload), &job); err != nil { return err }
	m.job = &job
	m.interrupted = interrupted
	if seq, err := strconv.Atoi(job.ID); err == nil && seq > m.seq { m.seq = seq }

	// A process exit kills the worker goroutine. Never report that job as still
	// running, and retry the active item only after the caller explicitly
	// submits the same reviewed batch again.
	if job.Running {
		job.Running = false
		if job.Cancelled {
			for _, item := range job.Items {
				if item.State == model.MigrationItemStatePending || item.State == model.MigrationItemStateMigrating {
					msg := "not started because the cancelled migration was interrupted by a server restart"
					item.State, item.Error = model.MigrationItemStateSkipped, &msg
				}
			}
			now := time.Now()
			job.FinishedAt = &now
			m.interrupted = false
		} else {
			for _, item := range job.Items {
				if item.State == model.MigrationItemStateMigrating { item.State = model.MigrationItemStatePending }
			}
			job.FinishedAt = nil
			m.interrupted = hasPendingMigrationItems(&job)
		}
		recountMigrationJob(&job)
		return m.persistLocked()
	}
	m.interrupted = m.interrupted && hasPendingMigrationItems(&job)
	return nil
}

func hasPendingMigrationItems(job *model.MigrationJob) bool {
	if job == nil { return false }
	for _, item := range job.Items {
		if item.State == model.MigrationItemStatePending || item.State == model.MigrationItemStateMigrating { return true }
	}
	return false
}

func recountMigrationJob(job *model.MigrationJob) {
	if job == nil { return }
	var done, failed int32
	for _, item := range job.Items {
		switch item.State {
		case model.MigrationItemStateMigrated, model.MigrationItemStateFailed, model.MigrationItemStateSkipped:
			done++
		}
		if item.State == model.MigrationItemStateFailed { failed++ }
	}
	job.Done, job.Failed = done, failed
}

func (m *migrations) persistLocked() error {
	if m.db == nil || m.job == nil { return nil }
	payload, err := json.Marshal(m.job)
	if err != nil { return err }
	_, err = m.db.ExecContext(context.Background(), `
		INSERT INTO migration_job_state (singleton, payload, interrupted, updated_at)
		VALUES (1, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(singleton) DO UPDATE SET
			payload = excluded.payload,
			interrupted = excluded.interrupted,
			updated_at = CURRENT_TIMESTAMP
	`, string(payload), m.interrupted)
	return err
}

func (m *migrations) snapshotLocked() *model.MigrationJob {
	if m.job == nil { return nil }
	cp := *m.job
	cp.Items = make([]*model.MigrationItem, len(m.job.Items))
	for i, item := range m.job.Items {
		copied := *item
		cp.Items[i] = &copied
	}
	return &cp
}

func (m *migrations) snapshot() *model.MigrationJob {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.snapshotLocked()
}

func sameMigrationInputs(job *model.MigrationJob, inputs []*model.MigrationItemInput) bool {
	if job == nil || len(job.Items) != len(inputs) { return false }
	for i, input := range inputs {
		if input == nil { return false }
		item := job.Items[i]
		if item.MediaID != input.MediaID || item.ToExtensionID != input.ToExtensionID || item.ToExternalID != input.ToExternalID {
			return false
		}
	}
	return true
}

// retryableMigrationSelection accepts only an exact subset of terminal FAILED/SKIPPED
// items from the last job. It intentionally leaves every other reviewed item untouched.
func retryableMigrationSelection(job *model.MigrationJob, inputs []*model.MigrationItemInput) ([]int, []int64, bool) {
	if job == nil || job.Running || len(inputs) == 0 { return nil, nil, false }
	indices := make([]int, 0, len(inputs))
	ids := make([]int64, 0, len(inputs))
	seen := make(map[string]struct{}, len(inputs))
	byID := make(map[string]int, len(job.Items))
	for index, item := range job.Items {
		if item == nil { return nil, nil, false }
		byID[item.MediaID] = index
	}
	for _, input := range inputs {
		if input == nil || input.MediaID == "" { return nil, nil, false }
		if _, duplicate := seen[input.MediaID]; duplicate { return nil, nil, false }
		seen[input.MediaID] = struct{}{}
		index, ok := byID[input.MediaID]
		if !ok { return nil, nil, false }
		item := job.Items[index]
		if (item.State != model.MigrationItemStateFailed && item.State != model.MigrationItemStateSkipped) ||
			item.ToExtensionID != input.ToExtensionID || item.ToExternalID != input.ToExternalID {
			return nil, nil, false
		}
		id, err := parseID(item.MediaID)
		if err != nil { return nil, nil, false }
		indices = append(indices, index)
		ids = append(ids, id)
	}
	return indices, ids, true
}

func (r *Resolver) startMigration(items []*model.MigrationItemInput) (*model.MigrationJob, error) {
	if len(items) == 0 { return nil, errors.New("nothing to migrate") }
	jobs := r.migrationJobs()
	jobs.mu.Lock()
	if jobs.job != nil && jobs.job.Running {
		jobs.mu.Unlock()
		return nil, errMigrationRunning
	}

	// A recovered job is resumed only when the caller submits the exact same
	// reviewed items and target identities. Terminal items are never repeated.
	if jobs.interrupted {
		if !sameMigrationInputs(jobs.job, items) {
			jobs.mu.Unlock()
			return nil, errMigrationResumeMismatch
		}
		var indices []int
		var ids []int64
		for i, item := range jobs.job.Items {
			if item.State != model.MigrationItemStatePending && item.State != model.MigrationItemStateMigrating { continue }
			id, err := parseID(item.MediaID)
			if err != nil { jobs.mu.Unlock(); return nil, err }
			indices = append(indices, i)
			ids = append(ids, id)
		}
		if len(indices) == 0 {
			jobs.interrupted = false
			if err := jobs.persistLocked(); err != nil { slog.Error("persist completed migration recovery", "error", err) }
			snapshot := jobs.snapshotLocked()
			jobs.mu.Unlock()
			return snapshot, nil
		}

		jobs.job.Running = true
		jobs.job.Cancelled = false
		jobs.job.FinishedAt = nil
		jobs.interrupted = false
		ctx, cancel := context.WithCancel(context.Background())
		jobs.cancel, jobs.cancelItem, jobs.activeMediaID = cancel, nil, ""
		if err := jobs.persistLocked(); err != nil {
			jobs.job.Running = false
			jobs.interrupted = true
			cancel()
			jobs.mu.Unlock()
			return nil, err
		}
		snapshot := jobs.snapshotLocked()
		jobs.mu.Unlock()
		go r.runMigration(ctx, jobs, indices, ids)
		return snapshot, nil
	}

	// Retry only explicitly selected FAILED/SKIPPED items, keeping the original job
	// and its reviewed destination map. Already migrated items are never reopened.
	if indices, ids, ok := retryableMigrationSelection(jobs.job, items); ok {
		type previousItemState struct {
			index int
			state model.MigrationItemState
			err   *string
		}
		previous := make([]previousItemState, 0, len(indices))
		oldDone, oldFailed := jobs.job.Done, jobs.job.Failed
		oldRunning, oldCancelled, oldFinishedAt := jobs.job.Running, jobs.job.Cancelled, jobs.job.FinishedAt
		oldInterrupted := jobs.interrupted
		for _, index := range indices {
			item := jobs.job.Items[index]
			previous = append(previous, previousItemState{index: index, state: item.State, err: item.Error})
			if item.State == model.MigrationItemStateFailed && jobs.job.Failed > 0 { jobs.job.Failed-- }
			if jobs.job.Done > 0 { jobs.job.Done-- }
			item.State, item.Error = model.MigrationItemStatePending, nil
		}
		jobs.job.Running = true
		jobs.job.Cancelled = false
		jobs.job.FinishedAt = nil
		jobs.interrupted = false
		if err := jobs.persistLocked(); err != nil {
			for _, old := range previous {
				item := jobs.job.Items[old.index]
				item.State, item.Error = old.state, old.err
			}
			jobs.job.Done, jobs.job.Failed = oldDone, oldFailed
			jobs.job.Running, jobs.job.Cancelled, jobs.job.FinishedAt = oldRunning, oldCancelled, oldFinishedAt
			jobs.interrupted = oldInterrupted
			jobs.mu.Unlock()
			return nil, err
		}
		ctx, cancel := context.WithCancel(context.Background())
		jobs.cancel, jobs.cancelItem, jobs.activeMediaID = cancel, nil, ""
		snapshot := jobs.snapshotLocked()
		jobs.mu.Unlock()
		go r.runMigration(ctx, jobs, indices, ids)
		return snapshot, nil
	}

	oldJob, oldSeq, oldInterrupted := jobs.job, jobs.seq, jobs.interrupted
	jobs.seq++
	job := &model.MigrationJob{ID: strconv.Itoa(jobs.seq), Running: true, Total: int32(len(items)), StartedAt: time.Now()}
	indices := make([]int, 0, len(items))
	ids := make([]int64, 0, len(items))
	for i, input := range items {
		if input == nil {
			jobs.job, jobs.seq = oldJob, oldSeq
			jobs.mu.Unlock()
			return nil, errors.New("migration item is required")
		}
		id, err := parseID(input.MediaID)
		if err != nil {
			jobs.job, jobs.seq = oldJob, oldSeq
			jobs.mu.Unlock()
			return nil, err
		}
		indices, ids = append(indices, i), append(ids, id)
		job.Items = append(job.Items, &model.MigrationItem{
			MediaID: input.MediaID, State: model.MigrationItemStatePending,
			ToExtensionID: input.ToExtensionID, ToExternalID: input.ToExternalID,
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	jobs.job, jobs.cancel, jobs.interrupted = job, cancel, false
	if err := jobs.persistLocked(); err != nil {
		jobs.job, jobs.seq, jobs.interrupted = oldJob, oldSeq, oldInterrupted
		cancel()
		jobs.mu.Unlock()
		return nil, err
	}
	snapshot := jobs.snapshotLocked()
	jobs.mu.Unlock()
	go r.runMigration(ctx, jobs, indices, ids)
	return snapshot, nil
}

func (r *Resolver) runMigration(ctx context.Context, jobs *migrations, indices []int, ids []int64) {
	defer func() {
		jobs.mu.Lock()
		if jobs.job != nil {
			now := time.Now()
			jobs.job.Running = false
			jobs.job.FinishedAt = &now
			jobs.cancelItem = nil
			jobs.activeMediaID = ""
			jobs.interrupted = false
			for _, index := range indices {
				if index >= 0 && index < len(jobs.job.Items) {
					item := jobs.job.Items[index]
					if item.State == model.MigrationItemStatePending {
						item.State = model.MigrationItemStateSkipped
						jobs.job.Done++
					}
				}
			}
			if jobs.cancel != nil { jobs.cancel() }
			if err := jobs.persistLocked(); err != nil { slog.Error("persist completed migration job", "error", err) }
		}
		jobs.mu.Unlock()
	}()

	for position, id := range ids {
		if ctx.Err() != nil { return }
		index := indices[position]
		itemCtx, cancelItem := context.WithTimeout(ctx, migrationTimeout)

		jobs.mu.Lock()
		if jobs.job == nil || index >= len(jobs.job.Items) {
			jobs.mu.Unlock()
			cancelItem()
			return
		}
		item := jobs.job.Items[index]
		if item.State == model.MigrationItemStateSkipped || item.State == model.MigrationItemStateMigrated || item.State == model.MigrationItemStateFailed {
			jobs.mu.Unlock()
			cancelItem()
			continue
		}
		item.State = model.MigrationItemStateMigrating
		jobs.activeMediaID, jobs.cancelItem = item.MediaID, cancelItem
		to, toExt := item.ToExternalID, item.ToExtensionID
		if err := jobs.persistLocked(); err != nil {
			msg := "could not persist migration progress: " + err.Error()
			item.State, item.Error = model.MigrationItemStateFailed, &msg
			jobs.job.Done++
			jobs.job.Failed++
			jobs.activeMediaID, jobs.cancelItem = "", nil
			slog.Error("persist migration start", "media_id", item.MediaID, "error", err)
			_ = jobs.persistLocked()
			jobs.mu.Unlock()
			cancelItem()
			continue
		}
		jobs.mu.Unlock()

		var fromExt, fromExternal, title string
		if old, err := r.Q.GetMedia(itemCtx, id); err == nil {
			title, fromExternal = old.Title, old.ExternalID
			if old.ExtensionID.Valid { fromExt = strconv.FormatInt(old.ExtensionID.Int64, 10) }
		}

		migrated, err := jobs.migrate(itemCtx, id, toExt, to)
		itemCtxErr := itemCtx.Err()
		cancelItem()

		jobs.mu.Lock()
		if jobs.activeMediaID == item.MediaID {
			jobs.activeMediaID, jobs.cancelItem = "", nil
		}
		item.Title = title
		if fromExt != "" { item.FromExtensionID = &fromExt }
		if fromExternal != "" { item.FromExternalID = &fromExternal }
		switch {
		case err == nil:
			newID := strconv.FormatInt(migrated.ID, 10)
			item.State, item.NewMediaID, item.Error = model.MigrationItemStateMigrated, &newID, nil
			if migrated.ExtensionID.Valid {
				extID := strconv.FormatInt(migrated.ExtensionID.Int64, 10)
				item.ToExtensionID = extID
			}
		case ctx.Err() != nil || errors.Is(itemCtxErr, context.Canceled):
			msg := "the title was cancelled and kept on its previous source"
			item.State, item.Error = model.MigrationItemStateSkipped, &msg
		default:
			msg := err.Error()
			if errors.Is(err, context.DeadlineExceeded) { msg = "the new source took longer than " + migrationTimeout.String() + " to answer" }
			item.State, item.Error = model.MigrationItemStateFailed, &msg
			jobs.job.Failed++
		}
		jobs.job.Done++
		if err := jobs.persistLocked(); err != nil {
			slog.Error("persist migration item result", "media_id", item.MediaID, "error", err)
		}
		jobs.mu.Unlock()
	}
}

// cancelMigrationItem stops only the requested title. A pending item is
// skipped immediately; an active item gets its own context cancelled. The
// parent job context remains live so subsequent items can continue.
func (r *Resolver) cancelMigrationItem(mediaID string) *model.MigrationJob {
	jobs := r.migrationJobs()
	jobs.mu.Lock()
	if jobs.job != nil && jobs.job.Running {
		for _, item := range jobs.job.Items {
			if item.MediaID != mediaID { continue }
			switch item.State {
			case model.MigrationItemStatePending:
				msg := "cancelled individually before migration"
				item.State, item.Error = model.MigrationItemStateSkipped, &msg
				jobs.job.Done++
			case model.MigrationItemStateMigrating:
				if jobs.activeMediaID == mediaID && jobs.cancelItem != nil { jobs.cancelItem() }
			}
			break
		}
		if err := jobs.persistLocked(); err != nil { slog.Error("persist individual migration cancellation", "media_id", mediaID, "error", err) }
	}
	jobs.mu.Unlock()
	return jobs.snapshot()
}

func (r *Resolver) cancelMigration() *model.MigrationJob {
	jobs := r.migrationJobs()
	jobs.mu.Lock()
	if jobs.cancel != nil && jobs.job != nil && jobs.job.Running {
		jobs.job.Cancelled = true
		jobs.cancel()
		if err := jobs.persistLocked(); err != nil { slog.Error("persist migration cancellation", "error", err) }
	}
	jobs.mu.Unlock()
	return jobs.snapshot()
}
