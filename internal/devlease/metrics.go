package devlease

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

type metricCommand func([]string, time.Duration) []byte

// metricOutput returns nil on failure and a non-nil slice on success. A
// timed-out ps can already have printed a valid header and some process rows.
func metricOutput(args []string, timeout time.Duration) []byte {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	command := exec.CommandContext(ctx, args[0], args[1:]...)
	// A descendant retaining stdout must not extend the probe indefinitely.
	command.WaitDelay = 100 * time.Millisecond
	output, err := command.Output()
	if err != nil || ctx.Err() != nil {
		return nil
	}
	if output == nil {
		return []byte{}
	}
	return output
}

var (
	vmPageSizePattern      = regexp.MustCompile(`page size of ([0-9]+)`)
	vmPagesPattern         = regexp.MustCompile(`(?m)^(.+?):\s+([0-9]+)\.`)
	processHeaderPattern   = regexp.MustCompile(`^\s*RSS\s+EXEC_*\s+ARGS\s*$`)
	simulatorMemoryPattern = regexp.MustCompile(`CoreSimulator/Devices/([0-9A-F-]{36})/`)
	emulatorMemoryPattern  = regexp.MustCompile(`(?:^|/)(?:qemu-system\S*|emulator\S*)\s.*?(?:-avd|@)\s*(\S+)`)
)

func hostMemory(run metricCommand) Row {
	total, err := strconv.ParseInt(strings.TrimSpace(string(run([]string{"sysctl", "-n", "hw.memsize"}, 20*time.Second))), 10, 64)
	vm := run([]string{"vm_stat"}, 20*time.Second)
	if err != nil || total <= 0 || len(vm) == 0 {
		return nil
	}
	page := int64(16384)
	if match := vmPageSizePattern.FindSubmatch(vm); match != nil {
		page, err = strconv.ParseInt(string(match[1]), 10, 64)
		if err != nil || page <= 0 {
			return nil
		}
	}
	available := int64(0)
	for _, match := range vmPagesPattern.FindAllSubmatch(vm, -1) {
		switch strings.TrimSpace(string(match[1])) {
		case "Pages free", "Pages inactive", "Pages speculative":
			count, err := strconv.ParseInt(string(match[2]), 10, 64)
			if err != nil || count > (1<<63-1-available)/page {
				return nil
			}
			available += count * page
		}
	}
	used := total - available
	if used < 0 {
		used = 0
	}
	return Row{"total": total, "used": used}
}

func processMemory(run metricCommand) (map[string]int64, []Row, bool) {
	title := "EXEC"
	if runtime.GOOS == "darwin" {
		title += strings.Repeat("_", 1020)
	}
	output := run([]string{"ps", "-axww", "-o", "rss=RSS", "-o", "comm=" + title, "-o", "command=ARGS"}, 20*time.Second)
	return parseProcessListing(output, 8)
}

// parseProcessLine uses the header's byte columns, not whitespace fields: an
// executable may contain spaces or multibyte characters. Malformed RSS is ignored.
func parseProcessLine(line []byte, executable, args int) (string, []byte, int64, bool) {
	if len(line) < executable {
		return "", nil, 0, false
	}
	rss := bytes.TrimSpace(line[:executable])
	if len(rss) == 0 {
		return "", nil, 0, false
	}
	for _, digit := range rss {
		if digit < '0' || digit > '9' {
			return "", nil, 0, false
		}
	}
	size, err := strconv.ParseInt(string(rss), 10, 64)
	if err != nil || size > (1<<63-1)/1024 {
		return "", nil, 0, false
	}
	nameBytes := bytes.TrimSpace(line[executable:min(args, len(line))])
	var name string
	if len(nameBytes) != 0 {
		name = filepath.Base(string(nameBytes))
	}
	if !utf8.ValidString(name) {
		name = strings.ToValidUTF8(name, "\ufffd")
	}
	var command []byte
	if len(line) >= args {
		command = line[args:]
	}
	return name, command, size * 1024, true
}

// parseProcessListing rejects unavailable probes and preserves process order
// when equal-RSS executables are merged into the bounded top-process list.
func parseProcessListing(output []byte, limit int) (map[string]int64, []Row, bool) {
	header, rows, _ := bytes.Cut(output, []byte{'\n'})
	if !processHeaderPattern.Match(header) {
		return nil, nil, false
	}
	executable, args := bytes.Index(header, []byte("EXEC")), bytes.Index(header, []byte("ARGS"))
	usage, merged := make(map[string]int64), make(map[string]int64)
	order := make([]string, 0)
	for len(rows) > 0 {
		var line []byte
		line, rows, _ = bytes.Cut(rows, []byte{'\n'})
		name, command, size, ok := parseProcessLine(line, executable, args)
		if !ok {
			continue
		}
		if _, ok := merged[name]; !ok {
			order = append(order, name)
		}
		merged[name] += size
		match := simulatorMemoryPattern.FindSubmatch(command)
		if match == nil {
			match = emulatorMemoryPattern.FindSubmatch(command)
		}
		if match != nil {
			usage[string(match[1])] += size
		}
	}
	sort.SliceStable(order, func(i, j int) bool { return merged[order[i]] > merged[order[j]] })
	limit = min(max(limit, 0), len(order))
	top := make([]Row, 0, limit)
	for _, name := range order[:limit] {
		top = append(top, Row{"name": name, "rss": merged[name]})
	}
	return usage, top, true
}

