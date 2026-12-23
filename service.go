package main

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

func servicePlistPath() string {
	return filepath.Join(homeDir(), "Library", "LaunchAgents", serviceLabel+".plist")
}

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

type launchAgent struct {
	path        string
	uid         int
	executable  string
	log         string
	environment []string
	run         func([]string) (string, error)
}

func newLaunchAgent() (*launchAgent, error) {
	// An upgrade may run ./devlease while PATH still points at the old CLI.
	executable, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return &launchAgent{
		path: servicePlistPath(), uid: os.Getuid(), executable: executable, log: stateFile("server.log"), environment: os.Environ(),
		run: func(args []string) (string, error) {
			command := exec.Command("launchctl", args...)
			var stderr bytes.Buffer
			command.Stderr = &stderr
			err := command.Run()
			return stderr.String(), err
		},
	}, nil
}

func (s *launchAgent) bootout() error {
	_, err := s.run([]string{"bootout", fmt.Sprintf("gui/%d/%s", s.uid, serviceLabel)})
	// An unloaded service is normal, but failure to execute launchctl is not.
	var exited *exec.ExitError
	if err != nil && !errors.As(err, &exited) {
		return err
	}
	return nil
}

func (s *launchAgent) install(port int) (string, error) {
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

func (s *launchAgent) uninstall() error {
	if err := s.bootout(); err != nil {
		return err
	}
	err := os.Remove(s.path)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// service manages the launch agent with a resolved port. A zero here is an
// intentional dynamic-port setting; only the CLI resolves zero from config.
func service(action string, port int) error {
	if action != "install" && action != "uninstall" {
		return bad("unknown service action: %s", action)
	}
	manager, err := newLaunchAgent()
	if err != nil {
		return err
	}
	if action == "uninstall" {
		return manager.uninstall()
	}
	path, err := manager.install(port)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintln(os.Stdout, path); err != nil {
		return err
	}
	_, err = fmt.Fprintf(os.Stdout, "devlease: http://127.0.0.1:%d\n", port)
	return err
}
