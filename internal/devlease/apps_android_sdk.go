package devlease

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"
)

var (
	appsTransportID = regexp.MustCompile(`^[1-9][0-9]*$`)
	// The package manager also returns single-component platform packages
	// such as "android". Listing and authorizing removal are separate checks.
	androidPackageID = regexp.MustCompile(`^[A-Za-z0-9_.]+$`)
)

// appsAndroidTarget verifies identity between two transport observations. Every
// later read and removal addresses that connection, never the reusable port.
func appsAndroidTarget(d Device, locks []*os.File, deadline time.Time) ([]string, error) {
	if d.Port <= 0 || d.Port > 65535 {
		return nil, errors.New("application access requires an observed Android emulator port")
	}
	adb, err := sdkTool("platform-tools", "adb")
	if err != nil {
		return nil, err
	}
	connection, err := appsAndroidTransport(adb, serial(d), locks, deadline)
	if err != nil {
		return nil, err
	}
	if _, err := backendVerifyAVD(context.Background(), adb, d, deadline, locks, nil); err != nil {
		return nil, err
	}
	verified, err := appsAndroidTransport(adb, serial(d), locks, deadline)
	if err != nil {
		return nil, err
	}
	if verified != connection {
		return nil, fmt.Errorf("%s: adb transport changed during AVD verification", serial(d))
	}
	return []string{adb, "-t", connection}, nil
}

func appsAndroidTransport(adb, deviceSerial string, locks []*os.File, deadline time.Time) (string, error) {
	output, _, err := backendRun(context.Background(), []string{adb, "devices", "-l"}, backendMinTime(deadline, time.Now().Add(3*time.Second)), "", locks, nil)
	if err != nil {
		return "", err
	}
	connection := ""
	matches := 0
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != deviceSerial || fields[1] != "device" {
			continue
		}
		matches++
		for _, field := range fields[2:] {
			if value, ok := strings.CutPrefix(field, "transport_id:"); ok {
				if connection != "" || !appsTransportID.MatchString(value) {
					return "", fmt.Errorf("%s: cannot identify a unique online adb transport", deviceSerial)
				}
				connection = value
			}
		}
	}
	if matches != 1 || connection == "" {
		return "", fmt.Errorf("%s: cannot identify a unique online adb transport", deviceSerial)
	}
	return connection, nil
}

func appsAndroidPackages(target []string, locks []*os.File, deadline time.Time) ([]installedApp, error) {
	all, err := appsAndroidPackageSet(target, "", locks, deadline)
	if err != nil {
		return nil, err
	}
	system, err := appsAndroidPackageSet(target, "-s", locks, deadline)
	if err != nil {
		return nil, err
	}
	user, err := appsAndroidPackageSet(target, "-3", locks, deadline)
	if err != nil {
		return nil, err
	}
	apps := make([]installedApp, 0, len(all))
	for id := range all {
		appType := "unknown"
		if system[id] {
			appType = "system"
		} else if user[id] {
			appType = "user"
		}
		apps = append(apps, installedApp{ID: id, Type: appType})
	}
	return sortedApps(apps), nil
}

func appsAndroidPackageSet(target []string, flag string, locks []*os.File, deadline time.Time) (map[string]bool, error) {
	target = append(target, "shell", "pm", "list", "packages")
	if flag != "" {
		target = append(target, flag)
	}
	output, _, err := backendRun(context.Background(), target, deadline, "", locks, nil)
	if err != nil {
		return nil, err
	}
	packages := make(map[string]bool)
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		id, ok := strings.CutPrefix(line, "package:")
		if !ok || !androidPackageID.MatchString(id) {
			return nil, errors.New("invalid Android application inventory")
		}
		packages[id] = true
	}
	return packages, nil
}

func appsUninstallAndroid(d Device, id string, locks []*os.File, deadline time.Time) error {
	target, err := appsAndroidTarget(d, locks, deadline)
	if err != nil {
		return err
	}
	apps, err := appsAndroidPackages(target, locks, deadline)
	if err != nil {
		return err
	}
	if err := appsRequireRemovable(apps, id); err != nil {
		return err
	}
	output, _, err := backendRun(context.Background(), append(target, "uninstall", id), deadline, "", locks, nil)
	if err != nil {
		return err
	}
	if strings.TrimSpace(output) != "Success" {
		detail := strings.TrimSpace(output)
		if detail == "" {
			detail = "empty response"
		}
		return errors.New("Android uninstall failed: " + detail)
	}
	return nil
}
