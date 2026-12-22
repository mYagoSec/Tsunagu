package flaresolverr

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tsunagu/backend/internal/outbound"
)

const (
	ModeDisabled = "disabled"
	ModeExternal = "external"
	ModeManaged  = "managed"

	solverPort = 8191

	// FlareSolverr performs a Chrome/WebDriver preflight before opening its HTTP health endpoint.
	managedStartupHealthTimeout    = 120 * time.Second
	managedSupervisorStartupWindow = managedStartupHealthTimeout + 5*time.Second
	// A source request must not remain blocked for the full background startup/retry cycle.
	managedRequestReadyTimeout = 45 * time.Second
	// Keep the browser solver warm briefly between Cloudflare requests, then release its memory.
	managedIdleTimeout = 2 * time.Minute
)

type Manager struct {
	dir string

	// keepReady keeps the managed solver HTTP service healthy for the desktop session.
	keepReady atomic.Bool

	mu          sync.Mutex
	startMu     sync.Mutex
	installMu   sync.Mutex
	cmd         *exec.Cmd
	cmdDone     chan struct{}
	port        int
	mode        string
	externalURL string

	errMu   sync.Mutex
	lastErr string

	lifecycleMu     sync.Mutex
	lifecycleCtx    context.Context
	lifecycleCancel context.CancelFunc
	background      sync.WaitGroup
	supervisorStarted bool
	closed          atomic.Bool

	// The managed browser is demand-driven: it exists only while a challenged request is active
	// or within the short idle grace period after the last request.
	useMu       sync.Mutex
	activeUses  int
	lastUseAt   time.Time
	demandWake  chan struct{}
	idleTimeout time.Duration

	downloading atomic.Bool
	permille    atomic.Uint64
}

func NewManager(dir string) *Manager {
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{
		dir: dir, port: solverPort, mode: ModeDisabled,
		lifecycleCtx: ctx, lifecycleCancel: cancel,
		demandWake: make(chan struct{}, 1), idleTimeout: managedIdleTimeout,
	}
}

// goBackground registers work before launching it. Shutdown closes this gate
// under the same mutex before waiting, so no goroutine can be added after Wait.
func (m *Manager) goBackground(fn func(context.Context)) bool {
	m.lifecycleMu.Lock()
	if m.closed.Load() {
		m.lifecycleMu.Unlock()
		return false
	}
	m.background.Add(1)
	ctx := m.lifecycleCtx
	m.lifecycleMu.Unlock()

	go func() {
		defer m.background.Done()
		fn(ctx)
	}()
	return true
}

func (m *Manager) withLifecycle(ctx context.Context) (context.Context, func()) {
	if ctx == nil {
		ctx = context.Background()
	}
	combined, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(m.lifecycleCtx, cancel)
	return combined, func() {
		stop()
		cancel()
	}
}

func (m *Manager) ApplyConfig(mode, externalURL string) {
	m.ApplyConfigWithAlwaysReady(mode, externalURL, false)
}

// ApplyConfigWithAlwaysReady configures the solver and optionally starts the
// managed HTTP service in the background for the full desktop session. The
// ordinary ApplyConfig path remains demand-driven for standalone servers.
func (m *Manager) ApplyConfigWithAlwaysReady(mode, externalURL string, keepReady bool) {
	if m.closed.Load() {
		return
	}
	if mode != ModeExternal && mode != ModeManaged {
		mode = ModeDisabled
	}
	unsupported := mode == ModeManaged && !SupportedOnPlatform()
	if unsupported {
		mode = ModeDisabled
	}
	m.mu.Lock()
	m.mode = mode
	m.externalURL = strings.TrimRight(strings.TrimSpace(externalURL), "/")
	m.mu.Unlock()
	m.keepReady.Store(keepReady && mode == ModeManaged)
	if mode != ModeManaged {
		m.stop()
		m.wakeSupervisor()
		if unsupported {
			m.setErr("managed FlareSolverr is not available on this platform; use external")
		} else {
			m.setErr("")
		}
		return
	}
	m.setErr("")
	if m.keepReady.Load() {
		// Installation and process startup run asynchronously; server startup
		// and UI readiness never wait for downloads or the health-check cycle.
		m.startManagedSupervisor()
	}
	m.wakeSupervisor()
}

