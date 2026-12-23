package devlease

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"
)

func appsListIOS(d Device, locks []*os.File, deadline time.Time) ([]installedApp, error) {
	output, _, err := backendRun(context.Background(), []string{"xcrun", "simctl", "listapps", d.NativeID}, deadline, "", locks, nil)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(strings.TrimSpace(output), "<") {
		// Strings preserve arbitrary stdout bytes, including binary plist NULs.
		// plutil also accepts the OpenStep format emitted by older simctl builds.
		output, _, err = backendRun(context.Background(), []string{"plutil", "-convert", "xml1", "-o", "-", "--", "-"}, deadline, output, locks, nil)
		if err != nil {
			return nil, err
		}
	}
	inventory, err := appsParsePlist(output)
	if err != nil {
		return nil, err
	}
	if inventory.kind != "dict" {
		return nil, errors.New("invalid simctl application inventory")
	}
	apps := make([]installedApp, 0, len(inventory.dict))
	for id, info := range inventory.dict {
		if info.kind != "dict" {
			return nil, errors.New("invalid simctl application metadata")
		}
		appType := "unknown"
		typeValue := info.dict["ApplicationType"]
		if typeValue.kind == "string" {
			switch typeValue.text {
			case "User":
				appType = "user"
			case "System":
				appType = "system"
			}
		}
		name := info.dict["CFBundleDisplayName"]
		if name.kind == "" || (name.kind == "string" && name.text == "") {
			name = info.dict["CFBundleName"]
		}
		app := installedApp{ID: id, Type: appType}
		if name.kind == "string" {
			app.Name = &name.text
		}
		apps = append(apps, app)
	}
	return sortedApps(apps), nil
}
