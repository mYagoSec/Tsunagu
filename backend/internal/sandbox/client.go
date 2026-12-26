package sandbox

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	sandboxv1 "tsunagu/backend/internal/sandbox/gen/sandbox/v1"

	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
)

// must exceed the sandbox's own 100s OkHttp call timeout
const defaultCallTimeout = 110 * time.Second

const maxImageBytes = 64 << 20

func ContentTypeToProto(s string) sandboxv1.ContentType {
	switch s {
	case "manga":
		return sandboxv1.ContentType_MANGA
	case "novel":
		return sandboxv1.ContentType_NOVEL
	case "anime":
		return sandboxv1.ContentType_ANIME
	default:
		return sandboxv1.ContentType_CONTENT_TYPE_UNSPECIFIED
	}
}

// ExtensionLoadResolver maps a requested runtime ID (without its optional source
// suffix) to its canonical runtime ID and, when needed, a cached artifact to install.
type ExtensionLoadResolver func(context.Context, string) (string, *sandboxv1.ExtensionToLoad, error)

// ExtensionLoadedObserver receives metadata returned by a successful first-use load.
type ExtensionLoadedObserver func(context.Context, string, *sandboxv1.ExtensionList)

type Client struct {
	conn        *grpc.ClientConn
	rpc         sandboxv1.ExtensionServiceClient
	callTimeout time.Duration

	extensionLoadMu       sync.RWMutex
	extensionLoadResolver ExtensionLoadResolver
	extensionLoaded       ExtensionLoadedObserver
	extensionLoadCache    map[string]string
	extensionLoadAliases  map[string]map[string]struct{}
	extensionLoadLocks    map[string]*sync.Mutex
	extensionLoadGroup    singleflight.Group
}

func NewClient(addr, token string) (*Client, error) {
	opts := []grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:                20 * time.Second,
			Timeout:             5 * time.Second,
			PermitWithoutStream: true,
		}),
		grpc.WithDefaultServiceConfig(`{"loadBalancingConfig": [{"round_robin":{}}]}`),
		// Long-strip pages routinely exceed gRPC's 4MB default.
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(maxImageBytes)),
	}
	if token != "" {
		opts = append(opts, grpc.WithPerRPCCredentials(bearerToken(token)))
	}
	conn, err := grpc.NewClient(addr, opts...)
	if err != nil {
		return nil, fmt.Errorf("dial sandbox at %s: %w", addr, err)
	}
	return &Client{
		conn:        conn,
		rpc:         sandboxv1.NewExtensionServiceClient(conn),
		callTimeout: defaultCallTimeout,
	}, nil
}

func (c *Client) Close() error {
	return c.conn.Close()
}


// setExtensionLoadHooks is called by SupervisedClient before exposing a new
// connection. A new Client is created for every sandbox process, so this cache
// never claims that an extension survived a JVM restart.
func (c *Client) setExtensionLoadHooks(resolve ExtensionLoadResolver, loaded ExtensionLoadedObserver) {
	c.extensionLoadMu.Lock()
	c.extensionLoadResolver = resolve
	c.extensionLoaded = loaded
	if c.extensionLoadCache == nil {
		c.extensionLoadCache = make(map[string]string)
	}
	if c.extensionLoadAliases == nil {
		c.extensionLoadAliases = make(map[string]map[string]struct{})
	}
	c.extensionLoadMu.Unlock()
}

func splitRuntimeExtensionID(extensionID string) (string, string) {
	separator := strings.LastIndex(extensionID, "@")
	if separator <= 0 || separator == len(extensionID)-1 {
		return extensionID, ""
	}
	sourceID, err := strconv.ParseInt(extensionID[separator+1:], 10, 64)
	if err != nil || sourceID <= 0 {
		return extensionID, ""
	}
	return extensionID[:separator], extensionID[separator:]
}