// startManagedSupervisor registers one lifetime-scoped supervisor. It stays
// dormant while the configured mode is External/Disabled, and resumes if the
// mode switches back to Managed. Only this manager owns the process it starts.
func (m *Manager) startManagedSupervisor() {
	m.lifecycleMu.Lock()
	if m.closed.Load() || m.supervisorStarted {
		m.lifecycleMu.Unlock()
		return
	}
	m.supervisorStarted = true
	m.background.Add(1)
	lifecycle := m.lifecycleCtx
	m.lifecycleMu.Unlock()

	go func() {
		defer m.background.Done()
		m.superviseManaged(lifecycle)
	}()
}

// superviseManaged keeps the managed service installed, running and healthy
// for the full Tsunagu/Moku session. A single loop avoids duplicate children;
// bounded backoff prevents a persistent failure from causing a tight restart loop.
func (m *Manager) superviseManaged(ctx context.Context) {
	const (
		initialRetry = 2 * time.Second
		maxRetry     = 30 * time.Second
	)
	retryDelay := initialRetry
	var lastInstallError string
	var installRetryAt time.Time

	for {
		if ctx.Err() != nil {
			return
		}
		if m.currentMode() != ModeManaged {
			if !m.waitSupervisor(ctx, time.Second) {
				return
			}
			continue
		}

		// Standalone Managed mode remains demand-driven. Desktop always-ready
		// mode keeps the HTTP service available between solve requests.
		if !m.keepReady.Load() && !m.hasManagedDemand() {
			if m.stopIfManagedIdle() {
				retryDelay = initialRetry
			}
			if !m.waitSupervisor(ctx, m.idleRemaining()) {
				return
			}
			continue
		}

		// Prefer a verified FlareSolverr already listening on localhost. Its
		// process remains externally owned: never download over it, adopt its PID,
		// or terminate it during shutdown.
		if !m.Running() {
			probeCtx, probeCancel := context.WithTimeout(ctx, 2*time.Second)
			existingHealthy := m.healthyExistingLocalFlareSolverr(probeCtx)
			probeCancel()
			if existingHealthy {
				m.setErr("")
				retryDelay = initialRetry
				if !m.waitManagedRunning(ctx) {
					return
				}
				continue
			}
			if ctx.Err() == nil {
				conflictCtx, conflictCancel := context.WithTimeout(ctx, 2*time.Second)
				occupied := m.pingLocal(conflictCtx)
				conflictCancel()
				if occupied {
					m.setErr("another service is using the managed FlareSolverr port but could not be verified; close it or switch to External mode")
					if !m.waitSupervisor(ctx, retryDelay) {
						return
					}
					if retryDelay < maxRetry {
						retryDelay *= 2
						if retryDelay > maxRetry {
							retryDelay = maxRetry
						}
					}
					continue
				}
			}
		}

		if !m.Installed() {
			if m.downloading.Load() {
				if !m.waitSupervisor(ctx, time.Second) {
					return
				}
				continue
			}

			if message := m.errStr(); message != "" {
				if message != lastInstallError {
					lastInstallError = message
					installRetryAt = time.Now().Add(retryDelay)
					log.Printf("flaresolverr: install failed; retrying on demand in %s: %s", retryDelay, message)
					if retryDelay < maxRetry {
						retryDelay *= 2
						if retryDelay > maxRetry {
							retryDelay = maxRetry
						}
					}
				}
				if time.Now().Before(installRetryAt) {
					if !m.waitSupervisor(ctx, time.Until(installRetryAt)) {
						return
					}
					continue
				}
			} else {
				lastInstallError = ""
				installRetryAt = time.Time{}
				retryDelay = initialRetry
			}

			// Install is asynchronous. The challenge keeps demand active while it
			// downloads; installation no longer launches the browser by itself.
			if err := m.Install(ctx); err != nil {
				m.setErr(err.Error())
			}
			if !m.waitSupervisor(ctx, time.Second) {
				return
			}
			continue
		}

		lastInstallError = ""
		installRetryAt = time.Time{}
		checkCtx, cancel := context.WithTimeout(ctx, managedSupervisorStartupWindow)
		err := m.EnsureRunning(checkCtx)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if m.currentMode() != ModeManaged {
			continue
		}
		if err != nil {
			m.setErr(err.Error())
			log.Printf("flaresolverr: managed service is not healthy; retrying while requested in %s: %v", retryDelay, err)
			if !m.waitSupervisor(ctx, retryDelay) {
				return
			}
			if retryDelay < maxRetry {
				retryDelay *= 2
				if retryDelay > maxRetry {
					retryDelay = maxRetry
				}
			}
			continue
		}

		retryDelay = initialRetry
		if !m.waitManagedRunning(ctx) {
			return
		}
	}
}

