package graph

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"sync"
	"time"

	"tsunagu/backend/internal/api/graph/model"
	"tsunagu/backend/internal/auth"
	"tsunagu/backend/internal/automation"
	"tsunagu/backend/internal/config"
	"tsunagu/backend/internal/contentfilter"
	"tsunagu/backend/internal/db/sqlcgen"
	"tsunagu/backend/internal/download"
	"tsunagu/backend/internal/flaresolverr"
	"tsunagu/backend/internal/localsource"
	"tsunagu/backend/internal/metadata"
	"tsunagu/backend/internal/mokusync"
	"tsunagu/backend/internal/sandbox"
	sandboxv1 "tsunagu/backend/internal/sandbox/gen/sandbox/v1"
	"tsunagu/backend/internal/streamresolve"
	syncpkg "tsunagu/backend/internal/sync"
	"tsunagu/backend/internal/titles"
	"tsunagu/backend/internal/tracker"
	"tsunagu/backend/internal/webui"
)

type Resolver struct {
	Sy  *syncpkg.Syncer
	Sc  *sandbox.SupervisedClient
	Dm  *download.Manager
	Ls  *localsource.Scanner
	Tk  *tracker.Manager
	Md  *metadata.Manager
	Sr  *streamresolve.Resolver
	Q   *sqlcgen.Queries
	DB  *sql.DB
	Fs  *flaresolverr.Manager
	Cfg *config.Store
	Cf  *contentfilter.Manager
	Au  *automation.Manager
	Am  *auth.Manager
	Ms  *mokusync.Engine
	Wu  *webui.Manager
	// Sv picks which of a title's sources serves a chapter, falling back when one can't.
	Sv *titles.Serving

	migrationsOnce      sync.Once
	migrationsState     *migrations
	downloadsMovesOnce  sync.Once
	downloadsMovesState *downloadsMoves
	MediaDir            string
	Name                string
	Version             string
	BuildTime           string

	storageInfoMu      sync.Mutex
	storageInfoCache   *model.StorageInfo
	storageInfoCacheAt time.Time

	extensionVariantsMu        sync.Mutex
	extensionVariantsAttempted map[int64]struct{}
}

func logExtensionPerf(operation, stage string, started time.Time, err error) {
	status := "success"
	if err != nil {
		status = "error"
	}
	log.Printf("extension_perf operation=%s stage=%s duration_ms=%d status=%s",
		operation, stage, time.Since(started).Milliseconds(), status)
}

func (r *Resolver) validateChapterMedia(ctx context.Context, mediaID, chapterID int64) (sqlcgen.Chapter, error) {
	ch, err := r.Q.GetChapter(ctx, chapterID)
	if err != nil {
		return ch, fmt.Errorf("chapter %d: %w", chapterID, err)
	}
	if ch.MediaID != mediaID {
		return ch, fmt.Errorf("chapter %d does not belong to media %d", chapterID, mediaID)
	}
	return ch, nil
}

func (r *Resolver) persistSupportsLatest(ctx context.Context, ext sqlcgen.Extension, loaded *sandboxv1.ExtensionList) sqlcgen.Extension {
	if len(loaded.GetExtensions()) == 0 {
		return ext
	}
	return r.Sy.PersistExtensionVariants(ctx, ext, loaded.GetExtensions())
}

func groupLoadedExtensionsByRuntimeID(loaded []*sandboxv1.Extension) map[string][]*sandboxv1.Extension {
	grouped := make(map[string][]*sandboxv1.Extension)
	for _, item := range loaded {
		if item == nil || item.GetId() == "" || item.GetSourceId() == 0 {
			continue
		}
		grouped[item.GetId()] = append(grouped[item.GetId()], item)
	}
	return grouped
}

// markExtensionVariantsAttempted records that this process already loaded the
// extension into the sandbox runtime. A persisted catalog alone is not enough:
// after a backend restart the JAR still has to be loaded into the new sandbox.
func (r *Resolver) markExtensionVariantsAttempted(extensionID int64) {
	r.MarkExtensionVariantsAttempted([]int64{extensionID})
}

