package rest

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"tsunagu/backend/internal/db/sqlcgen"
	"tsunagu/backend/internal/image"
	"tsunagu/backend/internal/netguard"
	"tsunagu/backend/internal/sandbox"
)

type coverCandidate struct {
	kind string
	url  string
}

// publicCoverCandidates rejects local/private targets before either the direct
// HTTP client or an extension sandbox can try to fetch them.
func publicCoverCandidates(candidates []coverCandidate) []coverCandidate {
	filtered := make([]coverCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		parsed, ok := publicHTTPURL(candidate.url)
		if !ok {
			continue
		}
		candidate.url = parsed.String()
		filtered = append(filtered, candidate)
	}
	return filtered
}

func logCoverCandidatePerf(mediaID int64, candidate coverCandidate, elapsed time.Duration, err error) {
	if err == nil && elapsed < 100*time.Millisecond {
		return
	}
	scheme, host := "", ""
	if parsed, parseErr := url.Parse(candidate.url); parseErr == nil {
		scheme = strings.ToLower(parsed.Scheme)
		host = strings.ToLower(parsed.Hostname())
	}
	status := "success"
	if err != nil {
		status = "error"
	}
	log.Printf("cover_candidate_perf media_id=%d candidate=%s scheme=%s host=%s duration_ms=%d status=%s",
		mediaID, candidate.kind, scheme, host, elapsed.Milliseconds(), status)
}


func logCoverSourcePerf(mediaID int64, source, status string, started time.Time) {
	log.Printf("cover_source_perf media_id=%d source=%s status=%s duration_ms=%d",
		mediaID, source, status, time.Since(started).Milliseconds())
}

type coverRequestLock struct {
	mu   sync.Mutex
	refs int
}

type coverSourceSnapshot struct {
	override      string
	coverPath     string
	metadataCover string
}

type CoverProxyHandler struct {
	Q             *sqlcgen.Queries
	DB            *sql.DB
	CoverCacheDir string
	Sc            *sandbox.SupervisedClient

	failMu sync.Mutex
	failed map[string]time.Time // covers that just failed, by entry and candidate URLs

	lockMu     sync.Mutex
	coverLocks map[int64]*coverRequestLock
}

// lockCover coalesces same-title proxy work. It prevents two requests for
// different cover revisions from racing while writing the same cache filename.
func (h *CoverProxyHandler) lockCover(mediaID int64) func() {
	h.lockMu.Lock()
	if h.coverLocks == nil {
		h.coverLocks = make(map[int64]*coverRequestLock)
	}
	lock := h.coverLocks[mediaID]
	if lock == nil {
		lock = &coverRequestLock{}
		h.coverLocks[mediaID] = lock
	}
	lock.refs++
	h.lockMu.Unlock()

	lock.mu.Lock()
	return func() {
		lock.mu.Unlock()
		h.lockMu.Lock()
		lock.refs--
		if lock.refs == 0 {
			delete(h.coverLocks, mediaID)
		}
		h.lockMu.Unlock()
	}
}

const updateCoverLocalPathIfUnchangedSQL = `UPDATE media
SET cover_local_path = ?
WHERE id = ?
  AND COALESCE(cover_override, '') = ?
  AND COALESCE(cover_path, '') = ?
  AND COALESCE((
      SELECT cover_url
      FROM metadata_links
      WHERE metadata_links.media_id = media.id
        AND cover_url IS NOT NULL AND cover_url != ''
      ORDER BY confidence DESC
      LIMIT 1
  ), '') = ?`

