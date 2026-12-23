package devlease

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"
)

var (
	backendIOSRuntime = regexp.MustCompile(`\.iOS-(\d+)-(\d+)`)
	backendBooted     = regexp.MustCompile(`current state: Booted\b`)
	backendStopped    = regexp.MustCompile(`current state: Shutdown\b`)
)

type backendIOSDevice struct {
	UDID  string `json:"udid"`
	Name  string `json:"name"`
	State string `json:"state"`
}

func backendListIOS(ctx context.Context) ([]Device, error) {
	out, _, err := backendRun(ctx, []string{"xcrun", "simctl", "list", "devices", "available", "-j"}, time.Now().Add(10*time.Second), "", nil, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errSDKUnavailable, err)
	}
	var data struct {
		Devices json.RawMessage `json:"devices"`
	}
	if err := json.Unmarshal([]byte(out), &data); err != nil {
		return nil, fmt.Errorf("decode simctl inventory: %w", err)
	}
	// Preserve simctl's runtime order rather than randomizing pool registration.
	decoder := json.NewDecoder(bytes.NewReader(data.Devices))
	token, err := decoder.Token()
	if err != nil {
		return nil, fmt.Errorf("decode simctl devices: %w", err)
	}
	if token != json.Delim('{') {
		return nil, fmt.Errorf("simctl devices is not an object")
	}
	found := make([]Device, 0)
	for decoder.More() {
		token, err = decoder.Token()
		if err != nil {
			return nil, fmt.Errorf("decode simctl runtime: %w", err)
		}
		runtimeID := token.(string)
		var devices []backendIOSDevice
		if err := decoder.Decode(&devices); err != nil {
			return nil, fmt.Errorf("decode simctl runtime %s: %w", runtimeID, err)
		}
		version := backendIOSRuntime.FindStringSubmatch(runtimeID)
		if version == nil {
			continue
		}
		if devices == nil {
			return nil, fmt.Errorf("simctl runtime %s has no device list", runtimeID)
		}
		for _, device := range devices {
			if strings.TrimSpace(device.UDID) == "" || strings.TrimSpace(device.Name) == "" {
				return nil, fmt.Errorf("simctl runtime %s has a device missing udid or name", runtimeID)
			}
			profile := "phone"
			if strings.HasPrefix(device.Name, "iPad") {
				profile = "tablet"
			}
			state := "unknown"
			if device.State == "Shutdown" {
				state = "off"
			}
			found = append(found, Device{Kind: "ios", NativeID: device.UDID, Name: device.Name, Booted: device.State == "Booted", RuntimeState: state, Profile: profile, OS: version[1] + "." + version[2]})
		}
	}
	if _, err := decoder.Token(); err != nil {
		return nil, fmt.Errorf("decode simctl devices: %w", err)
	}
	return found, nil
}

func backendBootIOS(ctx context.Context, d Device, locks []*os.File, deadline time.Time) error {
	if _, _, err := backendRun(ctx, []string{"xcrun", "simctl", "boot", d.NativeID}, deadline, "", locks, backendBooted); err != nil {
		return err
	}
	_, _, err := backendRun(ctx, []string{"xcrun", "simctl", "bootstatus", d.NativeID, "-b"}, deadline, "", locks, nil)
	return err
}

func backendShutdownIOS(d Device, locks []*os.File, deadline time.Time) error {
	_, _, err := backendRun(context.Background(), []string{"xcrun", "simctl", "shutdown", d.NativeID}, deadline, "", locks, backendStopped)
	return err
}

func backendCreateIOS(req DeviceRequest) (string, error) {
	out, _, err := backendRun(context.Background(), []string{"xcrun", "simctl", "list", "devicetypes", "-j"}, time.Now().Add(120*time.Second), "", nil, nil)
	if err != nil {
		return "", err
	}
	var data struct {
		DeviceTypes []struct {
			Name       string `json:"name"`
			Identifier string `json:"identifier"`
		} `json:"devicetypes"`
	}
	if err := json.Unmarshal([]byte(out), &data); err != nil {
		return "", fmt.Errorf("decode simctl device types: %w", err)
	}
	if data.DeviceTypes == nil {
		return "", fmt.Errorf("simctl response has no device types")
	}
	for _, deviceType := range data.DeviceTypes {
		if strings.TrimSpace(deviceType.Name) == "" || strings.TrimSpace(deviceType.Identifier) == "" {
			return "", fmt.Errorf("simctl device type is missing name or identifier")
		}
		if deviceType.Name != req.Profile {
			continue
		}
		out, _, err = backendRun(context.Background(), []string{"xcrun", "simctl", "create", req.Name, deviceType.Identifier, "com.apple.CoreSimulator.SimRuntime.iOS-" + strings.ReplaceAll(req.OS, ".", "-")}, time.Now().Add(120*time.Second), "", nil, nil)
		if err != nil {
			return "", err
		}
		id := strings.TrimSpace(out)
		if id == "" {
			return "", fmt.Errorf("simctl create returned an empty device identifier")
		}
		return id, nil
	}
	return "", fmt.Errorf("no simulator device type named '%s'", req.Profile)
}
