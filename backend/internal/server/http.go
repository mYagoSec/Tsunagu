package server

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	gosync "sync"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/99designs/gqlgen/graphql"
	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/99designs/gqlgen/graphql/handler/extension"
	"github.com/99designs/gqlgen/graphql/playground"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"tsunagu/backend/internal/api/graph"
	"tsunagu/backend/internal/auth"
	"tsunagu/backend/internal/db/sqlcgen"
	"tsunagu/backend/internal/mokusync"
	"tsunagu/backend/internal/sandbox"
	sandboxv1 "tsunagu/backend/internal/sandbox/gen/sandbox/v1"
	"tsunagu/backend/internal/sync"
	"tsunagu/backend/internal/titles"
	"tsunagu/backend/internal/webui"
)

func logStartupExtensionPerf(stage string, started time.Time, err error) {
	status := "success"
	if err != nil {
		status = "error"
	}
	log.Printf("extension_perf operation=startup stage=%s duration_ms=%d status=%s",
		stage, time.Since(started).Milliseconds(), status)
}

func startupExtensionLoadBatch(installed []sqlcgen.Extension) ([]*sandboxv1.ExtensionToLoad, map[string]sqlcgen.Extension, int) {
	toLoad := make([]*sandboxv1.ExtensionToLoad, 0, len(installed))
	byRuntimeID := make(map[string]sqlcgen.Extension, len(installed))
	sandboxOnly := 0
	for _, ext := range installed {
		// Sideloads with no external cache path already live in the sandbox dir.
		if !ext.JarPath.Valid || ext.JarPath.String == "" {
			sandboxOnly++
			continue
		}
		runtimeID := sync.RuntimeExtensionID(ext.ID, 0)
		if runtimeID == "" {
			log.Printf("startup: skipping extension row with invalid local ID %d", ext.ID)
			continue
		}
		byRuntimeID[runtimeID] = ext
		toLoad = append(toLoad, &sandboxv1.ExtensionToLoad{
			ExtensionId: runtimeID,
			JarPath:     ext.JarPath.String,
			ContentType: sandbox.ContentTypeToProto(ext.ContentType),
			Lang:        ext.Lang,
		})
	}
	return toLoad, byRuntimeID, sandboxOnly
}

func groupStartupLoadedVariantsByRuntimeID(loaded []*sandboxv1.Extension) map[string][]*sandboxv1.Extension {
	grouped := make(map[string][]*sandboxv1.Extension, len(loaded))
	for _, item := range loaded {
		if item == nil || item.GetId() == "" {
			continue
		}
		grouped[item.GetId()] = append(grouped[item.GetId()], item)
	}
	return grouped
}

func reloadInstalledExtensions(ctx context.Context, sy *sync.Syncer, sc *sandbox.SupervisedClient, installed []sqlcgen.Extension) error {
	if len(installed) == 0 {
		return nil
	}

	toLoad, byRuntimeID, sandboxOnly := startupExtensionLoadBatch(installed)
	if sandboxOnly > 0 {
		log.Printf("%d extensions without a cached jar load from the sandbox extensions dir", sandboxOnly)
	}
	if len(toLoad) == 0 {
		return nil
	}
	log.Printf("reloading %d installed extensions", len(toLoad))

	stageStarted := time.Now()
	c, err := sc.Ensure(ctx)
	logStartupExtensionPerf("sandbox_ensure", stageStarted, err)
	if err != nil {
		return err
	}
	stageStarted = time.Now()
	resp, err := c.LoadExtensions(ctx, toLoad)
	logStartupExtensionPerf("load_extensions", stageStarted, err)
	if err != nil {
		return err
	}

	loadedByRuntimeID := groupStartupLoadedVariantsByRuntimeID(resp.GetExtensions())
	stageStarted = time.Now()
	for runtimeID, variants := range loadedByRuntimeID {
		ext, ok := byRuntimeID[runtimeID]
		if !ok {
			continue
		}
		sy.PersistExtensionVariants(ctx, ext, variants)
	}
	logStartupExtensionPerf("persist_variants", stageStarted, nil)
	return nil
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (s *statusRecorder) WriteHeader(c int) { s.code = c; s.ResponseWriter.WriteHeader(c) }
func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.code == 0 {
		s.code = 200
	}
	return s.ResponseWriter.Write(b)
}

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sr := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(sr, r)
		p := r.URL.Path
		dur := time.Since(start)
		bulky := strings.HasPrefix(p, "/content/") || strings.HasPrefix(p, "/proxy/")
		chatty := p == "/api/graphql" || p == "/healthz"
		quiet := bulky || (chatty && dur < 500*time.Millisecond)
		if !quiet || sr.code >= 400 {
			log.Printf("%s %s %d %s", r.Method, p, sr.code, dur)
		}
	})
}

