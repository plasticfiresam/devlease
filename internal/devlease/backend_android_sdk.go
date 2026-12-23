package devlease

import (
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
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

var (
	backendAndroidImage     = regexp.MustCompile(`(?m)^[ \t]*image\.sysdir\.1\s*=\s*system-images/android-([\w.]+)/`)
	backendAndroidTablet    = regexp.MustCompile(`(?i)tablet|pad|pixel_c`)
	backendAndroidTransport = regexp.MustCompile(`(?m)^emulator-([0-9]+)[ \t]+(\S+)`)
	backendAndroidOccupied  = regexp.MustCompile(`(?m)^emulator-(\d+)\s`)
)

func backendListAndroid() ([]Device, error) {
	root := os.Getenv("ANDROID_AVD_HOME")
	if root == "" {
		root = filepath.Join(homeDir(), ".android", "avd")
	}
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return []Device{}, nil
	}
	if err != nil {
		return nil, err
	}
	found := make([]Device, 0)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".ini") {
			continue
		}
		name := strings.TrimSuffix(entry.Name(), ".ini")
		config := filepath.Join(root, name+".avd", "config.ini")
		// Older AVDs can lack local metadata. An unknown API level is
		// distinct from a config that exists but cannot be read or decoded.
		text, err := os.ReadFile(config)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if !utf8.Valid(text) {
			return nil, fmt.Errorf("%s: invalid UTF-8", config)
		}
		version := ""
		if match := backendAndroidImage.FindSubmatch(text); match != nil {
			version = string(match[1])
		}
		_, tail, _ := strings.Cut(string(text), "hw.device.name")
		if len(tail) > 40 {
			tail = tail[:40]
		}
		profile := "phone"
		if backendAndroidTablet.MatchString(name + tail) {
			profile = "tablet"
		}
		found = append(found, Device{Kind: "android", NativeID: name, Name: name, Profile: profile, OS: version})
	}
	return found, nil
}

func backendObserveAndroid(inventory []Device) (map[string]runtimeObservation, error) {
	observed := make(map[string]runtimeObservation, len(inventory))
	if len(inventory) == 0 {
		return observed, nil
	}
	adb, err := sdkTool("platform-tools", "adb")
	if err != nil {
		return nil, err
	}
	listing, _, err := backendRun(context.Background(), []string{adb, "devices"}, time.Now().Add(3*time.Second), "", nil, nil)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(listing, "List of devices attached") {
		return nil, fmt.Errorf("invalid adb device inventory")
	}
	// Bound the entire identity scan as well as each console command.
	deadline := time.Now().Add(10 * time.Second)
	ports := make(map[string]int)
	duplicates := make(map[string]bool)
	uncertain := false
	for _, match := range backendAndroidTransport.FindAllStringSubmatch(listing, -1) {
		if match[2] != "device" {
			uncertain = true
			continue
		}
		port, err := strconv.Atoi(match[1])
		if err != nil {
			return nil, fmt.Errorf("invalid emulator port %s: %w", match[1], err)
		}
		if !time.Now().Before(deadline) {
			uncertain = true
			break
		}
		name, _, err := backendAVDName(context.Background(), adb, "emulator-"+match[1], backendMinTime(deadline, time.Now().Add(3*time.Second)), nil, nil)
		if err != nil {
			// A failed console does not hide positive evidence for other AVDs,
			// but absence can no longer prove that any unmatched AVD is off.
			_, _ = fmt.Fprintf(os.Stderr, "devlease: cannot identify emulator-%s: %v\n", match[1], err)
			uncertain = true
			continue
		}
		if _, exists := ports[name]; exists {
			duplicates[name] = true
		}
		ports[name] = port
	}
	for _, device := range inventory {
		port, running := ports[device.NativeID]
		switch {
		case duplicates[device.NativeID]:
			observed[device.NativeID] = power("unknown", port, "Multiple emulators have this AVD identity")
		case running:
			observed[device.NativeID] = power("running", port, "")
		case uncertain:
			observed[device.NativeID] = power("unknown", 0, "Offline or unidentified emulator")
		default:
			observed[device.NativeID] = power("off", 0, "")
		}
	}
	return observed, nil
}

// idlePorts fails closed when the SDK cannot confirm a port is unused.
func idlePorts(ctx context.Context, ports []int) map[int]bool {
	idle, err := idlePortsContext(ctx, ports)
	if err != nil {
		return map[int]bool{}
	}
	return idle
}