func hostDisk() (int64, int64, error) {
	path := "/"
	if _, err := os.Stat("/System/Volumes/Data"); err == nil {
		path = "/System/Volumes/Data"
	}
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return 0, 0, err
	}
	return int64(stat.Blocks) * int64(stat.Bsize), int64(stat.Bavail) * int64(stat.Bsize), nil
}

type hostMetrics struct {
	mu        sync.Mutex
	run       metricCommand
	disk      func() (int64, int64, error)
	clock     func() time.Time
	wall      func() float64
	memoryAt  time.Time
	diskAt    time.Time
	diskTotal int64
	diskFree  int64
	current   Row
	sampledAt *float64
}

func newHostMetrics() *hostMetrics {
	return &hostMetrics{run: metricOutput, disk: hostDisk, clock: time.Now, wall: now}
}

// sample keeps published maps immutable. Concurrent tabs share successful
// samples and throttle unavailable probes. Each successful component may refresh
// independently, but the timestamp advances only when both memory probes succeed.
func (m *hostMetrics) sample() (Row, *float64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	clock := m.clock()
	refresh := m.memoryAt.IsZero() || clock.Sub(m.memoryAt).Seconds() >= float64(memoryRefreshSeconds())
	if !refresh && clock.Before(m.diskAt) {
		return m.current, m.sampledAt, nil
	}
	if !clock.Before(m.diskAt) {
		total, free, err := m.disk()
		if err != nil {
			return nil, nil, err
		}
		m.diskTotal, m.diskFree = total, free
		m.diskAt = clock.Add(30 * time.Second)
	}
	var ram Row
	var usage map[string]int64
	var top []Row
	if refresh {
		ram = hostMemory(m.run)
		var processesOK bool
		usage, top, processesOK = processMemory(m.run)
		m.memoryAt = m.clock()
		if ram != nil && processesOK {
			stamp := m.wall()
			m.sampledAt = &stamp
		}
		if ram == nil {
			if m.current != nil {
				ram = m.current["memory"].(Row)
			} else {
				ram = Row{"total": int64(0), "used": int64(0)}
			}
		}
		if !processesOK {
			if m.current != nil {
				usage = m.current["device_memory"].(map[string]int64)
				top = m.current["top"].([]Row)
			} else {
				usage = map[string]int64{}
				top = []Row{}
			}
		}
	} else {
		ram = m.current["memory"].(Row)
		usage = m.current["device_memory"].(map[string]int64)
		top = m.current["top"].([]Row)
	}
	m.current = Row{"memory": Row{"total": ram["total"], "used": ram["used"], "disk_total": m.diskTotal, "disk_free": m.diskFree}, "device_memory": usage, "top": top}
	return m.current, m.sampledAt, nil
}

type cacheSpec struct {
	Key     string
	Label   string
	Note    string
	Paths   []string
	Busy    []string
	Command []string
}

func defaultCacheSpecs() []cacheSpec {
	home := homeDir()
	return []cacheSpec{
		{Key: "xcode-derived-data", Label: "Xcode DerivedData", Paths: []string{filepath.Join(home, "Library/Developer/Xcode/DerivedData")}, Busy: []string{"xcodebuild", "Xcode"}, Note: "Build products; rebuilt on the next build."},
		{Key: "xcode-device-support", Label: "Xcode iOS DeviceSupport", Paths: []string{filepath.Join(home, "Library/Developer/Xcode/iOS DeviceSupport")}, Busy: []string{"Xcode"}, Note: "Symbols per connected iOS version; copied again when a device connects."},
		{Key: "gradle-caches", Label: "Gradle caches", Paths: []string{filepath.Join(home, ".gradle/caches")}, Busy: []string{"GradleDaemon", "gradlew", "Android Studio"}, Note: "Downloaded dependencies; the next sync downloads them again."},
		{Key: "android-build-cache", Label: "Android build cache", Paths: []string{filepath.Join(home, ".android/cache")}, Busy: []string{"Android Studio"}, Note: "SDK manager and build caches."},
		{Key: "uv", Label: "uv cache", Paths: []string{filepath.Join(home, ".cache/uv")}, Busy: []string{"uv"}, Note: "Python wheels and builds; downloaded again on demand."},
		{Key: "npm", Label: "npm cache", Paths: []string{filepath.Join(home, ".npm/_cacache")}, Busy: []string{"npm"}, Note: "Package tarballs."},
		{Key: "simulators-unavailable", Label: "Unavailable simulators", Command: []string{"xcrun", "simctl", "delete", "unavailable"}, Note: "Simulators whose runtime was removed. Not a path: size is unknown."},
	}
}