// beginManagedUse brackets one real request to the managed browser. The returned
// release function is idempotent, including on every early return from the handler.
func (m *Manager) beginManagedUse() func() {
	m.useMu.Lock()
	m.activeUses++
	m.lastUseAt = time.Now()
	m.useMu.Unlock()
	m.wakeSupervisor()

	var once sync.Once
	return func() {
		once.Do(func() {
			m.useMu.Lock()
			if m.activeUses > 0 {
				m.activeUses--
			}
			m.lastUseAt = time.Now()
			m.useMu.Unlock()
			m.wakeSupervisor()
		})
	}
}

func (m *Manager) wakeSupervisor() {
	select {
	case m.demandWake <- struct{}{}:
	default:
	}
}

func (m *Manager) hasManagedDemand() bool {
	m.useMu.Lock()
	defer m.useMu.Unlock()
	return m.activeUses > 0
}

// idleRemaining returns -1 before the managed solver has ever served a request.
func (m *Manager) idleRemaining() time.Duration {
	m.useMu.Lock()
	defer m.useMu.Unlock()
	if m.activeUses > 0 || m.lastUseAt.IsZero() {
		return -1
	}
	remaining := m.idleTimeout - time.Since(m.lastUseAt)
	if remaining < 0 {
		return 0
	}
	return remaining
}

// stopIfManagedIdle serializes the last-use check with beginManagedUse so a new
// challenge cannot race the process teardown.
func (m *Manager) stopIfManagedIdle() bool {
	m.useMu.Lock()
	defer m.useMu.Unlock()
	if m.activeUses > 0 || m.lastUseAt.IsZero() || time.Since(m.lastUseAt) < m.idleTimeout {
		return false
	}
	if m.Running() {
		log.Printf("flaresolverr: stopping managed browser after %s idle", m.idleTimeout)
		m.stop()
	}
	// Clear the deadline once handled; otherwise a zero-duration wait would spin.
	m.lastUseAt = time.Time{}
	return true
}

// waitManagedRunning sleeps until demand changes or the managed service exits.
// In desktop always-ready mode it checks the HTTP service periodically even
// without active challenges. Externally owned services are never terminated.
func (m *Manager) waitManagedRunning(ctx context.Context) bool {
	for {
		if ctx.Err() != nil {
			return false
		}
		if m.currentMode() != ModeManaged {
			return true
		}

		owned := m.Running()
		externalOwned := false
		if !owned {
			checkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			externalOwned = m.healthyExistingLocalFlareSolverr(checkCtx)
			cancel()
			if !externalOwned {
				m.setErr("FlareSolverr stopped unexpectedly or the existing local service is no longer healthy")
				return true
			}
		}

		active := m.hasManagedDemand()
		keepReady := m.keepReady.Load()
		wait := m.idleRemaining()
		if active || keepReady {
			wait = 10 * time.Second
		} else if wait == 0 {
			// stopIfManagedIdle only terminates a child owned by this manager.
			m.stopIfManagedIdle()
			return true
		}

		m.mu.Lock()
		done := m.cmdDone
		m.mu.Unlock()

		var timer *time.Timer
		var timerC <-chan time.Time
		if wait >= 0 {
			timer = time.NewTimer(wait)
			timerC = timer.C
		}
		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return false
		case <-m.demandWake:
			if timer != nil {
				timer.Stop()
			}
		case <-done:
			if timer != nil {
				timer.Stop()
			}
			m.setErr("FlareSolverr stopped unexpectedly")
			return true
		case <-timerC:
			checkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			var healthy bool
			if externalOwned {
				healthy = m.healthyExistingLocalFlareSolverr(checkCtx)
			} else {
				healthy = m.pingLocal(checkCtx)
			}
			cancel()
			if !healthy {
				if externalOwned {
					m.setErr("existing external FlareSolverr stopped responding")
				} else {
					m.setErr("FlareSolverr stopped responding")
					m.stop()
				}
				return true
			}
			if !active && !keepReady && m.stopIfManagedIdle() {
				return true
			}
		}
	}
}