// MarkExtensionVariantsAttempted reserves a batch before startup loading begins,
// so InstalledExtensions won't issue the same sandbox load concurrently.
func (r *Resolver) MarkExtensionVariantsAttempted(extensionIDs []int64) {
	if len(extensionIDs) == 0 {
		return
	}
	r.extensionVariantsMu.Lock()
	defer r.extensionVariantsMu.Unlock()
	if r.extensionVariantsAttempted == nil {
		r.extensionVariantsAttempted = make(map[int64]struct{}, len(extensionIDs))
	}
	for _, id := range extensionIDs {
		r.extensionVariantsAttempted[id] = struct{}{}
	}
}

// ClearExtensionVariantsAttempted allows a later InstalledExtensions query to retry
// when the background startup load fails.
func (r *Resolver) ClearExtensionVariantsAttempted(extensionIDs []int64) {
	r.extensionVariantsMu.Lock()
	defer r.extensionVariantsMu.Unlock()
	for _, id := range extensionIDs {
		delete(r.extensionVariantsAttempted, id)
	}
}

func (r *Resolver) loadInstalledExtensionVariants(ctx context.Context, client *sandbox.Client, exts []sqlcgen.Extension) error {
	r.extensionVariantsMu.Lock()
	if r.extensionVariantsAttempted == nil {
		r.extensionVariantsAttempted = make(map[int64]struct{}, len(exts))
	}

	loadable := make([]sqlcgen.Extension, 0, len(exts))
	requests := make([]*sandboxv1.ExtensionToLoad, 0, len(exts))
	for _, ext := range exts {
		if _, attempted := r.extensionVariantsAttempted[ext.ID]; attempted {
			continue
		}
		// Reserve before releasing the lock; concurrent requests won't duplicate
		// this extension load while the gRPC call is in progress.
		r.extensionVariantsAttempted[ext.ID] = struct{}{}
		if !ext.JarPath.Valid || ext.JarPath.String == "" {
			continue
		}
		loadable = append(loadable, ext)
		requests = append(requests, &sandboxv1.ExtensionToLoad{
			ExtensionId: runtimeExtensionBaseID(ext),
			JarPath:     ext.JarPath.String,
			ContentType: sandbox.ContentTypeToProto(ext.ContentType),
			Lang:        ext.Lang,
		})
	}
	r.extensionVariantsMu.Unlock()

	if len(requests) == 0 {
		return nil
	}

	loaded, err := client.LoadExtensions(ctx, requests)
	if err != nil {
		// A failed batch should be retryable on the next Browse visit.
		ids := make([]int64, 0, len(loadable))
		for _, ext := range loadable {
			ids = append(ids, ext.ID)
		}
		r.ClearExtensionVariantsAttempted(ids)
		return err
	}
	byRuntimeID := groupLoadedExtensionsByRuntimeID(loaded.GetExtensions())
	for _, ext := range loadable {
		items := byRuntimeID[runtimeExtensionBaseID(ext)]
		if len(items) == 0 {
			continue
		}
		r.persistSupportsLatest(ctx, ext, &sandboxv1.ExtensionList{Extensions: items})
	}
	return nil
}

func (r *mutationResolver) refreshMediaFull(ctx context.Context, c *sandbox.Client, id int64, syncChapters bool) (sqlcgen.Medium, error) {
	entry, err := r.Sy.RefreshMetadata(ctx, c, id, syncChapters)
	if err != nil {
		return sqlcgen.Medium{}, err
	}
	if enriched, mErr := r.Md.Refresh(ctx, id); mErr == nil {
		entry = enriched
	}
	r.Tk.SyncMediaProgress(ctx, id)
	if m, mErr := r.Q.GetMedia(ctx, id); mErr == nil {
		entry = m
	}
	return entry, nil
}

func (r *Resolver) serving() *titles.Serving {
	if r.Sv == nil {
		return titles.NewServing(r.Q)
	}
	return r.Sv
}