// ContainsLoadedExtension reports whether a LoadExtensions response contains at
// least one usable source variant for the requested local runtime ID.
func ContainsLoadedExtension(loaded *sandboxv1.ExtensionList, runtimeID string) bool {
	baseID, _ := splitRuntimeExtensionID(runtimeID)
	if loaded == nil || baseID == "" {
		return false
	}
	for _, extension := range loaded.GetExtensions() {
		if extension == nil || extension.GetId() != baseID {
			continue
		}
		// Novel plugins are JavaScript sources, not Tachiyomi catalogue sources.
		// They legitimately expose sourceId=0; APK/JAR sources must still expose
		// a positive source ID before the sandbox load is considered usable.
		if extension.GetSourceId() > 0 ||
			(extension.GetSourceId() == 0 && extension.GetContentType() == sandboxv1.ContentType_NOVEL) {
			return true
		}
	}
	return false
}

func (c *Client) rememberExtensionLoaded(requestedID, canonicalID string) {
	requestedBase, _ := splitRuntimeExtensionID(requestedID)
	canonicalBase, _ := splitRuntimeExtensionID(canonicalID)
	if requestedBase == "" || canonicalBase == "" {
		return
	}
	c.extensionLoadMu.Lock()
	defer c.extensionLoadMu.Unlock()
	if c.extensionLoadCache == nil {
		c.extensionLoadCache = make(map[string]string)
	}
	if c.extensionLoadAliases == nil {
		c.extensionLoadAliases = make(map[string]map[string]struct{})
	}
	c.extensionLoadCache[requestedBase] = canonicalBase
	c.extensionLoadCache[canonicalBase] = canonicalBase
	aliases := c.extensionLoadAliases[canonicalBase]
	if aliases == nil {
		aliases = make(map[string]struct{})
		c.extensionLoadAliases[canonicalBase] = aliases
	}
	aliases[requestedBase] = struct{}{}
	aliases[canonicalBase] = struct{}{}
}


func (c *Client) extensionLoadLock(runtimeID string) *sync.Mutex {
	c.extensionLoadMu.Lock()
	defer c.extensionLoadMu.Unlock()
	if c.extensionLoadLocks == nil {
		c.extensionLoadLocks = make(map[string]*sync.Mutex)
	}
	lock := c.extensionLoadLocks[runtimeID]
	if lock == nil {
		lock = &sync.Mutex{}
		c.extensionLoadLocks[runtimeID] = lock
	}
	return lock
}