type cacheSize struct {
	at    time.Time
	bytes int64
}
type cacheStore struct {
	specs   []cacheSpec
	mu      sync.Mutex
	sizes   map[string]cacheSize
	run     metricCommand
	command func([]string) ([]byte, error)
}

func newCacheStore(specs []cacheSpec) *cacheStore {
	caches := &cacheStore{specs: specs, sizes: make(map[string]cacheSize), run: metricOutput}
	caches.command = func(args []string) ([]byte, error) {
		cmd := exec.Command(args[0], args[1:]...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		err := cmd.Run()
		return stderr.Bytes(), err
	}
	return caches
}

func (c *cacheStore) lookup(key string) (cacheSpec, bool) {
	for _, spec := range c.specs {
		if spec.Key == key {
			return spec, true
		}
	}
	return cacheSpec{}, false
}

func (c *cacheStore) du(path string) int64 {
	if _, err := os.Stat(path); err != nil {
		return 0
	}
	fields := bytes.Fields(c.run([]string{"du", "-sk", path}, 300*time.Second))
	if len(fields) == 0 {
		return 0
	}
	size, err := strconv.ParseInt(string(fields[0]), 10, 64)
	if err != nil || size < 0 || size > (1<<63-1)/1024 {
		return 0
	}
	return size * 1024
}

func (c *cacheStore) size(spec cacheSpec, maxAge time.Duration) any {
	c.mu.Lock()
	cached, ok := c.sizes[spec.Key]
	c.mu.Unlock()
	if ok && time.Since(cached.at) < maxAge {
		return cached.bytes
	}
	if len(spec.Paths) == 0 {
		return nil
	}
	size := c.totalSize(spec.Paths)
	c.mu.Lock()
	c.sizes[spec.Key] = cacheSize{time.Now(), size}
	c.mu.Unlock()
	return size
}

func (c *cacheStore) list(fresh bool) []Row {
	age := time.Hour
	if fresh {
		age = 0
	}
	result := make([]Row, 0, len(c.specs))
	for _, spec := range c.specs {
		result = append(result, Row{"key": spec.Key, "label": spec.Label, "note": spec.Note, "size": c.size(spec, age)})
	}
	return result
}

func (c *cacheStore) totalSize(paths []string) int64 {
	var size int64
	for _, path := range paths {
		size += c.du(path)
	}
	return size
}

// emptyCacheRoot deletes only children of a real directory; symlinks are never
// traversed, including when a configured cache root itself is a symlink.
func emptyCacheRoot(root string) (int, error) {
	info, err := os.Lstat(root)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return 0, nil
	}
	children, err := os.ReadDir(root)
	if err != nil {
		return 0, err
	}
	failures := 0
	for _, child := range children {
		if err := os.RemoveAll(filepath.Join(root, child.Name())); err != nil {
			failures++
		}
	}
	return failures, nil
}

// running must distinguish a failed scan from a successfully empty list:
// only the latter can authorize deletion without explicit confirmation.
func (c *cacheStore) running(names []string) ([]string, error) {
	output := c.run([]string{"ps", "-axo", "command="}, 20*time.Second)
	if output == nil {
		return nil, errors.New("cannot check cache usage: process scan failed")
	}
	var found []string
	for _, name := range names {
		pattern := regexp.MustCompile(`(?m)(^|/|\s)` + regexp.QuoteMeta(name) + `(\s|$|\.app)`)
		if pattern.Match(output) {
			found = append(found, name)
		}
	}
	return found, nil
}

// clean accepts only configured keys. Busy caches require explicit force;
// command failures retain the panel's status/error response rather than paths.
func (c *cacheStore) clean(key string, force bool) (Row, error) {
	spec, ok := c.lookup(key)
	if !ok {
		return nil, fmt.Errorf("unknown cache")
	}
	if !force && len(spec.Busy) > 0 {
		busy, err := c.running(spec.Busy)
		if err != nil {
			return nil, err
		}
		if len(busy) > 0 {
			return Row{"status": "busy", "processes": busy}, nil
		}
	}
	if len(spec.Command) > 0 {
		stderr, err := c.command(spec.Command)
		status := "ok"
		if err != nil {
			var exit *exec.ExitError
			if !errors.As(err, &exit) {
				return nil, err
			}
			status = "failed"
		}
		return Row{"status": status, "freed": 0, "error": strings.TrimSpace(string(stderr))}, nil
	}
	before := c.totalSize(spec.Paths)
	failures := 0
	for _, root := range spec.Paths {
		failed, err := emptyCacheRoot(root)
		if err != nil {
			return nil, err
		}
		failures += failed
	}
	after := c.totalSize(spec.Paths)
	c.mu.Lock()
	c.sizes[key] = cacheSize{time.Now(), after}
	c.mu.Unlock()
	freed := before - after
	if freed < 0 {
		freed = 0
	}
	return Row{"status": "ok", "freed": freed, "errors": failures}, nil
}
