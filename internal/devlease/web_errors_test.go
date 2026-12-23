package devlease

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func webErrorResult(t *testing.T, response *httptest.ResponseRecorder, status int, message string) {
	t.Helper()
	var body Row
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if response.Code != status || len(body) != 1 || !strings.Contains(body.S("error"), message) {
		t.Fatalf("response = %d %s, want %d error containing %q", response.Code, response.Body.String(), status, message)
	}
	if response.Header().Get("Content-Type") != "application/json" || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("error response headers = %v", response.Header())
	}
	if response.Header().Get("Content-Length") != strconv.Itoa(response.Body.Len()) {
		t.Fatalf("incorrect error response length: %v", response.Header())
	}
	if response.Header().Get("X-Devlease-Metrics-At") != "" {
		t.Fatal("error response advertises a successful metrics sample")
	}
}

func TestWebRegistryUnavailableReturnsErrorsForReadsAndWrites(t *testing.T) {
	handler := isolatedWebHandler(t)
	parent := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(parent, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEVLEASE_DIR", filepath.Join(parent, "registry"))
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/state"},
		{http.MethodPost, "/api/sync"},
	} {
		t.Run(tc.method, func(t *testing.T) {
			response := webRequest(handler, tc.method, tc.path, "localhost:7788", "1", "{}")
			webErrorResult(t, response, http.StatusInternalServerError, parent)
		})
	}
	if data, err := os.ReadFile(parent); err != nil || string(data) != "keep" {
		t.Fatalf("registry failure changed the parent file: %q, %v", data, err)
	}
}

func TestWebOversizedIdentifiersAreBadRequests(t *testing.T) {
	handler := isolatedWebHandler(t)
	id := strings.Repeat("9", 100)
	for _, tc := range []struct{ path, message string }{
		{"/api/devices/" + id + "/start", "invalid device id"},
		{"/api/leases/" + id + "/release", "invalid lease id"},
		{"/api/requests/" + id + "/approve", "invalid request id"},
	} {
		t.Run(tc.message, func(t *testing.T) {
			response := webRequest(handler, http.MethodPost, tc.path, "localhost:7788", "1", "{}")
			webErrorResult(t, response, http.StatusBadRequest, tc.message)
		})
	}
}

func TestWebInterruptedRequestBodyCannotRunCacheCleanup(t *testing.T) {
	handler := isolatedWebHandler(t)
	root := t.TempDir()
	file := filepath.Join(root, "keep")
	if err := os.WriteFile(file, []byte("cached"), 0o600); err != nil {
		t.Fatal(err)
	}
	handler.caches.specs = []cacheSpec{{Key: "fixture", Paths: []string{root}}}
	request := httptest.NewRequest(http.MethodPost, "http://localhost:7788/api/caches/fixture/clean", nil)
	request.Header.Set("X-Devlease", "1")
	request.ContentLength = -1
	request.Body = io.NopCloser(iotest.ErrReader(errors.New("request stream interrupted")))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	webErrorResult(t, response, http.StatusBadRequest, "invalid JSON request")
	if data, err := os.ReadFile(file); err != nil || string(data) != "cached" {
		t.Fatalf("interrupted request cleaned the cache: %q, %v", data, err)
	}
}