// lockExtensionIDs keeps explicit installs and unloads ordered with lazy loads.
// Sorting prevents deadlocks if a future caller supplies a multi-extension batch.
func (c *Client) lockExtensionIDs(extensionIDs []string) func() {
	unique := make(map[string]struct{}, len(extensionIDs))
	for _, id := range extensionIDs {
		base, _ := splitRuntimeExtensionID(id)
		if base != "" {
			unique[base] = struct{}{}
		}
	}
	ids := make([]string, 0, len(unique))
	for id := range unique {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	locks := make([]*sync.Mutex, 0, len(ids))
	for _, id := range ids {
		locks = append(locks, c.extensionLoadLock(id))
	}
	for _, lock := range locks {
		lock.Lock()
	}
	return func() {
		for i := len(locks) - 1; i >= 0; i-- {
			locks[i].Unlock()
		}
	}
}

func (c *Client) forgetExtensionLoaded(extensionID string) {
	base, _ := splitRuntimeExtensionID(extensionID)
	c.extensionLoadMu.Lock()
	defer c.extensionLoadMu.Unlock()
	canonical := c.extensionLoadCache[base]
	if canonical == "" {
		canonical = base
	}
	for alias := range c.extensionLoadAliases[canonical] {
		delete(c.extensionLoadCache, alias)
	}
	delete(c.extensionLoadCache, base)
	delete(c.extensionLoadCache, canonical)
	delete(c.extensionLoadAliases, canonical)
}

// prepareExtension resolves legacy aliases and loads only the requested JAR.
// Calls for different language variants share the same base-extension load.
// Failed loads are deliberately not cached; the next request can retry.
func (c *Client) prepareExtension(ctx context.Context, extensionID string) (string, error) {
	requestedBase, sourceSuffix := splitRuntimeExtensionID(extensionID)
	c.extensionLoadMu.RLock()
	resolver := c.extensionLoadResolver
	cached := c.extensionLoadCache[requestedBase]
	c.extensionLoadMu.RUnlock()
	if resolver == nil {
		return extensionID, nil
	}
	if cached != "" {
		return cached + sourceSuffix, nil
	}

	result := c.extensionLoadGroup.DoChan(requestedBase, func() (any, error) {
		c.extensionLoadMu.RLock()
		cached := c.extensionLoadCache[requestedBase]
		observer := c.extensionLoaded
		c.extensionLoadMu.RUnlock()
		if cached != "" {
			return cached, nil
		}

		canonicalID, request, err := resolver(ctx, requestedBase)
		if err != nil {
			return nil, fmt.Errorf("resolve extension %q: %w", requestedBase, err)
		}
		canonicalBase, _ := splitRuntimeExtensionID(canonicalID)
		if canonicalBase == "" {
			return nil, fmt.Errorf("resolve extension %q: empty canonical runtime ID", requestedBase)
		}

		// Different historical aliases can resolve to the same row. Serialize by
		// canonical runtime ID, then re-check the cache and row after acquiring it.
		lock := c.extensionLoadLock(canonicalBase)
		lock.Lock()
		defer lock.Unlock()

		c.extensionLoadMu.RLock()
		cached = c.extensionLoadCache[requestedBase]
		if cached == "" {
			cached = c.extensionLoadCache[canonicalBase]
		}
		c.extensionLoadMu.RUnlock()
		if cached != "" {
			c.rememberExtensionLoaded(requestedBase, cached)
			return cached, nil
		}

		// The extension might have been updated while this request waited behind
		// an explicit install/unload. Re-resolve so we never install a stale JAR.
		canonicalID, request, err = resolver(ctx, requestedBase)
		if err != nil {
			return nil, fmt.Errorf("re-resolve extension %q: %w", requestedBase, err)
		}
		latestCanonicalBase, _ := splitRuntimeExtensionID(canonicalID)
		if latestCanonicalBase != canonicalBase {
			return nil, fmt.Errorf("extension %q changed runtime identity while loading", requestedBase)
		}
		if request != nil {
			if request.GetExtensionId() == "" {
				request.ExtensionId = canonicalBase
			}
			requestBase, _ := splitRuntimeExtensionID(request.GetExtensionId())
			if requestBase != canonicalBase {
				return nil, fmt.Errorf("resolve extension %q: load request ID %q does not match canonical ID %q", requestedBase, request.GetExtensionId(), canonicalBase)
			}
			if request.GetJarPath() != "" {
				loaded, loadErr := c.loadExtensionsRPC(ctx, []*sandboxv1.ExtensionToLoad{request})
				if loadErr != nil {
					return nil, fmt.Errorf("load extension %q on first use: %w", canonicalBase, loadErr)
				}
				if !ContainsLoadedExtension(loaded, canonicalBase) {
					return nil, fmt.Errorf("load extension %q on first use: sandbox returned no usable source variants", canonicalBase)
				}
				if observer != nil {
					observer(ctx, canonicalBase, loaded)
				}
			}
		}
		c.rememberExtensionLoaded(requestedBase, canonicalBase)
		return canonicalBase, nil
	})

	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case outcome := <-result:
		if outcome.Err != nil {
			return "", outcome.Err
		}
		canonicalBase, ok := outcome.Val.(string)
		if !ok || canonicalBase == "" {
			return "", fmt.Errorf("load extension %q: invalid single-flight result", requestedBase)
		}
		return canonicalBase + sourceSuffix, nil
	}
}


// usable reports whether the connection can still reach the sandbox.
func (c *Client) usable() bool {
	s := c.conn.GetState()
	return s != connectivity.Shutdown && s != connectivity.TransientFailure
}

func (c *Client) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, c.callTimeout)
}

