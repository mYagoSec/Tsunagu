package graph

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"time"

	"tsunagu/backend/internal/api/graph/model"
	"tsunagu/backend/internal/db/sqlcgen"
)

func (r *Resolver) migrateOne(ctx context.Context, fromID int64, toExtensionID, toExternalID string) (sqlcgen.Medium, error) {
	ext, err := r.resolveExtension(ctx, toExtensionID)
	if err != nil {
		return sqlcgen.Medium{}, err
	}
	c, err := r.Sc.Ensure(ctx)
	if err != nil {
		return sqlcgen.Medium{}, err
	}

	m, err := r.Sy.AttachSource(ctx, c, fromID, ext.PackageName, toExternalID, true, false)
	if err != nil {
		return sqlcgen.Medium{}, err
	}

	if r.Md != nil {
		go r.Md.AutoEnrich(context.Background(), m.ID)
	}
	go r.Tk.SyncMediaProgress(context.Background(), m.ID)
	return m, nil
}

// migrationTimeout bounds one title: fetching its new source's details and chapters can hang on a slow site.
const migrationTimeout = 3 * time.Minute

type migrations struct {
	mu            sync.Mutex
	job           *model.MigrationJob
	cancel        context.CancelFunc
	cancelItem    context.CancelFunc
	activeMediaID string
	seq           int
	migrate       func(ctx context.Context, fromID int64, toExtensionID, toExternalID string) (sqlcgen.Medium, error)
}

var errMigrationRunning = errors.New("a migration is already running; wait for it or cancel it first")

func (r *Resolver) migrationJobs() *migrations {
	r.migrationsOnce.Do(func() { r.migrationsState = &migrations{migrate: r.migrateOne} })
	return r.migrationsState
}

func (m *migrations) snapshot() *model.MigrationJob {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.job == nil {
		return nil
	}
	cp := *m.job
	cp.Items = make([]*model.MigrationItem, len(m.job.Items))
	for i, it := range m.job.Items {
		c := *it
		cp.Items[i] = &c
	}
	return &cp
}

func (r *Resolver) startMigration(items []*model.MigrationItemInput) (*model.MigrationJob, error) {
	if len(items) == 0 {
		return nil, errors.New("nothing to migrate")
	}
	jobs := r.migrationJobs()
	jobs.mu.Lock()
	if jobs.job != nil && jobs.job.Running {
		jobs.mu.Unlock()
		return nil, errMigrationRunning
	}
	jobs.seq++
	job := &model.MigrationJob{
		ID:        strconv.Itoa(jobs.seq),
		Running:   true,
		Total:     int32(len(items)),
		StartedAt: time.Now(),
	}
	ids := make([]int64, len(items))
	for i, in := range items {
		id, err := parseID(in.MediaID)
		if err != nil {
			jobs.mu.Unlock()
			return nil, err
		}
		ids[i] = id
		job.Items = append(job.Items, &model.MigrationItem{
			MediaID:       in.MediaID,
			State:         model.MigrationItemStatePending,
			ToExtensionID: in.ToExtensionID,
			ToExternalID:  in.ToExternalID,
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	jobs.job, jobs.cancel = job, cancel
	jobs.mu.Unlock()

	go r.runMigration(ctx, jobs, ids)
	return jobs.snapshot(), nil
}

func (r *Resolver) runMigration(ctx context.Context, jobs *migrations, ids []int64) {
	defer func() {
		jobs.mu.Lock()
		now := time.Now()
		jobs.job.Running = false
		jobs.job.FinishedAt = &now
		jobs.cancelItem = nil
		jobs.activeMediaID = ""
		for _, it := range jobs.job.Items {
			if it.State == model.MigrationItemStatePending {
				it.State = model.MigrationItemStateSkipped
			}
		}
		jobs.cancel()
		jobs.mu.Unlock()
	}()

	for i, id := range ids {
		if ctx.Err() != nil {
			return
		}
		// Prepare the per-title context before exposing MIGRATING so a cancel
		// request can never observe an active item without a cancel function.
		itemCtx, cancelItem := context.WithTimeout(ctx, migrationTimeout)
		jobs.mu.Lock()
		item := jobs.job.Items[i]
		if item.State == model.MigrationItemStateSkipped {
			jobs.mu.Unlock()
			cancelItem()
			continue
		}
		item.State = model.MigrationItemStateMigrating
		jobs.activeMediaID = item.MediaID
		jobs.cancelItem = cancelItem
		to, toExt := item.ToExternalID, item.ToExtensionID
		jobs.mu.Unlock()

		// The old title's source, for apps that key per-title settings by it.
		var fromExt, fromExternal, title string
		if old, err := r.Q.GetMedia(itemCtx, id); err == nil {
			title, fromExternal = old.Title, old.ExternalID
			if old.ExtensionID.Valid {
				fromExt = strconv.FormatInt(old.ExtensionID.Int64, 10)
			}
		}

		m, err := jobs.migrate(itemCtx, id, toExt, to)
		itemCtxErr := itemCtx.Err()
		cancelItem()

		jobs.mu.Lock()
		if jobs.activeMediaID == item.MediaID {
			jobs.activeMediaID = ""
			jobs.cancelItem = nil
		}
		item.Title = title
		if fromExt != "" {
			item.FromExtensionID = &fromExt
		}
		if fromExternal != "" {
			item.FromExternalID = &fromExternal
		}
		switch {
		case err == nil:
			newID := strconv.FormatInt(m.ID, 10)
			item.State, item.NewMediaID = model.MigrationItemStateMigrated, &newID
			if m.ExtensionID.Valid {
				ext := strconv.FormatInt(m.ExtensionID.Int64, 10)
				item.ToExtensionID = ext
			}
		case ctx.Err() != nil || errors.Is(itemCtxErr, context.Canceled):
			msg := "the title was cancelled and kept on its previous source"
			item.State, item.Error = model.MigrationItemStateSkipped, &msg
		default:
			msg := err.Error()
			if errors.Is(err, context.DeadlineExceeded) {
				msg = "the new source took longer than " + migrationTimeout.String() + " to answer"
			}
			item.State, item.Error = model.MigrationItemStateFailed, &msg
			jobs.job.Failed++
		}
		jobs.job.Done++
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
			if item.MediaID != mediaID {
				continue
			}
			switch item.State {
			case model.MigrationItemStatePending:
				msg := "cancelled individually before migration"
				item.State, item.Error = model.MigrationItemStateSkipped, &msg
				jobs.job.Done++
			case model.MigrationItemStateMigrating:
				if jobs.activeMediaID == mediaID && jobs.cancelItem != nil {
					jobs.cancelItem()
				}
			}
			break
		}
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
	}
	jobs.mu.Unlock()
	return jobs.snapshot()
}