func idlePortsContext(ctx context.Context, ports []int) (map[int]bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	idle := make(map[int]bool)
	if len(ports) == 0 {
		return idle, nil
	}
	if path := os.Getenv("DEVLEASE_FAKE_FILE"); path != "" {
		return backendIdlePortsFake(ctx, path, ports)
	}
	adb, err := sdkTool("platform-tools", "adb")
	if err != nil {
		return nil, err
	}
	listing, _, err := backendRun(ctx, []string{adb, "devices"}, time.Now().Add(3*time.Second), "", nil, nil)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(listing, "List of devices attached") {
		return nil, fmt.Errorf("adb returned an invalid device listing")
	}
	busy := make(map[int]bool)
	for _, match := range backendAndroidOccupied.FindAllStringSubmatch(listing, -1) {
		port, err := strconv.Atoi(match[1])
		if err != nil {
			return nil, fmt.Errorf("invalid emulator port %s: %w", match[1], err)
		}
		busy[port] = true
	}
	for _, port := range ports {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if busy[port] || port < 1 || port >= 65535 {
			continue
		}
		// Hold both binds together: either console or transport in use reserves the pair.
		console, err := backendBindPort(port)
		if err != nil {
			continue
		}
		transport, err := backendBindPort(port + 1)
		if err == nil {
			idle[port] = true
			// Closing probes is best effort; neither descriptor is reused.
			_ = unix.Close(transport)
		}
		_ = unix.Close(console)
	}
	return idle, ctx.Err()
}

func backendBindPort(port int) (int, error) {
	// Match a plain socket bind, without SO_REUSEADDR or a listener accepting
	// emulator clients. Prevent a concurrent exec from inheriting the probe.
	syscall.ForkLock.RLock()
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0)
	if err == nil {
		unix.CloseOnExec(fd)
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return -1, err
	}
	if err := unix.Bind(fd, &unix.SockaddrInet4{Port: port, Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		// Preserve the bind failure; the failed probe has no further owner.
		_ = unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

func backendAVDName(ctx context.Context, adb, deviceSerial string, deadline time.Time, locks []*os.File, absent *regexp.Regexp) (string, bool, error) {
	out, missing, err := backendRun(ctx, []string{adb, "-s", deviceSerial, "emu", "avd", "name"}, deadline, "", locks, absent)
	if err != nil || missing {
		return "", missing, err
	}
	name, acknowledgement, _ := strings.Cut(out, "\n")
	name = strings.TrimSpace(name)
	if name == "" || (name == "OK" && strings.TrimSpace(acknowledgement) != "OK") {
		return "", false, fmt.Errorf("%s returned no AVD name", deviceSerial)
	}
	return name, false, nil
}

func backendVerifyAVD(ctx context.Context, adb string, d Device, deadline time.Time, locks []*os.File, absent *regexp.Regexp) (bool, error) {
	name, missing, err := backendAVDName(ctx, adb, serial(d), deadline, locks, absent)
	if err != nil || missing {
		return false, err
	}
	if name != d.NativeID {
		return false, fmt.Errorf("%s: expected AVD %s, got %s", serial(d), d.NativeID, name)
	}
	return true, nil
}

func backendBootAndroid(ctx context.Context, d Device, lock *os.File, locks []*os.File, deadline time.Time) (result error) {
	adb, err := sdkTool("platform-tools", "adb")
	if err != nil {
		return err
	}
	deviceSerial := serial(d)
	probeDeadline := backendMinTime(deadline, time.Now().Add(min(2*time.Second, time.Until(deadline)/10)))
	ready, _, err := backendRun(ctx, []string{adb, "-s", deviceSerial, "shell", "getprop", "sys.boot_completed"}, probeDeadline, "", locks, nil)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil && strings.TrimSpace(ready) == "1" {
		_, err = backendVerifyAVD(ctx, adb, d, deadline, locks, nil)
		return err
	}
	if !time.Now().Before(deadline) {
		return fmt.Errorf("%s did not finish booting within the lease boot budget", deviceSerial)
	}
	emulator, err := sdkTool("emulator", "emulator")
	if err != nil {
		return err
	}
	process, err := startStartupOwned([]string{emulator, "-avd", d.NativeID, "-port", strconv.Itoa(d.Port), "-no-snapshot-save", "-no-boot-anim"}, d.ID, deadline, nil, lock)
	if err != nil {
		return err
	}
	finished := false
	defer func() {
		if !finished {
			_, _, cleanupErr := process.Finish(false)
			result = errors.Join(result, cleanupErr)
		}
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := process.Start(); err != nil {
		return err
	}
	if err := backendWaitAndroidBoot(ctx, adb, d, process, locks, deadline); err != nil {
		return err
	}
	code, outcome, err := process.Finish(true)
	finished = err == nil
	if err != nil {
		return err
	}
	if code != 0 || outcome == nil || outcome.Reason != "detached" {
		return fmt.Errorf("%s startup observer exited before boot handoff", deviceSerial)
	}
	return nil
}

func backendWaitAndroidBoot(ctx context.Context, adb string, d Device, process *ownedProcess, locks []*os.File, deadline time.Time) error {
	deviceSerial := serial(d)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return err
		}
		select {
		case <-process.Done():
			return fmt.Errorf("%s emulator exited during boot", deviceSerial)
		default:
		}
		probeDeadline := backendMinTime(deadline, time.Now().Add(5*time.Second))
		ready, _, err := backendRun(ctx, []string{adb, "-s", deviceSerial, "shell", "getprop", "sys.boot_completed"}, probeDeadline, "", locks, nil)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil && strings.TrimSpace(ready) == "1" {
			if _, err := backendVerifyAVD(ctx, adb, d, deadline, locks, nil); err != nil {
				return err
			}
			return ctx.Err()
		}
		timer := time.NewTimer(min(500*time.Millisecond, max(0, time.Until(deadline))))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-process.Done():
			timer.Stop()
			return fmt.Errorf("%s emulator exited during boot", deviceSerial)
		case <-timer.C:
		}
	}
	return fmt.Errorf("%s did not finish booting within the lease boot budget", deviceSerial)
}