func (c *Client) LoadExtensions(ctx context.Context, exts []*sandboxv1.ExtensionToLoad) (*sandboxv1.ExtensionList, error) {
	ids := make([]string, 0, len(exts))
	for _, extension := range exts {
		if extension != nil {
			ids = append(ids, extension.GetExtensionId())
		}
	}
	unlock := c.lockExtensionIDs(ids)
	defer unlock()

	loaded, err := c.loadExtensionsRPC(ctx, exts)
	if err != nil {
		return nil, err
	}
	for _, extension := range exts {
		if extension != nil && ContainsLoadedExtension(loaded, extension.GetExtensionId()) {
			c.rememberExtensionLoaded(extension.GetExtensionId(), extension.GetExtensionId())
		}
	}
	return loaded, nil
}

func (c *Client) loadExtensionsRPC(ctx context.Context, exts []*sandboxv1.ExtensionToLoad) (*sandboxv1.ExtensionList, error) {
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	return c.rpc.LoadExtensions(ctx, &sandboxv1.LoadExtensionsRequest{Extensions: exts})
}

func (c *Client) ListLoadedExtensions(ctx context.Context) (*sandboxv1.ExtensionList, error) {
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	return c.rpc.ListLoadedExtensions(ctx, &sandboxv1.Empty{})
}

func (c *Client) UnloadExtension(ctx context.Context, extensionID string) (*sandboxv1.Empty, error) {
	unlock := c.lockExtensionIDs([]string{extensionID})
	defer unlock()
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	response, err := c.rpc.UnloadExtension(ctx, &sandboxv1.ExtensionRequest{ExtensionId: extensionID})
	if err == nil {
		c.forgetExtensionLoaded(extensionID)
	}
	return response, err
}

func (c *Client) Search(ctx context.Context, extensionID, query string, page int32, filters []*sandboxv1.FilterNode) (*sandboxv1.SearchResponse, error) {
	extensionID, err := c.prepareExtension(ctx, extensionID)
	if err != nil {
		return nil, err
	}
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	return c.rpc.Search(ctx, &sandboxv1.SearchRequest{ExtensionId: extensionID, Query: query, Page: page, Filters: filters})
}

func (c *Client) GetDetails(ctx context.Context, extensionID, sourceEntryID string) (*sandboxv1.EntryDetails, error) {
	extensionID, err := c.prepareExtension(ctx, extensionID)
	if err != nil {
		return nil, err
	}
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	return c.rpc.GetDetails(ctx, &sandboxv1.EntryRequest{ExtensionId: extensionID, SourceEntryId: sourceEntryID})
}

func (c *Client) GetChapters(ctx context.Context, extensionID, sourceEntryID string) (*sandboxv1.ChapterList, error) {
	extensionID, err := c.prepareExtension(ctx, extensionID)
	if err != nil {
		return nil, err
	}
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	return c.rpc.GetChapters(ctx, &sandboxv1.EntryRequest{ExtensionId: extensionID, SourceEntryId: sourceEntryID})
}

func (c *Client) GetPages(ctx context.Context, extensionID, sourceEntryID, sourceChapterID string) (*sandboxv1.PageList, error) {
	extensionID, err := c.prepareExtension(ctx, extensionID)
	if err != nil {
		return nil, err
	}
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	return c.rpc.GetPages(ctx, &sandboxv1.ChapterRequest{
		ExtensionId:     extensionID,
		SourceEntryId:   sourceEntryID,
		SourceChapterId: sourceChapterID,
	})
}

func (c *Client) GetChapterText(ctx context.Context, extensionID, sourceEntryID, sourceChapterID string) (*sandboxv1.TextContent, error) {
	extensionID, err := c.prepareExtension(ctx, extensionID)
	if err != nil {
		return nil, err
	}
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	return c.rpc.GetChapterText(ctx, &sandboxv1.ChapterRequest{
		ExtensionId:     extensionID,
		SourceEntryId:   sourceEntryID,
		SourceChapterId: sourceChapterID,
	})
}

func (c *Client) GetEpisodes(ctx context.Context, extensionID, sourceEntryID string) (*sandboxv1.EpisodeList, error) {
	extensionID, err := c.prepareExtension(ctx, extensionID)
	if err != nil {
		return nil, err
	}
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	return c.rpc.GetEpisodes(ctx, &sandboxv1.EntryRequest{ExtensionId: extensionID, SourceEntryId: sourceEntryID})
}