func updateCoverLocalPathIfUnchanged(
	ctx context.Context,
	db *sql.DB,
	mediaID int64,
	localPath string,
	snapshot coverSourceSnapshot,
) (bool, error) {
	if db == nil {
		return false, errors.New("cover cache database is unavailable")
	}
	result, err := db.ExecContext(ctx, updateCoverLocalPathIfUnchangedSQL,
		localPath, mediaID, snapshot.override, snapshot.coverPath, snapshot.metadataCover)
	if err != nil {
		return false, fmt.Errorf("persist cover cache path: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("check persisted cover cache path: %w", err)
	}
	return rows == 1, nil
}

// A failed cover is not fetched again for a while, so a grid of dead covers doesn't refetch on every render.
const coverRetryAfter = 10 * time.Minute

func (h *CoverProxyHandler) recentlyFailed(key string) bool {
	h.failMu.Lock()
	defer h.failMu.Unlock()
	at, ok := h.failed[key]
	return ok && time.Since(at) < coverRetryAfter
}

func (h *CoverProxyHandler) markFailed(key string) {
	h.failMu.Lock()
	defer h.failMu.Unlock()
	if h.failed == nil {
		h.failed = map[string]time.Time{}
	}
	for k, at := range h.failed {
		if time.Since(at) >= coverRetryAfter {
			delete(h.failed, k)
		}
	}
	h.failed[key] = time.Now()
}

func (h *CoverProxyHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	idStr := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/proxy/cover/"), "/")
	if idStr == "" {
		http.Error(w, "expected /proxy/cover/{libraryEntryId}", http.StatusBadRequest)
		return
	}

	entryID, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "invalid library entry id", http.StatusBadRequest)
		return
	}

	// Serialize same-title requests before reading source metadata so cache writes
	// for different cover revisions cannot overwrite one another.
	unlockCover := h.lockCover(entryID)
	defer unlockCover()

	ctx := r.Context()

	// "original" skips cover_override so the picker can show and restore the source's cover; it shares the entry id, so it needs its own cache slot.
	original := r.URL.Query().Get("source") == "original"

	entry, err := h.Q.GetMedia(ctx, entryID)
	if err != nil {
		http.Error(w, "library entry not found", http.StatusNotFound)
		return
	}

	if !original && entry.CoverLocalPath.Valid && entry.CoverLocalPath.String != "" {
		if serveCover(w, entry.CoverLocalPath.String) {
			logCoverSourcePerf(entryID, "cover_local_path", "cache_hit", started)
			return
		}
	}

	var candidates []coverCandidate
	if !original && entry.CoverOverride.Valid && entry.CoverOverride.String != "" {
		candidates = append(candidates, coverCandidate{kind: "cover_override", url: entry.CoverOverride.String})
	}
	if entry.CoverPath.Valid && entry.CoverPath.String != "" {
		candidates = append(candidates, coverCandidate{kind: "media.cover_path", url: entry.CoverPath.String})
	}
	metadataCover := ""
	if mc, err := h.Q.GetMediaMetadataCover(ctx, entryID); err == nil && mc != "" {
		metadataCover = mc
		candidates = append(candidates, coverCandidate{kind: "metadata.cover_url", url: mc})
	}
	sourceSnapshot := coverSourceSnapshot{
		override:      entry.CoverOverride.String,
		coverPath:     entry.CoverPath.String,
		metadataCover: metadataCover,
	}
	if len(candidates) == 0 {
		logCoverSourcePerf(entryID, "none", "no_candidate", started)
		http.Error(w, "no cover available for this entry", http.StatusNotFound)
		return
	}
	candidates = publicCoverCandidates(candidates)
	if len(candidates) == 0 {
		logCoverSourcePerf(entryID, "none", "no_public_candidate", started)
		http.Error(w, "no public cover available for this entry", http.StatusNotFound)
		return
	}

	destName := strconv.FormatInt(entryID, 10)
	if original {
		destName += "-original"
	}
	if original {
		if p := freshCachedCover(h.CoverCacheDir, destName); p != "" && serveCover(w, p) {
			logCoverSourcePerf(entryID, "original_cache", "cache_hit", started)
			return
		}
	}
	candidateURLs := make([]string, len(candidates))
	for i, candidate := range candidates {
		candidateURLs[i] = candidate.url
	}
	failKey := destName + "\x00" + strings.Join(candidateURLs, "\x00")
	if h.recentlyFailed(failKey) {
		logCoverSourcePerf(entryID, "none", "recent_failure", started)
		http.Error(w, "fetching cover failed", http.StatusBadGateway)
		return
	}
	var localPath string
	var fetchErr error
	selectedSource := ""
	fetchMethod := "direct"
	sandboxCandidates := make([]coverCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		started := time.Now()
		localPath, fetchErr = image.DownloadToFileWith(publicImageClient, candidate.url, h.CoverCacheDir, destName)
		logCoverCandidatePerf(entryID, candidate, time.Since(started), fetchErr)
		if fetchErr == nil {
			selectedSource = candidate.kind
			break
		}
		// If netguard blocked the resolved destination (including DNS resolving
		// to a private IP), never retry the same target through the sandbox.
		if !errors.Is(fetchErr, netguard.ErrBlocked) {
			sandboxCandidates = append(sandboxCandidates, candidate)
		}
	}
	// Direct fetch skips the extension, so Cloudflare-gated public covers can
	// still fall back to the source's sandbox client.
	if localPath == "" && h.Sc != nil && entry.ExtensionID.Valid && len(sandboxCandidates) > 0 {
		if ext, extErr := h.Q.GetExtension(ctx, entry.ExtensionID.Int64); extErr == nil {
			for _, candidate := range sandboxCandidates {
				started := time.Now()
				p, sbErr := h.fetchViaSandbox(ctx, ext.PackageName, candidate.url, destName)
				logCoverCandidatePerf(entryID, candidate, time.Since(started), sbErr)
				if sbErr == nil {
					localPath = p
					selectedSource = candidate.kind
					fetchMethod = "sandbox"
					break
				}
				fetchErr = fmt.Errorf("%v; via extension: %w", fetchErr, sbErr)
			}
		}
	}
	if localPath == "" {
		logCoverSourcePerf(entryID, "none", "fetch_error", started)
		log.Printf("cover %d: %v", entryID, fetchErr)
		h.markFailed(failKey)
		http.Error(w, "fetching cover failed", http.StatusBadGateway)
		return
	}

	if !original {
		updated, persistErr := updateCoverLocalPathIfUnchanged(ctx, h.DB, entryID, localPath, sourceSnapshot)
		if persistErr != nil {
			log.Printf("cover %d: could not persist cached image path: %v", entryID, persistErr)
		} else if !updated {
			// A user override, source cover or metadata candidate changed while
			// the image was in flight. Serve this request, but do not attach stale
			// bytes to the title's current cover state.
			logCoverSourcePerf(entryID, selectedSource, "source_changed_not_cached", started)
		}
	}

	if !serveCover(w, localPath) {
		logCoverSourcePerf(entryID, selectedSource, "read_error", started)
		http.Error(w, "reading fetched cover failed", http.StatusInternalServerError)
		return
	}
	logCoverSourcePerf(entryID, selectedSource, "downloaded_"+fetchMethod, started)
}