// waitSupervisor waits for either a lifecycle event, new demand, or a bounded retry delay.
func (m *Manager) waitSupervisor(ctx context.Context, delay time.Duration) bool {
	var timer *time.Timer
	var timerC <-chan time.Time
	if delay >= 0 {
		timer = time.NewTimer(delay)
		timerC = timer.C
	}
	if timer != nil {
		defer timer.Stop()
	}
	select {
	case <-ctx.Done():
		return false
	case <-m.demandWake:
		return true
	case <-timerC:
		return true
	}
}

func waitContext(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (m *Manager) currentMode() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.mode
}

func (m *Manager) versionFile() string { return filepath.Join(m.dir, "VERSION") }
func (m *Manager) localURL() string    { return fmt.Sprintf("http://127.0.0.1:%d", m.port) }

func (m *Manager) setErr(s string) {
	m.errMu.Lock()
	m.lastErr = s
	m.errMu.Unlock()
}

func (m *Manager) errStr() string {
	m.errMu.Lock()
	defer m.errMu.Unlock()
	return m.lastErr
}

func (m *Manager) Installed() bool {
	a, ok := platformAsset()
	if !ok {
		return false
	}
	if b, err := os.ReadFile(m.versionFile()); err != nil || strings.TrimSpace(string(b)) != PinnedVersion {
		return false
	}
	st, err := os.Stat(filepath.Join(m.dir, a.binRel))
	return err == nil && !st.IsDir()
}

func (m *Manager) Running() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cmd != nil
}

func (m *Manager) EffectiveURL() string {
	m.mu.Lock()
	mode, ext := m.mode, m.externalURL
	m.mu.Unlock()
	switch mode {
	case ModeManaged:
		return m.localURL()
	case ModeExternal:
		return ext
	default:
		return ""
	}
}

