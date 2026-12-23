package devlease

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
)

type installedApp struct {
	ID        string  `json:"id"`
	Name      *string `json:"name"`
	Type      string  `json:"type"`
	Removable bool    `json:"removable"`
}

var appIDPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]*(\.[A-Za-z0-9_][A-Za-z0-9_-]*)+$`)

func validAppID(id string) bool {
	return len(id) <= 255 && appIDPattern.MatchString(id)
}

func listApps(d Device, locks []*os.File) ([]installedApp, error) {
	if err := appsDeviceKind(d); err != nil {
		return nil, err
	}
	if path := os.Getenv("DEVLEASE_FAKE_FILE"); path != "" {
		backendFakeMu.Lock()
		defer backendFakeMu.Unlock()
		apps, _, err := appsFakeInventory(path, d.NativeID)
		return apps, err
	}
	deadline := time.Now().Add(20 * time.Second)
	if d.Kind == "ios" {
		return appsListIOS(d, locks, deadline)
	}
	target, err := appsAndroidTarget(d, locks, deadline)
	if err != nil {
		return nil, err
	}
	return appsAndroidPackages(target, locks, deadline)
}

func uninstallApp(d Device, id string, locks []*os.File) error {
	if !validAppID(id) {
		return errors.New("malformed application ID")
	}
	if err := appsDeviceKind(d); err != nil {
		return err
	}
	if path := os.Getenv("DEVLEASE_FAKE_FILE"); path != "" {
		backendFakeMu.Lock()
		defer backendFakeMu.Unlock()
		apps, uninstallError, err := appsFakeInventory(path, d.NativeID)
		if err != nil {
			return err
		}
		if err := appsRequireRemovable(apps, id); err != nil {
			return err
		}
		if uninstallError != "" {
			return errors.New(uninstallError)
		}
		return backendFakeLog(path, "uninstall "+d.NativeID+" "+id)
	}
	deadline := time.Now().Add(30 * time.Second)
	if d.Kind == "ios" {
		apps, err := appsListIOS(d, locks, backendMinTime(deadline, time.Now().Add(20*time.Second)))
		if err != nil {
			return err
		}
		if err := appsRequireRemovable(apps, id); err != nil {
			return err
		}
		_, _, err = backendRun(context.Background(), []string{"xcrun", "simctl", "uninstall", d.NativeID, id}, deadline, "", locks, nil)
		return err
	}
	return appsUninstallAndroid(d, id, locks, deadline)
}

func appsDeviceKind(d Device) error {
	if d.Kind != "ios" && d.Kind != "android" {
		return fmt.Errorf("unknown device kind: %s", d.Kind)
	}
	return nil
}

func sortedApps(apps []installedApp) []installedApp {
	for i := range apps {
		apps[i].Removable = apps[i].Type == "user" && validAppID(apps[i].ID)
	}
	sort.Slice(apps, func(i, j int) bool { return apps[i].ID < apps[j].ID })
	return apps
}

func appsRequireRemovable(apps []installedApp, id string) error {
	matches := 0
	removable := false
	for _, app := range apps {
		if app.ID == id {
			matches++
			removable = app.Type == "user"
		}
	}
	if matches != 1 || !removable {
		return errors.New("only a currently installed user app may be uninstalled; system/unknown apps are protected")
	}
	return nil
}

// appsFakeInventory reads its own fixture boundary without extending the device
// inventory. Callers hold backendFakeMu across reading and appending removals.
func appsFakeInventory(path, nativeID string) ([]installedApp, string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, "", err
	}
	var data *struct {
		Apps           map[string][]installedApp `json:"apps"`
		AppsError      string                    `json:"apps_error"`
		UninstallError string                    `json:"uninstall_error"`
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, "", err
	}
	if data == nil {
		return nil, "", errors.New("invalid fake application inventory")
	}
	if data.AppsError != "" {
		return nil, "", errors.New(data.AppsError)
	}
	apps := data.Apps[nativeID]
	if apps == nil {
		apps = []installedApp{}
	}
	log, err := os.ReadFile(backendFakeLogPath(path))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, "", err
	}
	removed := make(map[string]bool)
	prefix := "uninstall " + nativeID + " "
	for _, line := range strings.Split(string(log), "\n") {
		if strings.HasPrefix(line, prefix) {
			removed[strings.TrimPrefix(line, prefix)] = true
		}
	}
	kept := apps[:0]
	for _, app := range apps {
		if app.ID == "" {
			return nil, "", errors.New("missing application ID in fixture")
		}
		if !removed[app.ID] {
			if app.Type != "user" && app.Type != "system" {
				app.Type = "unknown"
			}
			app.Removable = app.Type == "user" && validAppID(app.ID)
			kept = append(kept, app)
		}
	}
	return kept, data.UninstallError, nil
}
