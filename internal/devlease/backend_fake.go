package devlease

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var backendFakeMu sync.Mutex

// backendFakeDevice is the fixture's JSON boundary. Device remains independent
// of fixture field names and registry row representations.
type backendFakeDevice struct {
	ID           int             `json:"id,omitempty"`
	Kind         string          `json:"kind"`
	NativeID     string          `json:"native_id"`
	Name         string          `json:"name"`
	Profile      string          `json:"profile"`
	OS           string          `json:"os"`
	Port         int             `json:"port,omitempty"`
	Booted       bool            `json:"booted,omitempty"`
	RuntimeState string          `json:"runtime_state,omitempty"`
	RunningPort  json.RawMessage `json:"running_port,omitempty"`
}

type backendFakeOperation struct {
	StartedFile string `json:"started_file"`
	ResumeFile  string `json:"resume_file"`
	Error       string `json:"error"`
}

type backendFakeInventory struct {
	Devices       []backendFakeDevice             `json:"devices"`
	BusyPorts     []int                           `json:"busy_ports,omitempty"`
	Serials       map[string]string               `json:"serials,omitempty"`
	Operations    map[string]backendFakeOperation `json:"operations,omitempty"`
	BootError     string                          `json:"boot_error,omitempty"`
	ShutdownError string                          `json:"shutdown_error,omitempty"`
	RuntimeError  string                          `json:"runtime_error,omitempty"`
}

func backendFakeData(path string) (*backendFakeInventory, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var data *backendFakeInventory
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, err
	}
	if data == nil {
		return nil, fmt.Errorf("fake SDK fixture is not an object")
	}
	return data, nil
}

func backendListFake(path, kind string) ([]Device, error) {
	backendFakeMu.Lock()
	defer backendFakeMu.Unlock()
	data, err := backendFakeData(path)
	if err != nil {
		return nil, err
	}
	found := make([]Device, 0)
	for _, device := range data.Devices {
		if device.Kind == kind {
			found = append(found, Device{
				ID: device.ID, Kind: device.Kind, NativeID: device.NativeID,
				Name: device.Name, Profile: device.Profile, OS: device.OS,
				Port: device.Port, Booted: device.Booted, RuntimeState: device.RuntimeState,
			})
		}
	}
	return found, nil
}

// Capture one immutable set of fixture overrides before entering SQLite.
// Production serials need no SDK calls or per-device file reads.
type serialOverrides map[string]string

func loadSerialOverrides() serialOverrides {
	path := os.Getenv("DEVLEASE_FAKE_FILE")
	if path == "" {
		return nil
	}
	backendFakeMu.Lock()
	defer backendFakeMu.Unlock()
	data, err := backendFakeData(path)
	if err != nil {
		// Serial formatting cannot report fixture errors. Discovery and device
		// operations report them; an unreadable override does not replace the ID.
		return nil
	}
	return data.Serials
}

func backendObserveFake(path, kind string, inventory []Device) (map[string]runtimeObservation, error) {
	backendFakeMu.Lock()
	defer backendFakeMu.Unlock()
	data, err := backendFakeData(path)
	if err != nil {
		return nil, err
	}
	if data.RuntimeError != "" {
		return nil, errors.New(data.RuntimeError)
	}
	actions, err := backendFakeActions(path)
	if err != nil {
		return nil, err
	}
	ports, err := backendFakePorts(path, kind, inventory, data.Devices)
	if err != nil {
		return nil, err
	}
	observed := make(map[string]runtimeObservation, len(inventory))
	for _, device := range inventory {
		booted, logged := actions[device.NativeID]
		if !logged {
			booted = device.Booted
		}
		state, port := device.RuntimeState, 0
		if state == "" {
			state = "off"
		}
		if booted {
			state = "running"
			if kind == "android" {
				port = ports[device.NativeID]
				if port == 0 {
					state = "unknown"
				}
			}
		}
		observed[device.NativeID] = power(state, port, "")
	}
	return observed, nil
}

func backendFakeActions(path string) (map[string]bool, error) {
	log, err := os.ReadFile(backendFakeLogPath(path))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	actions := make(map[string]bool)
	for _, line := range strings.Split(string(log), "\n") {
		action, name, _ := strings.Cut(line, " ")
		switch action {
		case "boot":
			actions[name] = true
		case "shutdown":
			actions[name] = false
		}
	}
	return actions, nil
}

func backendFakePorts(path, kind string, inventory []Device, fixtures []backendFakeDevice) (map[string]int, error) {
	ports := make(map[string]int, len(inventory))
	for _, device := range inventory {
		ports[device.NativeID] = device.Port
	}
	for _, device := range fixtures {
		if device.Kind != kind || len(device.RunningPort) == 0 {
			continue
		}
		var port *int
		if err := json.Unmarshal(device.RunningPort, &port); err != nil {
			return nil, fmt.Errorf("decode fake running port: %w", err)
		}
		ports[device.NativeID] = 0
		if port != nil {
			ports[device.NativeID] = *port
		}
	}
	raw, err := os.ReadFile(backendFakeRuntimePath(path))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		entryKind, name, port, err := backendFakeRuntimeEntry(line)
		if err != nil {
			return nil, err
		}
		if entryKind == kind {
			ports[name] = port
		}
	}
	return ports, nil
}

