package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

//go:embed src/devlease/dashboard.html
var dashboardHTML []byte

var (
	webReleasePath  = regexp.MustCompile(`^/api/leases/([0-9]+)/release$`)
	webDecisionPath = regexp.MustCompile(`^/api/requests/([0-9]+)/(approve|reject)$`)
	webCachePath    = regexp.MustCompile(`^/api/caches/([\w-]+)/clean$`)
	webDevicePath   = regexp.MustCompile(`^/api/devices/([0-9]+)/(start|shutdown|apps|uninstall)$`)
)

type webHandler struct {
	metrics *hostMetrics
	caches  *cacheStore
}

func newWebHandler() *webHandler {
	return &webHandler{metrics: newHostMetrics(), caches: newCacheStore(defaultCacheSpecs())}
}

func trustedWebHost(host string) bool {
	if at := strings.LastIndexByte(host, ':'); at >= 0 {
		host = host[:at]
	}
	return host == "127.0.0.1" || host == "localhost" || host == "[::1]"
}

func webSend(w http.ResponseWriter, status int, body any, ctype string, stamp *float64) {
	var data []byte
	if raw, ok := body.([]byte); ok {
		data = raw
	} else {
		var err error
		data, err = json.Marshal(body)
		if err != nil {
			status = http.StatusInternalServerError
			data = []byte(`{"error":"cannot serialize response"}`)
			ctype = "application/json"
		}
	}
	w.Header().Set("Server", "devlease")
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Cache-Control", "no-store")
	if stamp != nil {
		w.Header().Set("X-Devlease-Metrics-At", strconv.FormatFloat(*stamp, 'f', -1, 64))
	}
	w.WriteHeader(status)
	// Headers are committed; a disconnected browser cannot receive an error.
	_, _ = w.Write(data)
}

func webJSON(w http.ResponseWriter, status int, body any) {
	webSend(w, status, body, "application/json", nil)
}

func webError(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	if isBad(err) {
		code = http.StatusBadRequest
	}
	webJSON(w, code, Row{"error": err.Error()})
}

// Match Python's truthiness for the existing force field, including old clients
// that send 1 instead of true. No request can supply a path or a command.
func webTruthy(value any) bool {
	switch value := value.(type) {
	case nil:
		return false
	case bool:
		return value
	case float64:
		return value != 0
	case json.Number:
		number, _ := strconv.ParseFloat(string(value), 64)
		return number != 0
	case string:
		return value != ""
	case []any:
		return len(value) > 0
	case map[string]any:
		return len(value) > 0
	default:
		return true
	}
}

// ServeHTTP preserves the local panel's host and custom-header protections.
// Browser input selects fixed operations, never filesystem paths or commands.
func (h *webHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		webJSON(w, http.StatusNotImplemented, Row{"error": "unsupported method"})
		return
	}
	if !trustedWebHost(r.Host) {
		message := "bad host"
		if r.Method == http.MethodPost {
			message = "forbidden"
		}
		webJSON(w, http.StatusForbidden, Row{"error": message})
		return
	}
	path := r.URL.RequestURI()
	if r.Method == http.MethodGet {
		h.get(w, path)
		return
	}
	if r.Header.Get("X-Devlease") != "1" {
		webJSON(w, http.StatusForbidden, Row{"error": "forbidden"})
		return
	}
	h.post(w, r, path)
}

func (h *webHandler) get(w http.ResponseWriter, path string) {
	switch {
	case path == "/":
		webSend(w, http.StatusOK, dashboardHTML, "text/html; charset=utf-8", nil)
	case path == "/api/state":
		h.sendState(w)
	case strings.HasPrefix(path, "/api/caches"):
		webJSON(w, http.StatusOK, h.caches.list(strings.Contains(path, "refresh=1")))
	default:
		webJSON(w, http.StatusNotFound, Row{"error": "not found"})
	}
}