func backendShutdownAndroid(d Device, locks []*os.File, deadline time.Time) error {
	adb, err := sdkTool("platform-tools", "adb")
	if err != nil {
		return err
	}
	deviceSerial := serial(d)
	absent := regexp.MustCompile(`error: device ['"]?` + regexp.QuoteMeta(deviceSerial) + `['"]? not found\b`)
	budget := max(0, time.Until(deadline).Seconds())
	notStopped := func(cause error) error {
		if cause != nil {
			return fmt.Errorf("%s did not shut down within %gs: %w", deviceSerial, budget, cause)
		}
		return fmt.Errorf("%s did not shut down within %gs", deviceSerial, budget)
	}
	serialAbsent := func() (bool, error) {
		if !time.Now().Before(deadline) {
			return false, notStopped(nil)
		}
		_, missing, err := backendRun(context.Background(), []string{adb, "-s", deviceSerial, "get-state"}, deadline, "", locks, absent)
		if errors.Is(err, context.DeadlineExceeded) {
			return false, notStopped(err)
		}
		return missing, err
	}
	verified, err := backendVerifyAVD(context.Background(), adb, d, deadline, locks, absent)
	if err == nil && !verified {
		return nil
	}
	if err == nil {
		var missing bool
		_, missing, err = backendRun(context.Background(), []string{adb, "-s", deviceSerial, "emu", "kill"}, deadline, "", locks, absent)
		if err == nil && missing {
			return nil
		}
	}
	if err != nil {
		refused := fmt.Sprintf("error: could not connect to TCP port %d: Connection refused", d.Port)
		if !strings.HasSuffix(err.Error(), refused) {
			return err
		}
		missing, confirmErr := serialAbsent()
		if confirmErr != nil {
			return confirmErr
		}
		if !missing {
			return err
		}
		return nil
	}
	for {
		missing, err := serialAbsent()
		if missing {
			return nil
		}
		// After an acknowledged kill ADB can briefly retain an offline
		// transport. Only disappearance of this serial confirms shutdown.
		if err != nil {
			var exit *exec.ExitError
			if !errors.As(err, &exit) || strings.TrimSpace(string(exit.Stderr)) != "error: device offline" {
				return err
			}
		}
		time.Sleep(min(100*time.Millisecond, max(0, time.Until(deadline))))
	}
}

func backendCreateAndroid(req DeviceRequest) (string, error) {
	arch := "x86_64"
	if runtime.GOARCH == "arm64" {
		arch = "arm64-v8a"
	}
	packageName := req.Image
	if packageName == "" {
		packageName = fmt.Sprintf("system-images;android-%s;google_apis;%s", req.OS, arch)
	}
	root := sdkRoot()
	imagePath := filepath.Join(root, filepath.FromSlash(strings.ReplaceAll(packageName, ";", "/")))
	info, err := os.Stat(imagePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err != nil || !info.IsDir() {
		return "", backendAndroidMissingImage(root, req.OS, packageName)
	}
	manager, err := sdkTool("cmdline-tools", "latest", "bin", "avdmanager")
	if err != nil {
		return "", err
	}
	_, _, err = backendRun(context.Background(), []string{manager, "create", "avd", "-n", req.Name, "-k", packageName, "-d", req.Profile}, time.Now().Add(120*time.Second), "no\n", nil, nil)
	if err != nil {
		return "", err
	}
	return req.Name, nil
}

func backendAndroidMissingImage(root, version, packageName string) error {
	packages := make([]string, 0)
	apiRoot := filepath.Join(root, "system-images", "android-"+version)
	tags, err := os.ReadDir(apiRoot)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, tag := range tags {
		if !tag.IsDir() {
			continue
		}
		abis, err := os.ReadDir(filepath.Join(apiRoot, tag.Name()))
		if err != nil {
			return err
		}
		for _, abi := range abis {
			if abi.IsDir() {
				packages = append(packages, "system-images;android-"+version+";"+tag.Name()+";"+abi.Name())
			}
		}
	}
	if len(packages) == 0 {
		return fmt.Errorf("system image '%s' is not installed; install it with: sdkmanager \"%s\"", packageName, packageName)
	}
	sort.Strings(packages)
	options := make([]string, 0, len(packages))
	for _, installed := range packages {
		options = append(options, "--image "+backendShellQuote(installed))
	}
	return fmt.Errorf("system image '%s' is not installed; retry with an installed image for API %s: %s", packageName, version, strings.Join(options, " or "))
}