func TestWebDiskProbeFailureReturnsErrorAndCanRecover(t *testing.T) {
	handler := isolatedWebHandler(t)
	handler.metrics.clock = func() time.Time { return time.Unix(100, 0) }
	handler.metrics.wall = func() float64 { return 100 }
	handler.metrics.disk = func() (int64, int64, error) {
		return 0, 0, errors.New("disk probe unavailable")
	}
	response := webRequest(handler, http.MethodGet, "/api/state", "localhost:7788", "", "")
	webErrorResult(t, response, http.StatusInternalServerError, "disk probe unavailable")
	handler.metrics.disk = func() (int64, int64, error) { return 4096, 1024, nil }
	response = webRequest(handler, http.MethodGet, "/api/state", "localhost:7788", "", "")
	var body struct {
		Memory struct {
			DiskTotal int64 `json:"disk_total"`
			DiskFree  int64 `json:"disk_free"`
		} `json:"memory"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || body.Memory.DiskTotal != 4096 || body.Memory.DiskFree != 1024 {
		t.Fatalf("recovered state = %d %s", response.Code, response.Body.String())
	}
	if response.Header().Get("X-Devlease-Metrics-At") != "100" {
		t.Fatalf("recovered metrics timestamp = %q", response.Header().Get("X-Devlease-Metrics-At"))
	}
}

func TestWebInvalidConfigurationUsesFiveSecondMetricsFallback(t *testing.T) {
	for _, mode := range []string{"invalid UTF-8", "configuration is a directory"} {
		t.Run(mode, func(t *testing.T) {
			handler := isolatedWebHandler(t)
			config := filepath.Join(homeDir(), ".devlease", "config.yaml")
			if mode == "invalid UTF-8" {
				if err := os.WriteFile(config, []byte("memory_refresh_seconds: 1\n#\xff\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Mkdir(config, 0o700); err != nil {
				t.Fatal(err)
			}
			clock := time.Unix(100, 0)
			handler.metrics.clock = func() time.Time { return clock }
			handler.metrics.wall = func() float64 { return float64(clock.Unix()) }
			for _, tc := range []struct {
				at    int64
				stamp string
			}{{100, "100"}, {104, "100"}, {105, "105"}} {
				clock = time.Unix(tc.at, 0)
				response := webRequest(handler, http.MethodGet, "/api/state", "localhost:7788", "", "")
				if response.Code != http.StatusOK || response.Header().Get("X-Devlease-Metrics-At") != tc.stamp {
					t.Fatalf("state at %d = %d, stamp %q, body %s", tc.at, response.Code, response.Header().Get("X-Devlease-Metrics-At"), response.Body.String())
				}
			}
		})
	}
}

func TestWebIdlePolicyOverflowDoesNotAuthorizeShutdown(t *testing.T) {
	db, monitor, clock, stopped := idleTestDB(t, false)
	idleScan(t, monitor, db, "ios")
	config := filepath.Join(homeDir(), ".devlease", "config.yaml")
	minutes := strconv.Itoa(int(^uint(0) >> 1))
	if err := os.WriteFile(config, []byte("idle_shutdown_minutes: "+minutes+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	*clock = clock.Add(4000 * time.Second)
	if _, err := monitor.scan(db, "ios"); err == nil || !strings.Contains(err.Error(), "idle_shutdown_minutes is too large") {
		t.Fatalf("overflowing idle policy = %v", err)
	}
	if stopped() != 0 {
		t.Fatal("overflowing timeout authorized shutdown")
	}
	if err := os.WriteFile(config, []byte("idle_shutdown_minutes: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	idleScan(t, monitor, db, "ios")
	if stopped() != 0 {
		t.Fatal("invalid-policy observation time counted after configuration recovery")
	}
	*clock = clock.Add(61 * time.Second)
	idleScan(t, monitor, db, "ios")
	if stopped() != 1 {
		t.Fatalf("recovered policy shutdowns = %d, want 1", stopped())
	}
}

func TestWebInvalidMemoryMeasurementsDoNotPublishFreshSamples(t *testing.T) {
	for _, tc := range []struct {
		name, vm string
		total    int64
		stamp    string
	}{
		{"zero page size", "page size of 0 bytes\nPages free: 1.\n", 0, ""},
		{"overflowing page size", "page size of 9223372036854775808 bytes\nPages free: 1.\n", 0, ""},
		{"overflowing page count", "page size of 4096 bytes\nPages free: 9223372036854775808.\n", 0, ""},
		{"overflowing byte count", "page size of 4096 bytes\nPages free: 2251799813685248.\n", 0, ""},
		{"available exceeds total", "page size of 4096 bytes\nPages free: 100.\n", 65536, "100"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := isolatedWebHandler(t)
			handler.metrics.wall = func() float64 { return 100 }
			run := handler.metrics.run
			handler.metrics.run = func(args []string, timeout time.Duration) []byte {
				if args[0] == "vm_stat" {
					return []byte(tc.vm)
				}
				return run(args, timeout)
			}
			response := webRequest(handler, http.MethodGet, "/api/state", "localhost:7788", "", "")
			var body struct {
				Memory struct {
					Total int64 `json:"total"`
					Used  int64 `json:"used"`
				} `json:"memory"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if response.Code != http.StatusOK || body.Memory.Total != tc.total || body.Memory.Used != 0 {
				t.Fatalf("memory state = %d %s", response.Code, response.Body.String())
			}
			if response.Header().Get("X-Devlease-Metrics-At") != tc.stamp {
				t.Fatalf("memory timestamp = %q, want %q", response.Header().Get("X-Devlease-Metrics-At"), tc.stamp)
			}
		})
	}
}

func TestWebCommandCachePreservesWarningsAndReportsFailures(t *testing.T) {
	for _, tc := range []struct {
		name, script, status string
		httpStatus           int
	}{
		{"warning", "printf '  fixture warning\\n' >&2", "ok", http.StatusOK},
		{"exit failure", "printf '  fixture warning\\n' >&2\nexit 7", "failed", http.StatusOK},
		{"missing SDK command", "", "", http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := isolatedWebHandler(t)
			bin := t.TempDir()
			t.Setenv("PATH", bin)
			if tc.script != "" {
				backendTestTool(t, filepath.Join(bin, "xcrun"), "[ \"$*\" = 'simctl delete unavailable' ] || exit 99\n"+tc.script)
			}
			handler.caches = newCacheStore(defaultCacheSpecs())
			response := webRequest(handler, http.MethodPost, "/api/caches/simulators-unavailable/clean", "localhost:7788", "1", "{}")
			if tc.httpStatus != http.StatusOK {
				webErrorResult(t, response, tc.httpStatus, "xcrun")
				return
			}
			var body Row
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if response.Code != tc.httpStatus || body.S("status") != tc.status || body.S("error") != "fixture warning" || body["freed"] != float64(0) {
				t.Fatalf("command cache response = %d %s", response.Code, response.Body.String())
			}
		})
	}
}

func TestWebCacheInvalidParentReportsFailureWithoutDeletingIt(t *testing.T) {
	handler := isolatedWebHandler(t)
	parent := filepath.Join(t.TempDir(), "cache-parent")
	if err := os.WriteFile(parent, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(parent, "cache")
	handler.caches.specs = []cacheSpec{{Key: "fixture", Paths: []string{root}}}
	response := webRequest(handler, http.MethodPost, "/api/caches/fixture/clean", "localhost:7788", "1", "{}")
	webErrorResult(t, response, http.StatusInternalServerError, root)
	if data, err := os.ReadFile(parent); err != nil || string(data) != "keep" {
		t.Fatalf("failed cleanup changed its parent file: %q, %v", data, err)
	}
}