// sendState takes a read-only registry snapshot; polling never reaps leases,
// discovers devices, or performs shutdown.
func (h *webHandler) sendState(w http.ResponseWriter) {
	db, err := openDB(time.Second)
	if err != nil {
		webError(w, err)
		return
	}
	defer closeWebDB(db)
	data, err := state(db)
	if err != nil {
		webError(w, err)
		return
	}
	metrics, stamp, err := h.metrics.sample()
	if err != nil {
		webError(w, err)
		return
	}
	for key, value := range metrics {
		data[key] = value
	}
	webSend(w, http.StatusOK, data, "application/json", stamp)
}

// webPostBody preserves integer syntax for uninstall generations. A float,
// boolean or string must never become a valid inventory generation.
func webPostBody(w http.ResponseWriter, r *http.Request) (map[string]any, error) {
	const limit = 16384
	if r.ContentLength > limit {
		return nil, bad("invalid request size")
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, bad("invalid request size")
		}
		return nil, bad("invalid JSON request")
	}
	if len(raw) == 0 {
		return map[string]any{}, nil
	}
	if !utf8.Valid(raw) {
		return nil, bad("invalid JSON request")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, bad("invalid JSON request")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, bad("invalid JSON request")
	}
	body, ok := value.(map[string]any)
	if !ok {
		return nil, bad("expected a JSON object")
	}
	return body, nil
}

func (h *webHandler) post(w http.ResponseWriter, r *http.Request, path string) {
	body, err := webPostBody(w, r)
	if err != nil {
		webError(w, err)
		return
	}
	if match := webCachePath.FindStringSubmatch(path); match != nil {
		h.cleanCache(w, match[1], webTruthy(body["force"]))
		return
	}
	releaseMatch, decisionMatch := webReleasePath.FindStringSubmatch(path), webDecisionPath.FindStringSubmatch(path)
	deviceMatch := webDevicePath.FindStringSubmatch(path)
	if releaseMatch == nil && decisionMatch == nil && deviceMatch == nil && path != "/api/sync" {
		webJSON(w, http.StatusNotFound, Row{"error": "not found"})
		return
	}
	db, err := openDB(time.Second)
	if err != nil {
		webError(w, err)
		return
	}
	defer closeWebDB(db)
	var result any
	if deviceMatch != nil {
		result, err = webDeviceAction(db, deviceMatch, body)
	} else {
		result, err = webRegistryAction(db, releaseMatch, decisionMatch)
	}
	if err != nil {
		if path == "/api/sync" {
			webJSON(w, http.StatusInternalServerError, Row{"error": err.Error()})
		} else {
			webError(w, err)
		}
		return
	}
	webJSON(w, http.StatusOK, result)
}

func webDeviceAction(db *DB, match []string, body map[string]any) (Row, error) {
	id, err := strconv.Atoi(match[1])
	if err != nil {
		return nil, bad("invalid device id")
	}
	op := deviceOperation{Action: match[2]}
	op.AppID, _ = body["app_id"].(string)
	op.Confirm, _ = body["confirm"].(bool)
	if op.Action == "uninstall" {
		number, ok := body["generation"].(json.Number)
		if !ok {
			return nil, bad("Refresh apps before confirming removal.")
		}
		generation, err := strconv.Atoi(string(number))
		if err != nil {
			return nil, bad("Refresh apps before confirming removal.")
		}
		op.Generation = &generation
	}
	return operateDevice(db, id, op)
}

func (h *webHandler) cleanCache(w http.ResponseWriter, key string, force bool) {
	if _, ok := h.caches.lookup(key); !ok {
		webJSON(w, http.StatusNotFound, Row{"error": "unknown cache"})
		return
	}
	result, err := h.caches.clean(key, force)
	if err != nil {
		webError(w, err)
		return
	}
	webJSON(w, http.StatusOK, result)
}