func authMiddleware(token string, am *auth.Manager, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || r.URL.Path == "/api/auth/status" || r.URL.Path == "/api/auth/login" ||
			strings.HasPrefix(r.URL.Path, "/api/tracker/") || strings.HasPrefix(r.URL.Path, "/internal/") ||
			// Paired instances authenticate with their own peer tokens.
			strings.HasPrefix(r.URL.Path, mokusync.PeerPrefix) || r.Method == http.MethodOptions ||
			webui.IsPageRequest(r) {
			next.ServeHTTP(w, r)
			return
		}
		passwordSet := am.PasswordSet(r.Context())
		if token == "" && !passwordSet {
			next.ServeHTTP(w, r)
			return
		}
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		fromQuery := false
		if got == "" {
			got = r.URL.Query().Get("token")
			fromQuery = got != ""
		}
		if got != "" {
			ok := token != "" && subtle.ConstantTimeCompare([]byte(got), []byte(token)) == 1
			if !ok && passwordSet {
				ok = am.VerifySession(r.Context(), got)
			}
			if ok {
				if fromQuery {
					// Proxied streams forward their query upstream.
					q := r.URL.Query()
					q.Del("token")
					r.URL.RawQuery = q.Encode()
				}
				next.ServeHTTP(w, r)
				return
			}
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	})
}

type graphFieldProfileKey struct{}

type graphFieldTiming struct {
	calls   int
	total   time.Duration
	max     time.Duration
	failures int
}

type graphFieldProfile struct {
	mu        gosync.Mutex
	operation string
	fields    map[string]*graphFieldTiming
}

func shouldProfileGraphQLOperation(operationName string) bool {
	switch operationName {
	case "Library", "OrphanedDownloads", "Media", "Chapters", "SyncChapters", "About":
		return true
	default:
		return false
	}
}

// databasePoolWaitDelta is process-wide: concurrent requests can contribute to
// the window. It is a contention signal, not an attribution to this operation.
func databasePoolWaitDelta(before, after sql.DBStats) (int64, time.Duration) {
	waitCount := after.WaitCount - before.WaitCount
	if waitCount < 0 {
		waitCount = 0
	}
	waitDuration := after.WaitDuration - before.WaitDuration
	if waitDuration < 0 {
		waitDuration = 0
	}
	return waitCount, waitDuration
}

func databasePoolSnapshot(db *sql.DB) sql.DBStats {
	if db == nil {
		return sql.DBStats{}
	}
	return db.Stats()
}

func logGraphQLOperationPerf(operation string, started time.Time, response *graphql.Response, poolBefore, poolAfter sql.DBStats) {
	if response == nil {
		return
	}
	elapsed := time.Since(started)
	errorCount := len(response.Errors)
	status := "success"
	if errorCount > 0 {
		status = "error"
	}
	if status == "success" && elapsed < 250*time.Millisecond {
		return
	}
	waitCount, waitDuration := databasePoolWaitDelta(poolBefore, poolAfter)
	log.Printf("graphql_operation_perf operation=%s duration_ms=%d status=%s errors=%d db_open=%d db_in_use=%d db_idle=%d db_wait_count_window=%d db_wait_ms_window=%d",
		operation, elapsed.Milliseconds(), status, errorCount, poolAfter.OpenConnections,
		poolAfter.InUse, poolAfter.Idle, waitCount, waitDuration.Milliseconds())
}