func (m *Manager) Install(ctx context.Context) error {
	if m.closed.Load() {
		return fmt.Errorf("FlareSolverr manager is shutting down")
	}
	a, ok := platformAsset()
	if !ok {
		return fmt.Errorf("no managed FlareSolverr build for %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	if m.Installed() {
		if m.currentMode() == ModeManaged {
			return m.EnsureRunning(ctx)
		}
		return nil
	}
	if !m.downloading.CompareAndSwap(false, true) {
		// A startup or user-triggered install is already in progress.
		return nil
	}
	m.permille.Store(0)
	m.setErr("")
	started := m.goBackground(func(lifecycle context.Context) {
		defer m.downloading.Store(false)
		m.installMu.Lock()
		defer m.installMu.Unlock()

		if err := lifecycle.Err(); err != nil {
			return
		}
		if err := m.doInstall(lifecycle, a); err != nil {
			if lifecycle.Err() != nil || m.closed.Load() {
				return
			}
			log.Printf("flaresolverr: install failed: %v", err)
			m.setErr(err.Error())
			_ = os.RemoveAll(m.dir)
			return
		}
		// The demand supervisor starts FlareSolverr only if a challenged
		// request is still waiting when installation completes.
	})
	if !started {
		m.downloading.Store(false)
		return fmt.Errorf("FlareSolverr manager is shutting down")
	}
	return nil
}

func (m *Manager) doInstall(ctx context.Context, a asset) error {
	if err := os.MkdirAll(m.dir, 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(m.dir, "download.part")
	defer os.Remove(tmp)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.url, nil)
	if err != nil {
		return err
	}
	resp, err := outbound.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: HTTP %d", a.url, resp.StatusCode)
	}

	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	pr := &progressReader{r: resp.Body, total: resp.ContentLength, pm: &m.permille}
	if _, err := io.Copy(f, pr); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	switch a.archive {
	case "tar.gz":
		if err := extractTarGz(ctx, tmp, m.dir); err != nil {
			return err
		}
	case "zip":
		if err := extractZip(ctx, tmp, m.dir); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown archive type %q", a.archive)
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	bin := filepath.Join(m.dir, a.binRel)
	if _, err := os.Stat(bin); err != nil {
		return fmt.Errorf("extracted archive is missing %s", a.binRel)
	}
	if err := os.Chmod(bin, 0o755); err != nil {
		return err
	}
	return os.WriteFile(m.versionFile(), []byte(PinnedVersion), 0o644)
}

func (m *Manager) EnsureRunning(ctx context.Context) error {
	ctx, cancel := m.withLifecycle(ctx)
	defer cancel()

	// Serialize the full start + health-check cycle. A second caller must not
	// report success merely because the first caller has spawned an unready process.
	m.startMu.Lock()
	defer m.startMu.Unlock()

	if m.closed.Load() {
		return fmt.Errorf("FlareSolverr manager is shutting down")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.currentMode() != ModeManaged {
		return fmt.Errorf("managed solver not enabled")
	}
	// A verified local FlareSolverr may satisfy Managed mode even when this
	// profile has no bundled copy. Do not take ownership of the external process.
	m.mu.Lock()
	alreadyRunning := m.cmd != nil
	m.mu.Unlock()
	if !alreadyRunning {
		probeCtx, probeCancel := context.WithTimeout(ctx, 2*time.Second)
		existingHealthy := m.healthyExistingLocalFlareSolverr(probeCtx)
		probeCancel()
		if existingHealthy {
			m.setErr("")
			return nil
		}
		if m.pingLocal(ctx) {
			err := fmt.Errorf("another service is using the managed FlareSolverr port but could not be verified; close it or switch to External mode")
			m.setErr(err.Error())
			return err
		}
	}
	if !m.Installed() {
		return fmt.Errorf("FlareSolverr is not installed")
	}

	// Serialize child creation with Shutdown. If shutdown wins this lock,
	// no managed process can be spawned after it has closed the lifecycle.
	m.lifecycleMu.Lock()
	if m.closed.Load() || ctx.Err() != nil {
		m.lifecycleMu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		return fmt.Errorf("FlareSolverr manager is shutting down")
	}
	m.mu.Lock()
	var err error
	if m.mode != ModeManaged {
		err = fmt.Errorf("managed solver was disabled while starting")
	} else if m.cmd == nil {
		err = m.startLocked()
	}
	m.mu.Unlock()
	m.lifecycleMu.Unlock()
	if err != nil {
		if m.currentMode() != ModeManaged || m.closed.Load() {
			return err
		}
		m.setErr(err.Error())
		return err
	}
	if err := m.waitHealthy(ctx, managedStartupHealthTimeout); err != nil {
		m.stop()
		if m.currentMode() != ModeManaged || m.closed.Load() {
			return fmt.Errorf("managed solver was disabled while starting")
		}
		m.setErr(err.Error())
		return err
	}
	if !m.Running() {
		err := fmt.Errorf("FlareSolverr exited before becoming healthy; port %d may already be in use", m.port)
		m.setErr(err.Error())
		return err
	}
	if m.currentMode() != ModeManaged || m.closed.Load() {
		return fmt.Errorf("managed solver was disabled while starting")
	}
	m.setErr("")
	return nil
}

func (m *Manager) startLocked() error {
	a, _ := platformAsset()
	bin := filepath.Join(m.dir, a.binRel)
	cmd := exec.Command(bin)
	cmd.SysProcAttr = childSysProcAttr()
	cmd.Dir = filepath.Dir(bin)
	cmd.Env = append(os.Environ(),
		"HOST=127.0.0.1",
		fmt.Sprintf("PORT=%d", m.port),
		"LOG_LEVEL=warning",
		"LOG_HTML=false",
	)
	cmd.Stdout = logWriter{}
	cmd.Stderr = logWriter{}
	if err := cmd.Start(); err != nil {
		return err
	}
	m.cmd = cmd
	done := make(chan struct{})
	m.cmdDone = done
	go func(c *exec.Cmd, processDone chan struct{}) {
		defer close(processDone)
		err := c.Wait()
		m.mu.Lock()
		unexpected := m.cmd == c
		if unexpected {
			m.cmd = nil
			m.cmdDone = nil
		}
		m.mu.Unlock()
		if unexpected && m.currentMode() == ModeManaged && !m.closed.Load() {
			message := "FlareSolverr stopped unexpectedly"
			if err != nil {
				message += ": " + err.Error()
			}
			m.setErr(message)
			log.Printf("flaresolverr: %s", message)
		}
	}(cmd, done)
	return nil
}

func (m *Manager) waitHealthy(ctx context.Context, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if m.currentMode() != ModeManaged {
			return fmt.Errorf("managed solver was disabled while starting")
		}
		if !m.Running() {
			return fmt.Errorf("managed FlareSolverr process exited before becoming healthy")
		}
		if m.pingLocal(ctx) {
			if m.Running() {
				return nil
			}
			return fmt.Errorf("managed FlareSolverr process exited during its health check")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return fmt.Errorf("FlareSolverr did not become healthy within %s", timeout)
}

func (m *Manager) pingLocal(ctx context.Context) bool {
	return reachable(ctx, m.localURL())
}

// healthyExistingLocalFlareSolverr identifies a FlareSolverr instance that
// Tsunagu did not start. Both its health endpoint and version response must
// be valid before it is reused as an external service.
func (m *Manager) healthyExistingLocalFlareSolverr(ctx context.Context) bool {
	if !m.pingLocal(ctx) {
		return false
	}
	return reportedVersion(ctx, m.localURL()) != nil
}

func solverHTTPClient(base string) *http.Client {
	client := &http.Client{Timeout: 4 * time.Second}
	// Bypass HTTP_PROXY for local services, but respect it for a remote
	// FlareSolverr configured in External mode.
	if parsed, parseErr := url.Parse(base); parseErr == nil {
		host := parsed.Hostname()
		ip := net.ParseIP(host)
		if strings.EqualFold(host, "localhost") || (ip != nil && ip.IsLoopback()) {
			client.Transport = &http.Transport{}
		}
	}
	return client
}

func reachable(ctx context.Context, base string) bool {
	if base == "" {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+"/health", nil)
	if err != nil {
		return false
	}
	resp, err := solverHTTPClient(base).Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var health struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&health); err != nil {
		return false
	}
	return strings.EqualFold(health.Status, "ok")
}

func reportedVersion(ctx context.Context, base string) *string {
	if base == "" {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+"/", nil)
	if err != nil {
		return nil
	}
	resp, err := solverHTTPClient(base).Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var info struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&info); err != nil || strings.TrimSpace(info.Version) == "" {
		return nil
	}
	version := strings.TrimSpace(info.Version)
	return &version
}

func (m *Manager) stop() {
	m.mu.Lock()
	c := m.cmd
	done := m.cmdDone
	m.cmd = nil
	m.cmdDone = nil
	m.mu.Unlock()
	if c != nil && c.Process != nil {
		if err := killTree(c); err != nil {
			_ = c.Process.Kill()
		}
	}
	// Wait until the sole cmd.Wait owner has reaped the child process.
	if done != nil {
		<-done
	}
}

func (m *Manager) Shutdown() {
	m.lifecycleMu.Lock()
	if m.closed.CompareAndSwap(false, true) {
		m.lifecycleCancel()
	}
	m.lifecycleMu.Unlock()

	// No more tasks can be registered after closed is set under lifecycleMu.
	m.background.Wait()
	m.stop()
}

func (m *Manager) Uninstall() error {
	m.installMu.Lock()
	defer m.installMu.Unlock()
	m.startMu.Lock()
	defer m.startMu.Unlock()
	m.stop()
	m.setErr("")
	return os.RemoveAll(m.dir)
}

type Status struct {
	Mode      string
	State     string
	Progress  *float64
	Version   *string
	URL       *string
	Reachable bool
	Error     *string
	Supported bool
}

func (m *Manager) Status(ctx context.Context) Status {
	s := Status{Mode: m.currentMode(), Supported: SupportedOnPlatform()}
	if e := m.errStr(); e != "" {
		s.Error = &e
	}
	if u := m.EffectiveURL(); u != "" {
		s.URL = &u
		s.Reachable = reachable(ctx, u)
		if s.Mode == ModeExternal && s.Reachable {
			s.Version = reportedVersion(ctx, u)
		} else if s.Mode == ModeManaged && !m.Running() && s.Reachable {
			// An existing healthy localhost FlareSolverr can serve Managed-mode
			// requests, but remains externally owned and is never stopped here.
			s.Version = reportedVersion(ctx, u)
			if s.Version != nil {
				s.Error = nil
			}
		}
	}
	switch {
	case m.downloading.Load():
		s.State = "DOWNLOADING"
		p := float64(m.permille.Load()) / 1000
		s.Progress = &p
	case s.Error != nil:
		s.State = "ERROR"
	case s.Mode == ModeDisabled:
		s.State = "NOT_INSTALLED"
	case s.Mode == ModeExternal:
		if s.Reachable {
			s.State = "RUNNING"
		} else {
			s.State = "ERROR"
			message := "external FlareSolverr is not reachable"
			if s.URL != nil {
				message += " at " + *s.URL
			}
			s.Error = &message
		}
	case s.Mode == ModeManaged && !m.Running() && s.Reachable && s.Version != nil:
		s.State = "RUNNING"
	case s.Mode == ModeManaged && !m.Installed():
		s.State = "NOT_INSTALLED"
	case s.Mode == ModeManaged && m.Running() && s.Reachable:
		s.State = "RUNNING"
	case s.Mode == ModeManaged && m.Running():
		s.State = "STARTING"
	case s.Mode == ModeManaged && s.Reachable:
		s.State = "ERROR"
		message := "another service is using the managed FlareSolverr port but could not be verified"
		s.Error = &message
	case s.Mode == ModeManaged:
		s.State = "INSTALLED"
	default:
		s.State = "NOT_INSTALLED"
	}
	if s.Mode == ModeManaged && m.Running() && m.Installed() {
		v := PinnedVersion
		s.Version = &v
	}
	return s
}

// waitManagedReady lets the first challenged extension request survive an
// initial managed download (or a transient install/start failure). The
// supervisor keeps retrying in the background; this request proceeds only
// after the manager-owned process answers its health check.
func (m *Manager) waitManagedReady(ctx context.Context) error {
	return m.waitManagedReadyWithTimeout(ctx, managedRequestReadyTimeout)
}

// waitManagedReadyWithTimeout bounds one challenged extension request independently
// of the background supervisor, which may continue trying to recover FlareSolverr.
func (m *Manager) waitManagedReadyWithTimeout(ctx context.Context, timeout time.Duration) error {
	ctx, cancel := m.withLifecycle(ctx)
	defer cancel()
	waitCtx, cancelWait := context.WithTimeout(ctx, timeout)
	defer cancelWait()
	if m.currentMode() != ModeManaged {
		return fmt.Errorf("managed FlareSolverr was disabled while waiting for availability")
	}
	// Reuse a verified local FlareSolverr already listening on the managed
	// port. This is an external service lease: never adopt its process or kill it.
	if !m.Running() {
		probeCtx, probeCancel := context.WithTimeout(waitCtx, 2*time.Second)
		healthy := m.healthyExistingLocalFlareSolverr(probeCtx)
		probeCancel()
		if healthy {
			m.setErr("")
			return nil
		}
	}
	m.startManagedSupervisor()

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := waitCtx.Err(); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return fmt.Errorf("managed FlareSolverr did not become ready within %s", timeout)
			}
			return err
		}
		if m.currentMode() != ModeManaged {
			return fmt.Errorf("managed FlareSolverr was disabled while waiting for availability")
		}

		// Once a startup attempt has failed, don't make every waiting source call
		// sit through the supervisor's exponential backoff and another full probe.
		if !m.Running() && !m.downloading.Load() && m.errStr() != "" {
			return fmt.Errorf("managed FlareSolverr is unavailable")
		}

		if m.Installed() {
			running := m.Running()
			probeCtx, probeCancel := context.WithTimeout(waitCtx, 2*time.Second)
			healthy := m.pingLocal(probeCtx)
			probeCancel()
			if healthy && running && m.Running() && m.currentMode() == ModeManaged {
				return nil
			}
			if healthy && !running {
				// Do not wait forever for a different process to leave the managed
				// port; the user must close it or explicitly select External mode.
				return fmt.Errorf("another FlareSolverr service is using the managed port; close it or switch to External mode")
			}
		}
		select {
		case <-waitCtx.Done():
			if errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("managed FlareSolverr did not become ready within %s", timeout)
			}
			return waitCtx.Err()
		case <-ticker.C:
		}
	}
}