// webRegistryAction leaves typed lease JSON and request Rows intact at the HTTP
// boundary; their field names are part of the existing panel contract.
func webRegistryAction(db *DB, releaseMatch, decisionMatch []string) (any, error) {
	switch {
	case releaseMatch != nil:
		id, err := strconv.Atoi(releaseMatch[1])
		if err != nil {
			return nil, bad("invalid lease id")
		}
		return release(db, id, true, "web")
	case decisionMatch != nil:
		id, err := strconv.Atoi(decisionMatch[1])
		if err != nil {
			return nil, bad("invalid request id")
		}
		return decide(db, id, decisionMatch[2] == "approve")
	default:
		for _, kind := range kinds {
			if err := refreshDevices(db, kind); err != nil {
				return nil, fmt.Errorf("%s: %w", kind, err)
			}
		}
		return Row{"status": "ok"}, nil
	}
}

func reportWebError(format string, args ...any) {
	// Diagnostics are best effort; stderr may be closed during service teardown.
	_, _ = fmt.Fprintf(os.Stderr, format, args...)
}

func closeWebDB(db *DB) {
	if err := db.Close(); err != nil {
		reportWebError("devlease: cannot close registry: %v\n", err)
	}
}

func serve(port int) error {
	listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return err
	}
	defer func() {
		// Serve also closes the listener; release it if setup fails before Serve.
		_ = listener.Close()
	}()
	server := &http.Server{Handler: newWebHandler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if _, err := fmt.Printf("devlease: http://127.0.0.1:%d\n", listener.Addr().(*net.TCPAddr).Port); err != nil {
		return err
	}
	go maintainWebRegistry(ctx)
	go rescanWebRegistry(ctx)
	go func() {
		<-ctx.Done()
		if err := server.Close(); err != nil {
			reportWebError("devlease: cannot close HTTP server: %v\n", err)
		}
	}()
	err = server.Serve(listener)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func webWait(ctx context.Context, delay time.Duration) bool {
	if delay < 0 {
		delay = 0
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func maintainWebRegistry(ctx context.Context) {
	for ctx.Err() == nil {
		db, err := openDB(time.Second)
		if err == nil {
			err = errors.Join(maintain(db, "serve"), db.Close())
		}
		if err != nil {
			reportWebError("devlease: registry maintenance failed: %v\n", err)
		}
		if !webWait(ctx, 3*time.Second) {
			return
		}
	}
}

// webRegistryDiscovery schedules scans independently of dashboard traffic.
// The same clock governs both scan scheduling and idle observation.
type webRegistryDiscovery struct {
	clock func() time.Time
	wait  func(context.Context, time.Duration) bool
}

func newWebRegistryDiscovery() *webRegistryDiscovery {
	return &webRegistryDiscovery{clock: time.Now, wait: webWait}
}

func rescanWebRegistry(ctx context.Context) {
	newWebRegistryDiscovery().run(ctx)
}

// scan translates the monitor's absolute discovery timestamp into the worker's
// clock domain. This keeps scheduling elapsed time and idle observation aligned
// without changing registry timestamps or inferring idle time from downtime.
func (d *webRegistryDiscovery) scan(monitor *idleMonitor, kind string) (time.Time, error) {
	db, err := openDB(time.Second)
	if err != nil {
		return time.Time{}, err
	}
	next, scanErr := monitor.scan(db, kind)
	if err := errors.Join(scanErr, db.Close()); err != nil {
		return time.Time{}, err
	}
	return d.clock().Add(seconds(min(30, max(0, next-now())))), nil
}

func (d *webRegistryDiscovery) run(ctx context.Context) {
	due := make(map[string]time.Time, len(kinds))
	monitor := newIdleMonitor()
	monitor.clock = d.clock
	for ctx.Err() == nil {
		for _, kind := range kinds {
			if ctx.Err() != nil {
				return
			}
			if d.clock().Before(due[kind]) {
				continue
			}
			next, err := d.scan(monitor, kind)
			if err != nil {
				// An observation gap resets only the affected platform.
				delete(monitor.observations, kind)
				reportWebError("devlease: cannot scan %s for idle devices: %v\n", kind, err)
				next = d.clock().Add(30 * time.Second)
			}
			due[kind] = next
		}
		next := due[kinds[0]]
		for _, kind := range kinds[1:] {
			if due[kind].Before(next) {
				next = due[kind]
			}
		}
		if !d.wait(ctx, max(0, next.Sub(d.clock()))) {
			return
		}
	}
}