func (p *graphFieldProfile) record(operation, name string, elapsed time.Duration, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.operation == "" {
		p.operation = operation
	}
	entry := p.fields[name]
	if entry == nil {
		entry = &graphFieldTiming{}
		p.fields[name] = entry
	}
	entry.calls++
	entry.total += elapsed
	if elapsed > entry.max {
		entry.max = elapsed
	}
	if err != nil {
		entry.failures++
	}
}

func (p *graphFieldProfile) logSlowOrFailed() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for name, timing := range p.fields {
		// A fast resolver failure is still actionable, especially when the
		// surrounding GraphQL operation records errors but the field is not slow.
		if timing.failures == 0 && timing.max < 250*time.Millisecond && timing.total < time.Second {
			continue
		}
		log.Printf("graphql_field_perf operation=%s field=%s calls=%d total_ms=%d max_ms=%d failures=%d",
			p.operation, name, timing.calls, timing.total.Milliseconds(), timing.max.Milliseconds(), timing.failures)
	}
}

func registerGraphQL(mux *http.ServeMux, resolver *graph.Resolver) {
	srv := handler.NewDefaultServer(graph.NewExecutableSchema(graph.Config{Resolvers: resolver}))
	srv.Use(extension.FixedComplexityLimit(8000))
	srv.SetErrorPresenter(sandboxErrorPresenter)
	// Record one bounded summary for each slow or failed operation. This names
	// the request itself, complementing field and SQL timings without logging
	// query text, variables, media IDs, or other user data.
	srv.AroundOperations(func(ctx context.Context, next graphql.OperationHandler) graphql.ResponseHandler {
		if !graphql.HasOperationContext(ctx) {
			return next(ctx)
		}
		operation := graphql.GetOperationContext(ctx).OperationName
		if !shouldProfileGraphQLOperation(operation) {
			return next(ctx)
		}
		started := time.Now()
		poolBefore := databasePoolSnapshot(resolver.DB)
		responseHandler := next(ctx)
		return func(ctx context.Context) *graphql.Response {
			response := responseHandler(ctx)
			poolAfter := databasePoolSnapshot(resolver.DB)
			logGraphQLOperationPerf(operation, started, response, poolBefore, poolAfter)
			return response
		}
	})
	// Library and detail requests fan out into batched DataLoaders. Aggregate
	// timings by GraphQL field so slow batches and resolvers are visible without
	// emitting one log line for every media item.
	srv.AroundFields(func(ctx context.Context, next graphql.Resolver) (interface{}, error) {
		operation := graphql.GetOperationContext(ctx)
		if operation == nil || !shouldProfileGraphQLOperation(operation.OperationName) {
			return next(ctx)
		}
		started := time.Now()
		result, err := next(ctx)
		if field := graphql.GetFieldContext(ctx); field != nil {
			if profile, ok := ctx.Value(graphFieldProfileKey{}).(*graphFieldProfile); ok && profile != nil {
				name := field.Field.Name
				if field.Object != "" {
					name = field.Object + "." + name
				}
				profile.record(operation.OperationName, name, time.Since(started), err)
			}
		}
		return result, err
	})
	mux.Handle("/api/graphql", withLoaders(resolver.Q, srv))
	mux.Handle("/api/graphql/playground", playground.Handler("Tsunagu GraphQL", "/api/graphql"))
}