func (m *Manager) SolveHandler(prefix string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLoopback(r.RemoteAddr) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		ctx := r.Context()
		switch m.currentMode() {
		case ModeDisabled:
			http.Error(w, "cloudflare solver disabled", http.StatusServiceUnavailable)
			return
		case ModeManaged:
			release := m.beginManagedUse()
			defer release()
			if err := m.waitManagedReady(ctx); err != nil {
				http.Error(w, "flaresolverr unavailable: "+err.Error(), http.StatusBadGateway)
				return
			}
		}
		target := m.EffectiveURL()
		if target == "" {
			http.Error(w, "no solver url configured", http.StatusServiceUnavailable)
			return
		}
		sub := strings.TrimPrefix(r.URL.Path, prefix)
		if sub == "" {
			sub = "/"
		}
		out, err := http.NewRequestWithContext(ctx, r.Method, strings.TrimRight(target, "/")+sub, r.Body)
		if err != nil {
			http.Error(w, "bad proxy request", http.StatusBadGateway)
			return
		}
		if ct := r.Header.Get("Content-Type"); ct != "" {
			out.Header.Set("Content-Type", ct)
		}
		resp, err := (&http.Client{Timeout: 120 * time.Second}).Do(out)
		if err != nil {
			http.Error(w, "solver request failed: "+err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vs := range resp.Header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	})
}

