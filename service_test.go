package main

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestLaunchAgentPlistPreservesArgumentsAndWhitelistedEnvironment(t *testing.T) {
	environment := []string{"DEVLEASE_DIR=/tmp/a&b", "ANDROID_HOME=/sdk", "ANDROID_SDK_ROOT=/sdk<new>", "PATH=/usr/bin:/bin", "SECRET=must-not-be-written", "DEVLEASE_FAKE_FILE=/private/test"}
	data := buildServicePlist("/path/dev lease", 7788, "/state/server.log", environment)
	// Verify actual XML rather than string escaping alone.
	decoder := xml.NewDecoder(strings.NewReader(string(data)))
	for {
		_, err := decoder.Token()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				t.Fatal(err)
			}
			break
		}
	}
	text := string(data)
	for _, value := range []string{"dev.devlease.server", "/path/dev lease", "<string>serve</string>", "<string>--port</string>", "<string>7788</string>", "/tmp/a&amp;b", "/sdk&lt;new&gt;", "RunAtLoad", "KeepAlive", "/state/server.log"} {
		if !strings.Contains(text, value) {
			t.Errorf("plist missing %q", value)
		}
	}
	for _, value := range []string{"SECRET", "must-not-be-written", "DEVLEASE_FAKE_FILE"} {
		if strings.Contains(text, value) {
			t.Errorf("plist leaked %q", value)
		}
	}
	noPath := string(buildServicePlist("/bin/devlease", 1, "/log", nil))
	if !strings.Contains(noPath, "/usr/bin:/bin") {
		t.Fatal("default PATH omitted")
	}
}

func TestLaunchAgentInstallUninstallAreIsolatedAndBootstrapErrorsPropagate(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "home", "Library", "LaunchAgents", serviceLabel+".plist")
	calls := [][]string{}
	manager := launchAgent{path: path, uid: 123, executable: "/tmp/devlease", log: filepath.Join(root, "state", "server.log"), environment: []string{"PATH=/usr/bin:/bin"}}
	manager.run = func(args []string) (string, error) {
		calls = append(calls, append([]string(nil), args...))
		return "", nil
	}
	got, err := manager.install(7788)
	if err != nil {
		t.Fatal(err)
	}
	if got != path {
		t.Fatalf("installed path = %q", got)
	}
	want := [][]string{{"bootout", "gui/123/" + serviceLabel}, {"bootstrap", "gui/123", path}}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("launchctl calls = %v", calls)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	if err := manager.uninstall(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("plist retained: %v", err)
	}
	if err := manager.uninstall(); err != nil {
		t.Fatal("uninstall not idempotent:", err)
	}
	bootstrapErr := errors.New("exit status 1")
	manager.run = func(args []string) (string, error) {
		if args[0] == "bootstrap" {
			return " denied \n", bootstrapErr
		}
		return "", nil
	}
	if _, err := manager.install(7788); !errors.Is(err, bootstrapErr) || !strings.Contains(err.Error(), "denied") {
		t.Fatalf("bootstrap error = %v", err)
	}
}

func TestLaunchAgentBootoutPreservesExecutionErrors(t *testing.T) {
	executionErr := errors.New("launchctl unavailable")
	manager := launchAgent{uid: 123, run: func([]string) (string, error) {
		return "", fmt.Errorf("start launchctl: %w", executionErr)
	}}
	if err := manager.bootout(); !errors.Is(err, executionErr) {
		t.Fatalf("bootout error = %v, want execution error", err)
	}
	// launchctl exits nonzero when the agent is already unloaded; removal is
	// still idempotent when a command runner wraps that ordinary exit status.
	manager.run = func([]string) (string, error) {
		return "", fmt.Errorf("bootout: %w", &exec.ExitError{})
	}
	if err := manager.bootout(); err != nil {
		t.Fatalf("already unloaded bootout = %v", err)
	}
}
