package devlease

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

func closeWebTestDB(t *testing.T, db *DB) {
	t.Helper()
	if err := db.Close(); err != nil {
		t.Errorf("close registry: %v", err)
	}
}

func isolatedWebHandler(t *testing.T) *webHandler {
	t.Helper()
	serviceTestHome(t)
	t.Setenv("DEVLEASE_DIR", filepath.Join(t.TempDir(), "state"))
	fixture := filepath.Join(t.TempDir(), "devices.json")
	if err := os.WriteFile(fixture, []byte(`{"devices":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEVLEASE_FAKE_FILE", fixture)
	db, err := openDB(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	closeWebTestDB(t, db)
	handler := newWebHandler()
	handler.caches = newCacheStore(nil)
	handler.caches.run = func(args []string, _ time.Duration) []byte {
		t.Errorf("host cache command forbidden: %v", args)
		return nil
	}
	handler.metrics.disk = func() (int64, int64, error) { return 1024, 512, nil }
	handler.metrics.run = func(args []string, _ time.Duration) []byte {
		switch args[0] {
		case "sysctl":
			return []byte("65536")
		case "vm_stat":
			return []byte("Pages free: 1.")
		case "ps":
			return []byte(" RSS EXEC ARGS\n")
		}
		t.Errorf("host metrics command forbidden: %v", args)
		return nil
	}
	return handler
}

func webRequest(handler http.Handler, method, path, host, header, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://127.0.0.1:7788"+path, strings.NewReader(body))
	req.Host = host
	if header != "" {
		req.Header.Set("X-Devlease", header)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	return response
}

func TestWebPostJSONFormatAndSizeBoundaries(t *testing.T) {
	handler := isolatedWebHandler(t)
	for _, tc := range []struct {
		name, body, message string
		status              int
		unknownLength       bool
	}{
		{"empty", "", "not found", 404, false},
		{"object", `{}`, "not found", 404, false},
		{"maximum", `{}` + strings.Repeat(" ", 16382), "not found", 404, false},
		{"maximum streamed", `{}` + strings.Repeat(" ", 16382), "not found", 404, true},
		{"oversize", `{}` + strings.Repeat(" ", 16383), "invalid request size", 400, false},
		{"oversize streamed", `{}` + strings.Repeat(" ", 16383), "invalid request size", 400, true},
		{"oversize malformed", strings.Repeat("{", 16385), "invalid request size", 400, false},
		{"null", `null`, "expected a JSON object", 400, false},
		{"array", `[]`, "expected a JSON object", 400, false},
		{"boolean", `true`, "expected a JSON object", 400, false},
		{"number", `1`, "expected a JSON object", 400, false},
		{"string", `"text"`, "expected a JSON object", 400, false},
		{"whitespace", " ", "invalid JSON request", 400, false},
		{"malformed", `{`, "invalid JSON request", 400, false},
		{"trailing object", `{} {}`, "invalid JSON request", 400, false},
		{"trailing scalar", `{} true`, "invalid JSON request", 400, false},
		{"invalid encoding", "{\"text\":\"\xff\"}", "invalid JSON request", 400, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest("POST", "http://localhost:7788/api/not-found", strings.NewReader(tc.body))
			request.Header.Set("X-Devlease", "1")
			if tc.unknownLength {
				request.ContentLength = -1
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			var body Row
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if response.Code != tc.status || body.S("error") != tc.message {
				t.Fatalf("POST = %d %s, want %d %q", response.Code, response.Body.String(), tc.status, tc.message)
			}
		})
	}
}

func TestWebUninstallRequiresIntegerGenerationAndTypedConfirmation(t *testing.T) {
	handler := isolatedWebHandler(t)
	const refresh = "Refresh apps before confirming removal."
	const confirm = "uninstall deletes application data; explicit confirmation is required"
	for _, tc := range []struct {
		name, body, message string
		status              int
	}{
		{"missing generation", `{"confirm":true,"app_id":"com.demo.app"}`, refresh, 400},
		{"null generation", `{"generation":null,"confirm":true}`, refresh, 400},
		{"boolean generation", `{"generation":true,"confirm":true}`, refresh, 400},
		{"string generation", `{"generation":"0","confirm":true}`, refresh, 400},
		{"decimal generation", `{"generation":0.0,"confirm":true}`, refresh, 400},
		{"exponent generation", `{"generation":0e0,"confirm":true}`, refresh, 400},
		{"array generation", `{"generation":[],"confirm":true}`, refresh, 400},
		{"object generation", `{"generation":{},"confirm":true}`, refresh, 400},
		{"missing confirmation", `{"generation":0}`, confirm, 400},
		{"null confirmation", `{"generation":0,"confirm":null}`, confirm, 400},
		{"false confirmation", `{"generation":0,"confirm":false}`, confirm, 400},
		{"string confirmation", `{"generation":0,"confirm":"true"}`, confirm, 400},
		{"number confirmation", `{"generation":0,"confirm":1}`, confirm, 400},
		{"array confirmation", `{"generation":0,"confirm":[true]}`, confirm, 400},
		{"object confirmation", `{"generation":0,"confirm":{}}`, confirm, 400},
		{"missing app id", `{"generation":0,"confirm":true}`, "malformed application ID", 500},
		{"null app id", `{"generation":0,"confirm":true,"app_id":null}`, "malformed application ID", 500},
		{"number app id", `{"generation":0,"confirm":true,"app_id":1}`, "malformed application ID", 500},
		{"array app id", `{"generation":0,"confirm":true,"app_id":["com.demo.app"]}`, "malformed application ID", 500},
		{"object app id", `{"generation":0,"confirm":true,"app_id":{"id":"com.demo.app"}}`, "malformed application ID", 500},
		{"valid integer", `{"generation":0,"confirm":true,"app_id":"com.demo.app"}`, "device is no longer installed", 400},
		{"large exact integer", `{"generation":9007199254740993,"confirm":true,"app_id":"com.demo.app"}`, "device is no longer installed", 400},
		{"negative integer", `{"generation":-1,"confirm":true,"app_id":"com.demo.app"}`, "device is no longer installed", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := webRequest(handler, "POST", "/api/devices/999/uninstall", "localhost:7788", "1", tc.body)
			var body Row
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if response.Code != tc.status || body.S("error") != tc.message {
				t.Fatalf("uninstall = %d %s, want %d %q", response.Code, response.Body.String(), tc.status, tc.message)
			}
		})
	}
	for _, action := range []string{"start", "shutdown", "apps"} {
		response := webRequest(handler, "POST", "/api/devices/999/"+action, "localhost:7788", "1", `{"generation":true}`)
		if response.Code != 400 || !strings.Contains(response.Body.String(), "device is no longer installed") {
			t.Fatalf("%s unexpectedly checks generation: %d %s", action, response.Code, response.Body.String())
		}
	}
}

func TestWebRejectsForeignHostsAndMissingCustomHeader(t *testing.T) {
	handler := isolatedWebHandler(t)
	for _, test := range []struct {
		method, host, header string
		status               int
	}{
		{"GET", "evil.example:7788", "", 403},
		{"GET", "localhost.evil:7788", "", 403},
		{"POST", "127.0.0.1:7788", "", 403},
		{"POST", "evil.example", "1", 403},
		{"POST", "localhost:7788", "0", 403},
		{"OPTIONS", "localhost:7788", "", 501},
	} {
		result := webRequest(handler, test.method, "/api/sync", test.host, test.header, "{}")
		if result.Code != test.status {
			t.Errorf("%+v: %d %s", test, result.Code, result.Body.String())
		}
		if result.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatal("CORS opened localhost service")
		}
	}
	for _, host := range []string{"127.0.0.1:7788", "localhost:7788", "[::1]:7788"} {
		result := webRequest(handler, "GET", "/", host, "", "")
		if result.Code != 200 || !strings.Contains(result.Body.String(), "devlease") {
			t.Fatalf("page: %d", result.Code)
		}
		if result.Body.String() != string(dashboardHTML) {
			t.Fatal("embedded panel changed")
		}
		if result.Header().Get("Cache-Control") != "no-store" || result.Header().Get("Content-Type") != "text/html; charset=utf-8" {
			t.Fatalf("headers: %v", result.Header())
		}
	}
}

func TestWebWhitelistAndCacheCleaning(t *testing.T) {
	handler := isolatedWebHandler(t)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "f"), []byte("contents"), 0o600); err != nil {
		t.Fatal(err)
	}
	handler.caches = newCacheStore([]cacheSpec{{Key: "test", Label: "Test", Paths: []string{root}}})
	handler.caches.run = func(args []string, _ time.Duration) []byte {
		if len(args) != 3 || args[0] != "du" || args[1] != "-sk" || args[2] != root {
			t.Fatalf("host cache command forbidden: %v", args)
		}
		return []byte("8\t" + root)
	}
	for _, path := range []string{"/api/caches/..%2F..%2Fetc/clean", "/api/caches/not-a-cache/clean"} {
		result := webRequest(handler, "POST", path, "localhost:7788", "1", "{}")
		if result.Code != 404 {
			t.Errorf("%s: %d", path, result.Code)
		}
	}
	result := webRequest(handler, "GET", "/api/caches?refresh=1", "localhost:7788", "", "")
	var listed []Row
	if err := json.Unmarshal(result.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].S("key") != "test" || listed[0]["paths"] != nil {
		t.Fatalf("cache listing: %v", listed)
	}
	result = webRequest(handler, "POST", "/api/caches/test/clean", "localhost:7788", "1", "{\"force\":true}")
	if result.Code != 200 {
		t.Fatalf("clean: %d %s", result.Code, result.Body.String())
	}
	children, err := os.ReadDir(root)
	if err != nil || len(children) != 0 {
		t.Fatalf("cache contents: %v %v", children, err)
	}
}

func TestWebStatePollingIsReadOnlyAndIndependentOfWriter(t *testing.T) {
	handler := isolatedWebHandler(t)
	db, err := openDB(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer closeWebTestDB(t, db)
	if err := db.Tx(func() error {
		if _, err := db.Exec("INSERT INTO devices(kind,native_id,name,profile,os) VALUES('ios','PHONE','Phone','phone','18')"); err != nil {
			return err
		}
		if _, err := db.Exec("INSERT INTO leases(device_id,holder,note,acquired_at,expires_at) VALUES(1,'test','demo',?,?)", now()-100, now()-10); err != nil {
			return err
		}
		_, err := db.Exec("INSERT INTO lease_events(lease_id,at,event) VALUES(1,?,'acquired')", now()-100)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	read := func() {
		t.Helper()
		result := webRequest(handler, "GET", "/api/state", "localhost:7788", "", "")
		if result.Code != 200 {
			t.Fatalf("state: %d %s", result.Code, result.Body.String())
		}
		var state Row
		if err := json.Unmarshal(result.Body.Bytes(), &state); err != nil {
			t.Fatal(err)
		}
		devices := state["devices"].([]any)
		if len(devices) != 1 || devices[0].(map[string]any)["lease"] == nil {
			t.Fatalf("expired lease reaped: %v", state)
		}
		if len(state["history"].([]any)) != 0 {
			t.Fatal("poll mutated history")
		}
		if result.Header().Get("X-Devlease-Metrics-At") == "" {
			t.Fatal("successful metrics stamp missing")
		}
	}
	read()
	if _, err := db.Exec("BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := db.Exec("ROLLBACK"); err != nil {
			t.Errorf("rollback writer: %v", err)
		}
	}()
	read()
	events, err := db.All("SELECT event FROM lease_events")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].S("event") != "acquired" {
		t.Fatalf("polling events = %v", events)
	}
}

func TestWebApprovalRecoversRegistrationWithoutRecreatingDevice(t *testing.T) {
	handler := isolatedWebHandler(t)
	db, err := openDB(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer closeWebTestDB(t, db)
	if err := db.Tx(func() error {
		_, err := db.Exec("INSERT INTO requests(kind,name,profile,os,holder,reason,status,created_at) VALUES('android','New','phone','38','test','test','pending',?)", now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	fake := os.Getenv("DEVLEASE_FAKE_FILE")
	ports := make([]int, 0)
	for port := 5554; port < 5700; port += 2 {
		ports = append(ports, port)
	}
	data, err := json.Marshal(Row{"devices": []Row{}, "busy_ports": ports})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fake, data, 0o600); err != nil {
		t.Fatal(err)
	}
	approve := func() Row {
		t.Helper()
		response := webRequest(handler, "POST", "/api/requests/1/approve", "localhost:7788", "1", "{}")
		if response.Code != 200 {
			t.Fatalf("approve = %d %s", response.Code, response.Body.String())
		}
		var body Row
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body
	}
	if result := approve(); result.S("status") != "approved" || !strings.Contains(result.S("result"), "registration") {
		t.Fatalf("pending registration = %v", result)
	}
	if result := approve(); result.S("status") != "approved" {
		t.Fatalf("retry registration = %v", result)
	}
	data, err = os.ReadFile(fake)
	if err != nil {
		t.Fatal(err)
	}
	var fixture Row
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	delete(fixture, "busy_ports")
	data, err = json.Marshal(fixture)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fake, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if result := approve(); result.S("status") != "created" {
		t.Fatalf("recovered registration = %v", result)
	}
	log, err := os.ReadFile(strings.TrimSuffix(fake, filepath.Ext(fake)) + ".log")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(log), "create New\n") != 1 {
		t.Fatalf("duplicate creation: %s", log)
	}
	response := webRequest(handler, "GET", "/api/state", "localhost:7788", "", "")
	var state Row
	if err := json.Unmarshal(response.Body.Bytes(), &state); err != nil {
		t.Fatal(err)
	}
	requests := state["requests"].([]any)
	if len(requests) != 1 || requests[0].(map[string]any)["status"] != "created" {
		t.Fatalf("requests = %v", requests)
	}
}

func TestWebReleaseRecordsWebSourceAndMapsBadRequests(t *testing.T) {
	handler := isolatedWebHandler(t)
	db, err := openDB(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer closeWebTestDB(t, db)
	if err := db.Tx(func() error {
		if _, err := db.Exec("INSERT INTO devices(kind,native_id,name,profile) VALUES('ios','PHONE','Phone','phone')"); err != nil {
			return err
		}
		_, err := db.Exec("INSERT INTO leases(device_id,holder,acquired_at,expires_at) VALUES(1,'test',?,?)", now(), now()+3600)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	response := webRequest(handler, "POST", "/api/leases/1/release", "localhost:7788", "1", "{}")
	if response.Code != 200 {
		t.Fatalf("release = %d %s", response.Code, response.Body.String())
	}
	var released Row
	if err := json.Unmarshal(response.Body.Bytes(), &released); err != nil {
		t.Fatal(err)
	}
	if released.I("lease") != 1 || released.S("kind") != "ios" || released.S("id") != "PHONE" || released.S("holder") != "test" {
		t.Fatalf("release JSON contract changed: %v", released)
	}
	if _, exists := released["Lease"]; exists {
		t.Fatalf("release exposed Go field names: %v", released)
	}
	lease, err := db.One("SELECT released_at FROM leases WHERE id=1")
	if err != nil {
		t.Fatal(err)
	}
	if lease["released_at"] == nil {
		t.Fatal("web release retained lease")
	}
	event, err := db.One("SELECT source FROM lease_events WHERE lease_id=1 AND event='cleanup-completed'")
	if err != nil {
		t.Fatal(err)
	}
	if event == nil || event.S("source") != "web" {
		t.Fatalf("release event = %v", event)
	}
	for _, path := range []string{"/api/leases/999/release", "/api/requests/999/approve"} {
		response = webRequest(handler, "POST", path, "localhost:7788", "1", "{}")
		if response.Code != 400 {
			t.Errorf("%s = %d %s", path, response.Code, response.Body.String())
		}
	}
	response = webRequest(handler, "POST", "/api/sync", "localhost:7788", "1", "{}")
	if response.Code != 200 {
		t.Fatalf("sync = %d %s", response.Code, response.Body.String())
	}
}

func TestWebDiscoveryShutsDownOnlyBootedUnleasedDevicesAfterOneHour(t *testing.T) {
	serviceTestHome(t)
	t.Setenv("DEVLEASE_DIR", filepath.Join(t.TempDir(), "state"))
	fixture := filepath.Join(t.TempDir(), "devices.json")
	devices := []Row{
		{"kind": "ios", "native_id": "PHONE", "name": "Phone", "profile": "phone", "os": "18", "booted": true},
		{"kind": "ios", "native_id": "PAD", "name": "Pad", "profile": "tablet", "os": "18", "booted": true},
		{"kind": "ios", "native_id": "OLD", "name": "Old", "profile": "phone", "os": "17", "booted": false},
		{"kind": "android", "native_id": "Pixel", "name": "Pixel", "profile": "phone", "os": "35", "booted": true, "running_port": 5554},
		{"kind": "android", "native_id": "Tablet", "name": "Tablet", "profile": "tablet", "os": "35", "booted": true, "running_port": 5556},
		{"kind": "android", "native_id": "Cold", "name": "Cold", "profile": "phone", "os": "34", "booted": false},
	}
	data, err := json.Marshal(Row{"devices": devices})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixture, data, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEVLEASE_FAKE_FILE", fixture)
	db, err := openDB(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer closeWebTestDB(t, db)
	if err := db.Tx(func() error {
		for _, device := range []Row{devices[1], devices[4]} {
			if _, err := db.Exec("INSERT INTO devices(kind,native_id,name,profile,os) VALUES(?,?,?,?,?)",
				device.S("kind"), device.S("native_id"), device.S("name"), device.S("profile"), device.S("os")); err != nil {
				return err
			}
			if _, err := db.Exec(`INSERT INTO leases(device_id,holder,acquired_at,expires_at)
				SELECT id,'test',?,? FROM devices WHERE kind=? AND native_id=?`,
				now(), now()+7200, device.S("kind"), device.S("native_id")); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	start := time.Unix(100, 0)
	clock := start
	worker := newWebRegistryDiscovery()
	worker.clock = func() time.Time { return clock }
	logPath := strings.TrimSuffix(fixture, filepath.Ext(fixture)) + ".log"
	readLog := func() []string {
		t.Helper()
		data, err := os.ReadFile(logPath)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		return strings.FieldsFunc(strings.TrimSpace(string(data)), func(r rune) bool { return r == '\n' })
	}
	waits := 0
	worker.wait = func(_ context.Context, delay time.Duration) bool {
		waits++
		if delay <= 0 || delay > 30*time.Second {
			t.Fatalf("unexpected discovery delay: %s", delay)
		}
		if clock.Sub(start) <= time.Hour {
			if log := readLog(); len(log) != 0 {
				t.Fatalf("shutdown before strictly exceeding one hour at %s: %v", clock.Sub(start), log)
			}
		} else {
			return false
		}
		if waits > 123 {
			t.Fatal("discovery worker did not advance")
		}
		clock = clock.Add(delay)
		return true
	}
	// The production discovery loop runs without an HTTP listener or request.
	// Only its clocks and waits change; discovery and shutdown use the Fake SDK.
	worker.run(context.Background())
	log := readLog()
	sort.Strings(log)
	if want := []string{"shutdown PHONE", "shutdown Pixel"}; !reflect.DeepEqual(log, want) {
		t.Fatalf("shutdown log = %v, want %v", log, want)
	}
	registered, err := db.All("SELECT native_id FROM devices WHERE present=1")
	if err != nil {
		t.Fatal(err)
	}
	if len(registered) != len(devices) {
		t.Fatalf("worker discovered %d devices, want %d", len(registered), len(devices))
	}
	leases, err := db.All("SELECT released_at FROM leases")
	if err != nil {
		t.Fatal(err)
	}
	if len(leases) != 2 || leases[0]["released_at"] != nil || leases[1]["released_at"] != nil {
		t.Fatalf("discovery altered active leases: %v", leases)
	}
}

func TestWebDiscoveryRetriesFailedScansAfterThirtySeconds(t *testing.T) {
	serviceTestHome(t)
	t.Setenv("DEVLEASE_DIR", filepath.Join(t.TempDir(), "state"))
	fixture := filepath.Join(t.TempDir(), "devices.json")
	if err := os.WriteFile(fixture, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEVLEASE_FAKE_FILE", fixture)
	worker := newWebRegistryDiscovery()
	worker.clock = func() time.Time { return time.Unix(100, 0) }
	worker.wait = func(_ context.Context, delay time.Duration) bool {
		if delay != 30*time.Second {
			t.Fatalf("failed scan retry = %s, want 30s", delay)
		}
		return false
	}
	worker.run(context.Background())
}

func TestWebMetricsRemainSharedAcrossActualRequests(t *testing.T) {
	handler := isolatedWebHandler(t)
	clock := time.Unix(100, 0)
	handler.metrics.clock = func() time.Time { return clock }
	config := filepath.Join(homeDir(), ".devlease", "config.yaml")
	if err := os.WriteFile(config, []byte("memory_refresh_seconds: 60\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	psCalls := 0
	handler.metrics.run = func(args []string, _ time.Duration) []byte {
		switch args[0] {
		case "sysctl":
			return []byte("65536")
		case "vm_stat":
			return []byte("Pages free: 1.")
		case "ps":
			psCalls++
			return []byte(" RSS EXEC ARGS\n")
		}
		t.Fatalf("host command forbidden: %v", args)
		return nil
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	for range 2 {
		response, err := http.Get(server.URL + "/api/state")
		if err != nil {
			t.Fatal(err)
		}
		_, readErr := io.Copy(io.Discard, response.Body)
		closeErr := response.Body.Close()
		if readErr != nil || closeErr != nil {
			t.Fatalf("read state response: %v; close: %v", readErr, closeErr)
		}
		if response.StatusCode != 200 {
			t.Fatalf("state status = %d", response.StatusCode)
		}
	}
	if psCalls != 1 {
		t.Fatalf("process scans = %d", psCalls)
	}
	clock = clock.Add(30 * time.Second)
	if err := os.WriteFile(config, []byte("memory_refresh_seconds: 30\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	result := webRequest(handler, "GET", "/api/state", "localhost:7788", "", "")
	if result.Code != 200 || psCalls != 2 {
		t.Fatalf("live setting: %d, scans %d", result.Code, psCalls)
	}
}