func isLoopback(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

type logWriter struct{}

func (logWriter) Write(p []byte) (int, error) {
	log.Print("[flaresolverr] " + strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

type progressReader struct {
	r     io.Reader
	total int64
	read  int64
	pm    *atomic.Uint64
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.read += int64(n)
	if p.total > 0 {
		v := p.read * 1000 / p.total
		if v > 1000 {
			v = 1000
		}
		p.pm.Store(uint64(v))
	}
	return n, err
}

func extractTarGz(ctx context.Context, archivePath, dest string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		target, ok := safeJoin(dest, hdr.Name)
		if !ok {
			continue
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, os.FileMode(hdr.Mode)&0o777)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, contextReader{ctx: ctx, reader: tr}); err != nil {
				out.Close()
				return err
			}
			out.Close()
		}
	}
}

func extractZip(ctx context.Context, archivePath, dest string) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return err
	}
	defer zr.Close()
	for _, zf := range zr.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		target, ok := safeJoin(dest, zf.Name)
		if !ok {
			continue
		}
		if zf.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		rc, err := zf.Open()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
		if err != nil {
			rc.Close()
			return err
		}
		if _, err := io.Copy(out, contextReader{ctx: ctx, reader: rc}); err != nil {
			out.Close()
			rc.Close()
			return err
		}
		out.Close()
		rc.Close()
	}
	return nil
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

func safeJoin(base, name string) (string, bool) {
	clean := filepath.Clean("/" + strings.ReplaceAll(name, `\`, "/"))
	joined := filepath.Join(base, clean)
	if joined != base && !strings.HasPrefix(joined, base+string(os.PathSeparator)) {
		return "", false
	}
	return joined, true
}
