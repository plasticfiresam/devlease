package main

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
	ID       int    `json:"id,omitempty"`
	Kind     string `json:"kind"`
	NativeID string `json:"native_id"`
	Name     string `json:"name"`
	Profile  string `json:"profile"`
	OS       string `json:"os"`
	Port     int    `json:"port,omitempty"`
	Booted   bool   `json:"booted,omitempty"`
}

type backendFakeOperation struct {
	StartedFile string `json:"started_file"`
	ResumeFile  string `json:"resume_file"`
	Error       string `json:"error"`
}

type backendFakeInventory struct {
	Devices    []backendFakeDevice             `json:"devices"`
	BusyPorts  []int                           `json:"busy_ports,omitempty"`
	Serials    map[string]string               `json:"serials,omitempty"`
	Operations map[string]backendFakeOperation `json:"operations,omitempty"`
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
			found = append(found, Device(device))
		}
	}
	return found, nil
}

func backendFakeSerial(path, nativeID string) (string, bool) {
	backendFakeMu.Lock()
	defer backendFakeMu.Unlock()
	data, err := backendFakeData(path)
	if err != nil {
		// Serial formatting cannot report fixture errors. Discovery and device
		// operations report them; an unreadable override does not replace the ID.
		return "", false
	}
	value, ok := data.Serials[nativeID]
	return value, ok
}

func backendRunningFake(path, kind string, inventory []Device) ([]Device, error) {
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
	running := make([]Device, 0)
	for _, device := range inventory {
		booted, logged := actions[device.NativeID]
		if !logged {
			booted = device.Booted
		}
		if booted {
			device.Kind, device.Booted = kind, true
			if kind == "ios" {
				device.Port = 0
			}
			running = append(running, device)
		}
	}
	return running, nil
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
	return backendFakeLog(path, action+" "+d.NativeID)
}

func backendCreateFake(path string, req DeviceRequest) (string, error) {
	backendFakeMu.Lock()
	defer backendFakeMu.Unlock()
	data, err := backendFakeData(path)
	if err != nil {
		return "", err
	}
	if req.Profile == "unavailable" {
		return "", fmt.Errorf("system image is not installed")
	}
	profile := "phone"
	if strings.Contains(strings.ToLower(req.Name), "pad") {
		profile = "tablet"
	}
	data.Devices = append(data.Devices, backendFakeDevice{Kind: req.Kind, NativeID: req.Name, Name: req.Name, Profile: profile, OS: req.OS})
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