func backendFakeRuntimeEntry(line string) (string, string, int, error) {
	var record []json.RawMessage
	var kind, name string
	var port int
	if err := json.Unmarshal([]byte(line), &record); err != nil {
		return "", "", 0, fmt.Errorf("decode fake runtime record: %w", err)
	}
	if len(record) != 3 {
		return "", "", 0, fmt.Errorf("fake runtime record must contain kind, native ID and port")
	}
	if err := json.Unmarshal(record[0], &kind); err != nil {
		return "", "", 0, err
	}
	if err := json.Unmarshal(record[1], &name); err != nil {
		return "", "", 0, err
	}
	if err := json.Unmarshal(record[2], &port); err != nil {
		return "", "", 0, err
	}
	return kind, name, port, nil
}

func backendVerifyAssignmentFake(ctx context.Context, path string, d Device) error {
	inventory, err := backendListFake(path, d.Kind)
	if err != nil {
		return err
	}
	observed, err := backendObserveFake(path, d.Kind, inventory)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	current := observed[d.NativeID]
	if current.State == "running" && current.Port != nil && *current.Port == d.Port {
		return nil
	}
	idle, err := backendIdlePortsFake(ctx, path, []int{d.Port})
	if err != nil {
		return err
	}
	if !idle[d.Port] {
		return fmt.Errorf("emulator port in use by another AVD")
	}
	return nil
}

func backendIdlePortsFake(ctx context.Context, path string, ports []int) (map[int]bool, error) {
	backendFakeMu.Lock()
	defer backendFakeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := backendFakeData(path)
	if err != nil {
		return nil, err
	}
	busy := make(map[int]bool, len(data.BusyPorts))
	for _, port := range data.BusyPorts {
		busy[port] = true
	}
	idle := make(map[int]bool, len(ports))
	for _, port := range ports {
		if !busy[port] && port > 0 && port < 65535 {
			idle[port] = true
		}
	}
	return idle, ctx.Err()
}

func backendFakeDeviceOperation(ctx context.Context, path, action string, d Device, deadline time.Time) error {
	bounded, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if err := fakeOperation(bounded, path, action); err != nil {
		return err
	}
	backendFakeMu.Lock()
	defer backendFakeMu.Unlock()
	data, err := backendFakeData(path)
	if err != nil {
		return err
	}
	if action == "boot" && data.BootError != "" {
		return errors.New(data.BootError)
	}
	if action == "shutdown" && data.ShutdownError != "" {
		return errors.New(data.ShutdownError)
	}
	if err := bounded.Err(); err != nil {
		return err
	}
	if action == "boot" {
		var port any
		if d.Kind == "android" {
			port = d.Port
		}
		record, err := json.Marshal([]any{d.Kind, d.NativeID, port})
		if err != nil {
			return err
		}
		file, err := os.OpenFile(backendFakeRuntimePath(path), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
		if err != nil {
			return err
		}
		_, writeErr := file.Write(append(record, '\n'))
		if err := errors.Join(writeErr, file.Close()); err != nil {
			return err
		}
	}
	return backendFakeLog(path, action+" "+d.NativeID)
}

func backendCreateFake(path string, req DeviceRequest) (string, error) {
	backendFakeMu.Lock()
	defer backendFakeMu.Unlock()
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	// Preserve unrelated fixture fields and metadata on existing devices.
	var data map[string]json.RawMessage
	if err := json.Unmarshal(raw, &data); err != nil {
		return "", err
	}
	if data == nil {
		return "", fmt.Errorf("fake SDK fixture is not an object")
	}
	var devices []json.RawMessage
	if err := json.Unmarshal(data["devices"], &devices); err != nil {
		return "", err
	}
	if req.Profile == "unavailable" {
		return "", fmt.Errorf("system image is not installed")
	}
	profile := "phone"
	if strings.Contains(strings.ToLower(req.Name), "pad") {
		profile = "tablet"
	}
	device, err := json.Marshal(backendFakeDevice{Kind: req.Kind, NativeID: req.Name, Name: req.Name, Profile: profile, OS: req.OS})
	if err != nil {
		return "", err
	}
	data["devices"], err = json.Marshal(append(devices, device))
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(data)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(path, encoded, 0o644); err != nil {
		return "", err
	}
	if err := backendFakeLog(path, "create "+req.Name); err != nil {
		return "", err
	}
	return req.Name, nil
}

func backendFakeLogPath(path string) string {
	extension := filepath.Ext(path)
	if filepath.Base(path) == extension {
		extension = ""
	}
	return strings.TrimSuffix(path, extension) + ".log"
}

func backendFakeRuntimePath(path string) string {
	return strings.TrimSuffix(backendFakeLogPath(path), ".log") + ".runtime"
}

// fakeOperation holds SDK operations at the process boundary so CLI tests can
// exercise concurrent release, cancellation and recovery. Sentinel files stay
// inside the fixture directory, never at paths supplied by the API.
func fakeOperation(ctx context.Context, path, action string) (result error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := backendFakeData(path)
	if err != nil {
		return err
	}
	op, ok := data.Operations[action]
	if !ok {
		return ctx.Err()
	}
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, root.Close()) }()
	if op.StartedFile != "" {
		file, err := root.OpenFile(filepath.Base(op.StartedFile), os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		if err := file.Close(); err != nil {
			return err
		}
	}
	if op.ResumeFile != "" {
		for {
			if _, err := root.Stat(filepath.Base(op.ResumeFile)); !errors.Is(err, os.ErrNotExist) {
				if err != nil {
					return err
				}
				break
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if op.Error != "" {
		return errors.New(op.Error)
	}
	return nil
}

func backendFakeLog(path, line string) error {
	file, err := os.OpenFile(backendFakeLogPath(path), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	_, writeErr := file.WriteString(line + "\n")
	return errors.Join(writeErr, file.Close())
}
