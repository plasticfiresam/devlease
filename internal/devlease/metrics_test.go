package devlease

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func serviceTestHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".devlease"), 0o700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(home, ".devlease", "config.yaml")
}

func TestServiceConfigReloadAndIndependentValidation(t *testing.T) {
	config := serviceTestHome(t)
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(config, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if value, err := idleShutdownSeconds(); err != nil || value != 3600 {
		t.Fatalf("default idle = %d, %v", value, err)
	}
	write("# settings\nidle_shutdown_minutes: 1 # live\nmemory_refresh_seconds: invalid\n")
	if value, err := idleShutdownSeconds(); err != nil || value != 60 {
		t.Fatalf("idle = %d, %v", value, err)
	}
	if value := memoryRefreshSeconds(); value != 5 {
		t.Fatalf("invalid memory = %d", value)
	}
	write("memory_refresh_seconds: 30\nidle_shutdown_minutes: invalid\n")
	if value := memoryRefreshSeconds(); value != 30 {
		t.Fatalf("live memory = %d", value)
	}
	if _, err := idleShutdownSeconds(); err == nil {
		t.Fatal("invalid idle policy authorized shutdown")
	}
	for _, value := range []string{"-1", "true", "1.5", "1\nidle_shutdown_minutes: 2", "1#comment", "1 # ok\nunknown: 4"} {
		write("idle_shutdown_minutes: " + value + "\n")
		if _, err := idleShutdownSeconds(); err == nil {
			t.Errorf("accepted %q", value)
		}
	}
	write("memory_refresh_seconds: 30\ridle_shutdown_minutes: 0\r")
	if value, err := idleShutdownSeconds(); err != nil || value != 0 || memoryRefreshSeconds() != 30 {
		t.Fatalf("CR-separated settings: idle = %d, %v", value, err)
	}
	write("idle_shutdown_minutes: 0\n")
	if value, err := idleShutdownSeconds(); err != nil || value != 0 {
		t.Fatalf("disabled = %d, %v", value, err)
	}
	for _, value := range []string{"0", "-1", "3.5", "1\nmemory_refresh_seconds: 2"} {
		write("memory_refresh_seconds: " + value + "\n")
		if memoryRefreshSeconds() != 5 {
			t.Errorf("accepted memory interval %q", value)
		}
	}
}

func processFixture() []byte {
	udid := "01234567-89AB-CDEF-0123-456789ABCDEF"
	pad := func(name string) string { return name + strings.Repeat(" ", 32-len(name)) }
	return []byte("  RSS EXEC                            ARGS\n" +
		fmt.Sprintf("   12 %s%s\n", pad("/bin/工具 My Tool"), "emulator -avd Pixel") +
		fmt.Sprintf("   18 %s%s\n", pad("/bin/工具 My Tool"), "qemu-system-arm -avd Pixel") +
		fmt.Sprintf("    7 %s%s\n", pad("/bin/devlease-worker-A"), "/CoreSimulator/Devices/"+udid+"/data") +
		fmt.Sprintf("    9 %s%s\n", pad("/bin/devlease-worker-B"), "other"))
}

func TestMetricsSharedSamplePartialFailureAndDiskCadence(t *testing.T) {
	serviceTestHome(t)
	clock := time.Unix(100, 0)
	commands := map[string]int{}
	diskCalls := 0
	free := int64(512)
	failRAM := false
	listing := processFixture()
	metrics := newHostMetrics()
	metrics.clock = func() time.Time { return clock }
	metrics.wall = func() float64 { return float64(clock.Unix()) }
	metrics.disk = func() (int64, int64, error) { diskCalls++; return 1024, free, nil }
	metrics.run = func(args []string, _ time.Duration) []byte {
		commands[args[0]]++
		switch args[0] {
		case "ps":
			return listing
		case "sysctl":
			if failRAM {
				return nil
			}
			return []byte("65536")
		case "vm_stat":
			return []byte("Pages free: 1.")
		default:
			t.Errorf("unexpected host probe: %v", args)
			return nil
		}
	}
	var wg sync.WaitGroup
	samples := make([]Row, 8)
	stamps := make([]*float64, 8)
	for i := range samples {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var err error
			samples[i], stamps[i], err = metrics.sample()
			if err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	if commands["ps"] != 1 || diskCalls != 1 {
		t.Fatalf("probes = %v, disks = %d", commands, diskCalls)
	}
	for _, stamp := range stamps {
		if stamp == nil || *stamp != 100 {
			t.Fatalf("stamp = %v", stamp)
		}
	}
	first := samples[0]
	usage := first["device_memory"].(map[string]int64)
	if usage["Pixel"] != 30*1024 || usage["01234567-89AB-CDEF-0123-456789ABCDEF"] != 7*1024 {
		t.Fatalf("usage = %v", usage)
	}
	top := first["top"].([]Row)
	if top[0].S("name") != "工具 My Tool" || top[0].I("rss") != 30*1024 || top[1].S("name") != "devlease-worker-B" {
		t.Fatalf("top = %v", top)
	}
	if first["memory"].(Row).I("used") != 49152 {
		t.Fatalf("RAM = %v", first["memory"])
	}
	clock = clock.Add(6 * time.Second)
	if _, _, err := metrics.sample(); err != nil {
		t.Fatal(err)
	}
	if commands["ps"] != 2 || diskCalls != 1 {
		t.Fatalf("probes = %v, disks = %d", commands, diskCalls)
	}
	clock = clock.Add(25 * time.Second)
	_, refreshed, err := metrics.sample()
	if err != nil {
		t.Fatal(err)
	}
	if diskCalls != 2 {
		t.Fatalf("disk calls = %d", diskCalls)
	}
	clock = clock.Add(31 * time.Second)
	free, failRAM = 128, true
	executable := "/bin/qemu-system-arm"
	listing = []byte("  RSS EXEC                            ARGS\n   42 " + executable + strings.Repeat(" ", 32-len(executable)) + "emulator -avd Pixel\n")
	partial, stamp, err := metrics.sample()
	if err != nil {
		t.Fatal(err)
	}
	if partial["device_memory"].(map[string]int64)["Pixel"] != 42*1024 {
		t.Fatalf("partial process usage = %v", partial["device_memory"])
	}
	if stamp == nil || *stamp != *refreshed || partial["memory"].(Row).I("used") != 49152 || partial["memory"].(Row).I("disk_free") != 128 {
		t.Fatalf("partial = %v, stamp = %v", partial, stamp)
	}
	if first["memory"].(Row).I("disk_free") != 512 {
		t.Fatal("published sample mutated")
	}
}

func TestMetricsHotIntervalAndFailedProbesAreThrottled(t *testing.T) {
	config := serviceTestHome(t)
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(config, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("memory_refresh_seconds: 60\n")
	metrics := newHostMetrics()
	clock := time.Unix(100, 0)
	metrics.clock = func() time.Time { return clock }
	metrics.disk = func() (int64, int64, error) { return 2048, 1024, nil }
	psCalls := 0
	metrics.run = func(args []string, _ time.Duration) []byte {
		if args[0] == "ps" {
			psCalls++
		}
		return nil
	}
	first, stamp, err := metrics.sample()
	if err != nil {
		t.Fatal(err)
	}
	if stamp != nil || first["memory"].(Row).I("total") != 0 || len(first["top"].([]Row)) != 0 {
		t.Fatalf("failed first sample = %v, %v", first, stamp)
	}
	clock = clock.Add(30 * time.Second)
	if _, _, err := metrics.sample(); err != nil {
		t.Fatal(err)
	}
	if psCalls != 1 {
		t.Fatalf("failed probe repeated: %d", psCalls)
	}
	write("memory_refresh_seconds: 30\n")
	if _, _, err := metrics.sample(); err != nil {
		t.Fatal(err)
	}
	if psCalls != 2 {
		t.Fatalf("live interval not used: %d", psCalls)
	}
}

func TestMetricsUnavailableProcessListingKeepsPreviousRSS(t *testing.T) {
	serviceTestHome(t)
	metrics := newHostMetrics()
	clock := time.Unix(100, 0)
	metrics.clock = func() time.Time { return clock }
	metrics.wall = func() float64 { return float64(clock.Unix()) }
	metrics.disk = func() (int64, int64, error) { return 1024, 512, nil }
	listing := processFixture()
	vm := []byte("Pages free: 1.")
	metrics.run = func(args []string, _ time.Duration) []byte {
		switch args[0] {
		case "sysctl":
			return []byte("65536")
		case "vm_stat":
			return vm
		case "ps":
			return listing
		}
		t.Fatalf("unexpected host command: %v", args)
		return nil
	}
	first, stamp, err := metrics.sample()
	if err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(5 * time.Second)
	listing = []byte("unexpected output\n")
	vm = []byte("Pages free: 2.")
	partial, partialStamp, err := metrics.sample()
	if err != nil {
		t.Fatal(err)
	}
	if partialStamp == nil || stamp == nil || *partialStamp != *stamp {
		t.Fatalf("partial timestamp changed: %v to %v", stamp, partialStamp)
	}
	if partial["memory"].(Row).I("used") != 32768 {
		t.Fatalf("partial RAM = %v", partial["memory"])
	}
	if partial["device_memory"].(map[string]int64)["Pixel"] != 30*1024 || len(partial["top"].([]Row)) != len(first["top"].([]Row)) {
		t.Fatalf("lost previous process sample: %v", partial)
	}
	clock = clock.Add(5 * time.Second)
	listing = processFixture()
	_, completeStamp, err := metrics.sample()
	if err != nil {
		t.Fatal(err)
	}
	if completeStamp == nil || *completeStamp != 110 {
		t.Fatalf("complete timestamp = %v", completeStamp)
	}
}

// TestMetricCommandHelper runs only in the isolated subprocess started below.
func TestMetricCommandHelper(t *testing.T) {
	mode := os.Getenv("DEVLEASE_METRIC_HELPER")
	if mode == "" {
		return
	}
	if _, err := os.Stdout.Write(processFixture()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(os.Getenv("DEVLEASE_METRIC_READY"), []byte("written"), 0o600); err != nil {
		t.Fatal(err)
	}
	if mode == "timeout" {
		time.Sleep(time.Minute)
	}
	os.Exit(7)
}

func TestMetricsFailedProcessCommandDiscardsPartialOutput(t *testing.T) {
	for _, mode := range []string{"exit", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			serviceTestHome(t)
			dir := t.TempDir()
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			helper := filepath.Join(dir, "ps")
			if err := os.Symlink(executable, helper); err != nil {
				t.Fatal(err)
			}
			ready := filepath.Join(dir, "ready")
			t.Setenv("DEVLEASE_METRIC_HELPER", mode)
			t.Setenv("DEVLEASE_METRIC_READY", ready)
			metrics := newHostMetrics()
			clock := time.Unix(100, 0)
			metrics.clock = func() time.Time { return clock }
			metrics.wall = func() float64 { return float64(clock.Unix()) }
			metrics.disk = func() (int64, int64, error) { return 1024, 512, nil }
			failed := false
			metrics.run = func(args []string, _ time.Duration) []byte {
				switch args[0] {
				case "sysctl":
					return []byte("65536")
				case "vm_stat":
					return []byte("Pages free: 1.")
				case "ps":
					if failed {
						return metricOutput([]string{helper, "-test.run=^TestMetricCommandHelper$"}, time.Second)
					}
					return []byte(" RSS EXEC ARGS\n  99 tool emulator -avd Previous\n")
				default:
					t.Fatalf("unexpected metric command: %v", args)
					return nil
				}
			}
			first, stamp, err := metrics.sample()
			if err != nil {
				t.Fatal(err)
			}
			failed = true
			clock = clock.Add(5 * time.Second)
			partial, partialStamp, err := metrics.sample()
			if err != nil {
				t.Fatal(err)
			}
			if data, err := os.ReadFile(ready); err != nil || string(data) != "written" {
				t.Fatalf("helper did not publish partial stdout before failing: %q, %v", data, err)
			}
			if stamp == nil || partialStamp == nil || *partialStamp != *stamp {
				t.Fatalf("failed process probe advanced timestamp: %v to %v", stamp, partialStamp)
			}
			for _, key := range []string{"device_memory", "top"} {
				if !reflect.DeepEqual(partial[key], first[key]) {
					t.Fatalf("failed process probe replaced %s: %v with %v", key, first[key], partial[key])
				}
			}
		})
	}
}

func TestProcessListingRejectsUnrecognizedHeader(t *testing.T) {
	for _, data := range []string{"", "PID COMMAND\n1 example", "RSS EXEC ARGS extra\n1 a b"} {
		if usage, top, ok := parseProcessListing([]byte(data), 8); ok || usage != nil || top != nil {
			t.Fatalf("accepted header %q", data)
		}
	}
}

func TestCacheCleaningIsWhitelistedAndNeverFollowsSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	victim := filepath.Join(outside, "keep")
	if err := os.WriteFile(victim, []byte("safe"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "f"), []byte(strings.Repeat("x", 5000)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	caches := newCacheStore([]cacheSpec{{Key: "test", Label: "t", Paths: []string{root}, Busy: []string{"fixture-builder"}}})
	caches.run = func(args []string, _ time.Duration) []byte {
		if args[0] == "ps" {
			return []byte("/test/fixture-builder --compile")
		}
		if len(args) != 3 || args[0] != "du" || args[1] != "-sk" || args[2] != root {
			t.Fatalf("host command forbidden: %v", args)
		}
		return []byte("8\t" + root)
	}
	if _, ok := caches.lookup("../etc"); ok {
		t.Fatal("untrusted cache accepted")
	}
	result, err := caches.clean("test", false)
	if err != nil {
		t.Fatal(err)
	}
	if result.S("status") != "busy" {
		t.Fatalf("busy = %v", result)
	}
	if _, err := os.Stat(filepath.Join(root, "sub", "f")); err != nil {
		t.Fatal("busy cache deleted")
	}
	result, err = caches.clean("test", true)
	if err != nil {
		t.Fatal(err)
	}
	if result.S("status") != "ok" {
		t.Fatalf("clean = %v", result)
	}
	children, err := os.ReadDir(root)
	if err != nil || len(children) != 0 {
		t.Fatalf("cache contents = %v, %v", children, err)
	}
	if data, err := os.ReadFile(victim); err != nil || string(data) != "safe" {
		t.Fatalf("symlink target changed: %q, %v", data, err)
	}
	linkRoot := filepath.Join(t.TempDir(), "cache")
	if err := os.Symlink(outside, linkRoot); err != nil {
		t.Fatal(err)
	}
	symlinkCache := newCacheStore([]cacheSpec{{Key: "link", Paths: []string{linkRoot}}})
	symlinkCache.run = func([]string, time.Duration) []byte { return nil }
	if _, err := symlinkCache.clean("link", true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatal("symlink cache root followed")
	}
}