var titleErrorCodes = []struct {
	err  error
	code string
}{
	{titles.ErrDifferentWorks, "DIFFERENT_WORKS"},
	{titles.ErrLastSource, "LAST_SOURCE"},
	{titles.ErrSameTitle, "SAME_TITLE"},
	{titles.ErrKindMismatch, "KIND_MISMATCH"},
	{titles.ErrWrongSources, "WRONG_SOURCES"},
	{titles.ErrNotFound, "NOT_FOUND"},
}

func sandboxErrorPresenter(ctx context.Context, e error) *gqlerror.Error {
	gqlErr := graphql.DefaultErrorPresenter(ctx, e)
	for _, c := range titleErrorCodes {
		if errors.Is(e, c.err) {
			if gqlErr.Extensions == nil {
				gqlErr.Extensions = map[string]any{}
			}
			gqlErr.Extensions["code"] = c.code
			return gqlErr
		}
	}

	// The sandbox's own status, not status.FromError's, which folds every wrapping message into the text.
	var st *status.Status
	var grpcErr interface{ GRPCStatus() *status.Status }
	if errors.As(e, &grpcErr) {
		if s := grpcErr.GRPCStatus(); s.Code() != codes.OK {
			st = s
		}
	}
	if st == nil {
		if errors.Is(e, context.DeadlineExceeded) || errors.Is(e, context.Canceled) {
			if gqlErr.Extensions == nil {
				gqlErr.Extensions = map[string]any{}
			}
			gqlErr.Extensions["code"] = "SOURCE_NETWORK"
			gqlErr.Message = "context deadline exceeded"
		}
		return gqlErr
	}

	code := "SOURCE_ERROR"
	msg := st.Message()
	if i := strings.Index(msg, ": "); i > 0 && (strings.HasPrefix(msg[:i], "SOURCE_") || msg[:i] == "INTERNAL") {
		code = msg[:i]
		msg = msg[i+2:]
	} else {
		switch st.Code() {
		case codes.NotFound:
			code = "SOURCE_NOT_FOUND"
		case codes.Unavailable:
			code = "SOURCE_UNAVAILABLE"
		case codes.DeadlineExceeded, codes.Canceled:
			code = "SOURCE_NETWORK"
		case codes.ResourceExhausted:
			code = "SOURCE_RATE_LIMITED"
		case codes.FailedPrecondition:
			code = "SOURCE_CLOUDFLARE"
		case codes.DataLoss:
			code = "SOURCE_PARSE"
		}
	}

	if gqlErr.Extensions == nil {
		gqlErr.Extensions = map[string]any{}
	}
	gqlErr.Extensions["code"] = code
	gqlErr.Extensions["grpc"] = st.Code().String()
	gqlErr.Message = msg
	return gqlErr
}

func withLoaders(q *sqlcgen.Queries, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		profile := &graphFieldProfile{fields: make(map[string]*graphFieldTiming)}
		ctx := context.WithValue(r.Context(), graphFieldProfileKey{}, profile)
		ctx = graph.WithLoaders(ctx, q)
		defer profile.logSlowOrFailed()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func registerRoutes(mux *http.ServeMux, am *auth.Manager) {
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	mux.HandleFunc("/api/auth/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]bool{"passwordRequired": am.PasswordSet(r.Context())})
	})

	mux.HandleFunc("/api/auth/login", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Password string `json:"password"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}
		token, exp, err := am.LoginFrom(r.Context(), clientAddr(r), req.Password)
		var tooMany *auth.TooManyAttemptsError
		if errors.As(err, &tooMany) {
			w.Header().Set("Retry-After", strconv.Itoa(int(tooMany.RetryAfter.Seconds())+1))
			http.Error(w, tooMany.Error(), http.StatusTooManyRequests)
			return
		}
		if err != nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"token": token, "expiresAt": exp.UTC().Format(time.RFC3339)})
	})
}

// Forwarding headers aren't trusted, since any client can set them.
func clientAddr(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}