func (c *Client) GetVideoStream(ctx context.Context, extensionID, sourceEntryID, sourceEpisodeID string) (*sandboxv1.StreamInfo, error) {
	extensionID, err := c.prepareExtension(ctx, extensionID)
	if err != nil {
		return nil, err
	}
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	return c.rpc.GetVideoStream(ctx, &sandboxv1.EpisodeRequest{
		ExtensionId:     extensionID,
		SourceEntryId:   sourceEntryID,
		SourceEpisodeId: sourceEpisodeID,
	})
}

func (c *Client) GetPopularManga(ctx context.Context, extensionID string, page int32) (*sandboxv1.SearchResponse, error) {
	extensionID, err := c.prepareExtension(ctx, extensionID)
	if err != nil {
		return nil, err
	}
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	return c.rpc.GetPopularManga(ctx, &sandboxv1.BrowseRequest{ExtensionId: extensionID, Page: page})
}

func (c *Client) GetLatestUpdates(ctx context.Context, extensionID string, page int32) (*sandboxv1.SearchResponse, error) {
	extensionID, err := c.prepareExtension(ctx, extensionID)
	if err != nil {
		return nil, err
	}
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	return c.rpc.GetLatestUpdates(ctx, &sandboxv1.BrowseRequest{ExtensionId: extensionID, Page: page})
}

func (c *Client) GetFilterList(ctx context.Context, extensionID string) (*sandboxv1.GetFilterListResponse, error) {
	extensionID, err := c.prepareExtension(ctx, extensionID)
	if err != nil {
		return nil, err
	}
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	return c.rpc.GetFilterList(ctx, &sandboxv1.GetFilterListRequest{ExtensionId: extensionID})
}

func (c *Client) GetSourcePreferences(ctx context.Context, extensionID string) (*sandboxv1.GetSourcePreferencesResponse, error) {
	extensionID, err := c.prepareExtension(ctx, extensionID)
	if err != nil {
		return nil, err
	}
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	return c.rpc.GetSourcePreferences(ctx, &sandboxv1.GetSourcePreferencesRequest{ExtensionId: extensionID})
}

func (c *Client) SetSourcePreference(ctx context.Context, extensionID, key, value string) error {
	extensionID, err := c.prepareExtension(ctx, extensionID)
	if err != nil {
		return err
	}
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	_, err = c.rpc.SetSourcePreference(ctx, &sandboxv1.SetSourcePreferenceRequest{
		ExtensionId: extensionID, Key: key, Value: value,
	})
	return err
}

// BrowserCookies reads, or with apply stores, the cookies and User-Agent sources use for url's host.
func (c *Client) BrowserCookies(ctx context.Context, url, stateJSON string, apply bool) (string, error) {
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	resp, err := c.rpc.BrowserCookies(ctx, &sandboxv1.BrowserCookiesRequest{Url: url, StateJson: stateJSON, Apply: apply})
	if err != nil {
		return "", err
	}
	return resp.GetStateJson(), nil
}

func (c *Client) PeekExtension(ctx context.Context, filePath string) (*sandboxv1.ExtensionMetadata, error) {
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	return c.rpc.PeekExtension(ctx, &sandboxv1.PeekExtensionRequest{FilePath: filePath})
}

func (c *Client) GetImageBytes(ctx context.Context, extensionID, imageURL string) (*sandboxv1.ImageData, error) {
	extensionID, err := c.prepareExtension(ctx, extensionID)
	if err != nil {
		return nil, err
	}
	ctx, cancel := c.withTimeout(ctx)
	defer cancel()
	return c.rpc.GetImageBytes(ctx, &sandboxv1.ImageRequest{
		ExtensionId: extensionID,
		ImageUrl:    imageURL,
	})
}

type bearerToken string

func (t bearerToken) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + string(t)}, nil
}

func (bearerToken) RequireTransportSecurity() bool { return false }