func serveCover(w http.ResponseWriter, path string) bool {
	data, ct, ok := readCachedCover(path)
	if !ok {
		return false
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(data)
	return true
}

// freshCachedCover finds a cover saved under name in the last day; the source's own cover can change, so it isn't kept for good.
func freshCachedCover(dir, name string) string {
	matches, _ := filepath.Glob(filepath.Join(dir, name+".*"))
	for _, p := range matches {
		if fi, err := os.Stat(p); err == nil && time.Since(fi.ModTime()) < 24*time.Hour {
			return p
		}
	}
	return ""
}

func (h *CoverProxyHandler) fetchViaSandbox(ctx context.Context, packageName, url, destName string) (string, error) {
	client, err := h.Sc.Ensure(ctx)
	if err != nil {
		return "", err
	}
	img, err := client.GetImageBytes(ctx, packageName, url)
	if err != nil {
		return "", err
	}
	return image.SaveBytesToFile(img.GetData(), img.GetContentType(), h.CoverCacheDir, destName)
}

type RemoteCoverProxyHandler struct {
	CoverCacheDir string

	pruneMu   sync.Mutex
	lastPrune time.Time
}

const (
	remoteImageFresh  = 7 * 24 * time.Hour
	remoteImageMaxAge = 30 * 24 * time.Hour
)

// maybePrune cleans the cache in the background at most once an hour.
func (h *RemoteCoverProxyHandler) maybePrune() {
	h.pruneMu.Lock()
	defer h.pruneMu.Unlock()
	if time.Since(h.lastPrune) < time.Hour {
		return
	}
	h.lastPrune = time.Now()
	go func() {
		if n, err := image.PruneDir(h.CoverCacheDir, remoteImageMaxAge); err != nil {
			log.Printf("image cache: prune: %v", err)
		} else if n > 0 {
			log.Printf("image cache: removed %d images not fetched in %s", n, remoteImageMaxAge)
		}
	}()
}

func (h *RemoteCoverProxyHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	for _, pre := range []string{"/proxy/cover/remote/", "/proxy/img/"} {
		p = strings.TrimPrefix(p, pre)
	}
	encoded := strings.TrimSuffix(p, "/")
	if encoded == "" {
		http.Error(w, "expected /proxy/img/{base64Url}", http.StatusBadRequest)
		return
	}

	raw, err := base64.URLEncoding.DecodeString(encoded)
	if err != nil {
		http.Error(w, "invalid encoded url", http.StatusBadRequest)
		return
	}
	upstreamURL := string(raw)

	if _, ok := publicHTTPURL(upstreamURL); !ok {
		http.Error(w, "image url rejected", http.StatusBadRequest)
		return
	}

	// Hashed to stay under the 255-byte file name limit.
	sum := sha256.Sum256([]byte(upstreamURL))
	destName := hex.EncodeToString(sum[:])
	h.maybePrune()
	localPath, fresh := image.Cached(h.CoverCacheDir, destName, remoteImageFresh)
	if !fresh {
		var err error
		localPath, err = image.DownloadToFileWith(publicImageClient, upstreamURL, h.CoverCacheDir, destName)
		if err != nil {
			// A stale copy beats nothing when the source is down.
			if stale, ok := image.Cached(h.CoverCacheDir, destName, remoteImageMaxAge); ok {
				localPath = stale
			} else {
				http.Error(w, "fetching cover failed", http.StatusBadGateway)
				return
			}
		}
	}

	data, ct, ok := readCachedCover(localPath)
	if !ok {
		http.Error(w, "reading fetched cover failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(data)
}

func readCachedCover(path string) ([]byte, string, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, "", false
	}
	if image.IsWebPage(b) {
		return nil, "", false
	}
	var contentType string
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		contentType = "image/png"
	case ".webp":
		contentType = "image/webp"
	case ".gif":
		contentType = "image/gif"
	default:
		contentType = "image/jpeg"
	}
	return b, contentType, true
}

// publicImageClient fetches /proxy/img targets, which any caller can name.
var publicImageClient = &http.Client{Timeout: 15 * time.Second, Transport: netguard.Transport(nil)}
