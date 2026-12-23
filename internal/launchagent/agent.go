// Package launchagent installs and removes the per-user devlease service on macOS.
package launchagent

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const serviceLabel = "dev.devlease.server"

func plistString(buffer *bytes.Buffer, value string) {
	buffer.WriteString("<string>")
	// EscapeText can only return writer errors; bytes.Buffer writes never fail.
	_ = xml.EscapeText(buffer, []byte(value))
	buffer.WriteString("</string>\n")
}

func buildServicePlist(executable string, port int, log string, environment []string) []byte {
	env := make(map[string]string, 4)
	for _, entry := range environment {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		switch key {
		case "DEVLEASE_DIR", "ANDROID_HOME", "ANDROID_SDK_ROOT", "PATH":
			env[key] = value
		}
	}
	if _, ok := env["PATH"]; !ok {
		env["PATH"] = "/usr/bin:/bin"
	}
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var buffer bytes.Buffer
	buffer.WriteString(xml.Header)
	buffer.WriteString("<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n<plist version=\"1.0\">\n<dict>\n<key>EnvironmentVariables</key>\n<dict>\n")
	for _, key := range keys {
		buffer.WriteString("<key>")
		// The destination is an in-memory buffer, so escaping cannot fail.
		_ = xml.EscapeText(&buffer, []byte(key))
		buffer.WriteString("</key>\n")
		plistString(&buffer, env[key])
	}
	buffer.WriteString("</dict>\n<key>KeepAlive</key>\n<true/>\n<key>Label</key>\n")
	plistString(&buffer, serviceLabel)
	buffer.WriteString("<key>ProgramArguments</key>\n<array>\n")
	for _, value := range []string{executable, "serve", "--port", strconv.Itoa(port)} {
		plistString(&buffer, value)
	}
	buffer.WriteString("</array>\n<key>RunAtLoad</key>\n<true/>\n<key>StandardErrorPath</key>\n")
	plistString(&buffer, log)
	buffer.WriteString("<key>StandardOutPath</key>\n")
	plistString(&buffer, log)
	buffer.WriteString("</dict>\n</plist>\n")
	return buffer.Bytes()
}

// Agent manages the launchd job for one user.
type Agent struct {
	path        string
	uid         int
	executable  string
	log         string
	environment []string
	run         func([]string) (string, error)
}

// New captures the running executable and environment for a service in home.
func New(home, log string) (*Agent, error) {
	// An upgrade may run ./devlease while PATH still points at the old CLI.
	executable, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return &Agent{
		path: filepath.Join(home, "Library", "LaunchAgents", serviceLabel+".plist"), uid: os.Getuid(), executable: executable, log: log, environment: os.Environ(),
		run: func(args []string) (string, error) {
			command := exec.Command("launchctl", args...)
			var stderr bytes.Buffer
			command.Stderr = &stderr
			err := command.Run()
			return stderr.String(), err
		},
	}, nil
}

func (s *Agent) bootout() error {
	_, err := s.run([]string{"bootout", fmt.Sprintf("gui/%d/%s", s.uid, serviceLabel)})
	// An unloaded service is normal, but failure to execute launchctl is not.
	var exited *exec.ExitError
	if err != nil && !errors.As(err, &exited) {
		return err
	}
	return nil
}

// Install writes the plist, reloads the job and returns the plist path.
func (s *Agent) Install(port int) (string, error) {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(s.path, buildServicePlist(s.executable, port, s.log, s.environment), 0o644); err != nil {
		return "", err
	}
	if err := s.bootout(); err != nil {
		return "", err
	}
	stderr, err := s.run([]string{"bootstrap", fmt.Sprintf("gui/%d", s.uid), s.path})
	if err != nil {
		message := strings.TrimSpace(stderr)
		if message == "" {
			message = "launchctl bootstrap failed"
		}
		return "", fmt.Errorf("%s: %w", message, err)
	}
	return s.path, nil
}

// Uninstall unloads the job and removes its plist if present.
func (s *Agent) Uninstall() error {
	if err := s.bootout(); err != nil {
		return err
	}
	err := os.Remove(s.path)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}
