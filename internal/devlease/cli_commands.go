package devlease

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	"github.com/plasticfiresam/devlease/internal/launchagent"
)

func dispatch(args []string) (code int, err error) {
	command, err := parseCLI(args)
	if err != nil {
		return 0, err
	}
	if command.help != "" {
		_, err := io.WriteString(os.Stdout, command.help)
		return 0, err
	}
	if command.handler.noRegistry {
		return command.handler.execute(command, nil)
	}
	db, err := openDB(time.Second)
	if err != nil {
		return 0, err
	}
	defer func() {
		if closeErr := db.Close(); closeErr != nil {
			err = errors.Join(err, registryError{closeErr})
		}
	}()
	return command.handler.execute(command, db)
}

// selectCommand is the only name-based dispatch. Each command registers its
// flags together with the validation and execution that consume them.
func (c *cliCommand) selectCommand(f *flag.FlagSet, ttlText *string) (cliHandler, error) {
	switch c.name {
	case "acquire", "run":
		c.reservation.run = c.name == "run"
		return c.reservationCommand(f, ttlText), nil
	case "release":
		return c.releaseCommand(f), nil
	case "renew":
		return c.renewCommand(f, ttlText), nil
	case "status", "list":
		return c.statusCommand(f), nil
	case "history":
		return c.historyCommand(f), nil
	case "apps":
		return c.appsCommand(f), nil
	case "request-device":
		return c.deviceRequestCommand(f), nil
	case "requests":
		return cliHandler{validate: (*cliCommand).validateRequestAction, execute: cliCommand.executeRequestAction}, nil
	case "db":
		return c.databaseCommand(f), nil
	case "config":
		return cliHandler{validate: (*cliCommand).validateConfig, execute: cliCommand.executeConfig, opaqueArgs: true}, nil
	case "serve", "service":
		return c.serverCommand(f), nil
	case "hook":
		return cliHandler{validate: (*cliCommand).validateHook}, nil
	default:
		return cliHandler{}, bad("unknown command %q\n%s", c.name, usage)
	}
}

func (c *cliCommand) reservationCommand(f *flag.FlagSet, ttlText *string) cliHandler {
	r := &c.reservation
	f.StringVar(&r.kind, "kind", "", "ios or android (required)")
	f.StringVar(&r.profile, "profile", "", "phone, tablet, name fragment or model to create")
	f.StringVar(&r.version, "os", "", "OS version or Android API")
	f.StringVar(&r.device, "device", "", "exact device name or native id")
	f.StringVar(&r.note, "note", "", "purpose shown to waiters")
	f.StringVar(ttlText, "ttl", "", "lease duration (required, e.g. 20m)")
	f.StringVar(&r.waitText, "wait", "20m", "maximum queue wait")
	f.BoolVar(&r.boot, "boot", false, "boot and wait for readiness")
	if !r.run {
		decimalFlag(f, &r.pid, "pid", 0, "end the lease when this process dies")
	}
	return cliHandler{validate: (*cliCommand).validateReservation, execute: cliCommand.executeReservation, opaqueArgs: r.run}
}

func (c *cliCommand) validateReservation(ttlText string, seen map[string]bool) error {
	r := &c.reservation
	if r.kind != "ios" && r.kind != "android" {
		return bad("--kind must be ios or android")
	}
	if r.run && len(c.pos) == 0 {
		return bad("run needs a command after --")
	}
	if seen["pid"] && r.pid <= 0 {
		return bad("--pid must be a positive process id")
	}
	wait, err := duration(r.waitText)
	if err != nil || wait < 0 {
		return bad("--wait must be a finite nonnegative duration")
	}
	r.wait = wait
	if err := c.validateTTL(ttlText); err != nil {
		return err
	}
	if !r.run {
		return c.rejectPositionals()
	}
	return nil
}

func (c *cliCommand) validateTTL(ttlText string) error {
	if ttlText == "" {
		return bad("--ttl is required")
	}
	ttl, err := duration(ttlText)
	if err != nil {
		return err
	}
	c.reservation.ttl = ttl
	return nil
}

func (c cliCommand) executeReservation(db *DB) (int, error) {
	if c.reservation.run {
		c.reservation.pid = os.Getpid()
	}
	return runReservation(db, c.reservation, c.pos)
}

func (c *cliCommand) releaseCommand(f *flag.FlagSet) cliHandler {
	f.BoolVar(&c.keepBooted, "keep-booted", false, "release without shutdown")
	return cliHandler{validate: (*cliCommand).validateLeaseID, execute: cliCommand.executeRelease}
}

func (c *cliCommand) validateLeaseID(string, map[string]bool) error {
	id, err := argumentID(c.pos)
	c.id = id
	return err
}

func (c cliCommand) executeRelease(db *DB) (int, error) {
	lease, err := release(db, c.id, !c.keepBooted, "release")
	if err != nil {
		return 0, err
	}
	code := 0
	if lease.CleanupPending {
		code = 1
		if lease.CleanupError == nil || *lease.CleanupError == "" {
			if _, err := fmt.Fprintf(os.Stderr, "devlease: CLEANUP_PENDING: device operation for lease %d is still in progress. Let it finish, then retry devlease release %d and devlease status --json.\n", lease.ID, lease.ID); err != nil {
				return code, err
			}
		}
	}
	return code, emit(lease)
}

func (c *cliCommand) renewCommand(f *flag.FlagSet, ttlText *string) cliHandler {
	f.StringVar(ttlText, "ttl", "", "new duration from now")
	return cliHandler{validate: (*cliCommand).validateRenewal, execute: cliCommand.executeRenewal}
}

func (c *cliCommand) validateRenewal(ttlText string, seen map[string]bool) error {
	if err := c.validateLeaseID(ttlText, seen); err != nil {
		return err
	}
	return c.validateTTL(ttlText)
}

func (c cliCommand) executeRenewal(db *DB) (int, error) {
	lease, err := renew(db, c.id, c.reservation.ttl)
	if err != nil {
		return 0, err
	}
	return 0, emit(lease)
}

func (c *cliCommand) statusCommand(f *flag.FlagSet) cliHandler {
	f.BoolVar(&c.asJSON, "json", false, "print JSON")
	return cliHandler{validate: (*cliCommand).validateNoPositionals, execute: cliCommand.executeStatus}
}

func (c *cliCommand) validateNoPositionals(string, map[string]bool) error {
	return c.rejectPositionals()
}

func (c *cliCommand) rejectPositionals() error {
	if len(c.pos) > 0 {
		return bad("unexpected argument: %s", c.pos[0])
	}
	return nil
}

func (c cliCommand) executeStatus(db *DB) (int, error) {
	return 0, showStatus(db, c.asJSON)
}

func (c *cliCommand) historyCommand(f *flag.FlagSet) cliHandler {
	f.BoolVar(&c.asJSON, "json", false, "print JSON")
	decimalFlag(f, &c.limit, "limit", 100, "most recent leases, 1..1000")
	return cliHandler{validate: (*cliCommand).validateHistory, execute: cliCommand.executeHistory}
}

func (c *cliCommand) validateHistory(string, map[string]bool) error {
	if c.limit < 1 || c.limit > 1000 {
		return bad("--limit must be between 1 and 1000")
	}
	return c.rejectPositionals()
}

func (c cliCommand) executeHistory(db *DB) (int, error) {
	return 0, showHistory(db, c.limit, c.asJSON)
}

func (c *cliCommand) appsCommand(f *flag.FlagSet) cliHandler {
	f.StringVar(&c.appKind, "kind", "", "ios or android (required)")
	f.StringVar(&c.appDevice, "device", "", "exact native device ID (required)")
	f.BoolVar(&c.asJSON, "json", false, "print device and apps as JSON (list only)")
	f.BoolVar(&c.appOperation.Confirm, "yes", false, "confirm uninstall and application data loss")
	return cliHandler{validate: (*cliCommand).validateApps, execute: cliCommand.executeApps}
}

func (c *cliCommand) validateApps(_ string, seen map[string]bool) error {
	if len(c.pos) == 0 || c.pos[0] != "list" && c.pos[0] != "uninstall" {
		return bad("apps requires list or uninstall")
	}
	if c.appKind != "ios" && c.appKind != "android" {
		return bad("--kind must be ios or android")
	}
	if c.appDevice == "" {
		return bad("kind and exact native ID are required")
	}
	if c.pos[0] == "list" {
		if len(c.pos) != 1 || seen["yes"] {
			return bad("apps list accepts --kind, --device and --json")
		}
		c.appOperation.Action = "apps"
	} else {
		if len(c.pos) != 2 || seen["json"] {
			return bad("apps uninstall requires an application ID and accepts --yes")
		}
		c.appOperation.Action = "uninstall"
		c.appOperation.AppID = c.pos[1]
	}
	return nil
}

func (c cliCommand) executeApps(db *DB) (int, error) {
	id, err := exactDevice(db, c.appKind, c.appDevice)
	if err != nil {
		return 0, err
	}
	result, err := operateDevice(db, id, c.appOperation)
	if err != nil {
		return 0, err
	}
	if c.asJSON || c.appOperation.Action == "uninstall" {
		return 0, emit(result)
	}
	for _, app := range result["apps"].([]installedApp) {
		name := ""
		if app.Name != nil {
			name = *app.Name
		}
		if _, err := fmt.Fprintf(os.Stdout, "%-8s %s  %s\n", app.Type, app.ID, name); err != nil {
			return 0, err
		}
	}
	return 0, nil
}

func (c *cliCommand) deviceRequestCommand(f *flag.FlagSet) cliHandler {
	r := &c.deviceRequest
	f.StringVar(&r.Kind, "kind", "", "ios or android (required)")
	f.StringVar(&r.Profile, "profile", "", "model to create")
	f.StringVar(&r.OS, "os", "", "OS version or Android API")
	f.StringVar(&r.Name, "name", "", "new device name")
	f.StringVar(&r.Reason, "reason", "", "why the device is needed")
	f.StringVar(&r.Image, "image", "", "Android system image package")
	return cliHandler{validate: (*cliCommand).validateDeviceRequest, execute: cliCommand.executeDeviceRequest}
}

func (c *cliCommand) validateDeviceRequest(_ string, seen map[string]bool) error {
	if c.deviceRequest.Kind != "ios" && c.deviceRequest.Kind != "android" {
		return bad("--kind must be ios or android")
	}
	if !seen["name"] || !seen["profile"] || !seen["os"] || !seen["reason"] {
		return bad("request-device requires --name --profile --os --reason")
	}
	return c.rejectPositionals()
}

func (c cliCommand) executeDeviceRequest(db *DB) (int, error) {
	out, err := requestDevice(db, c.deviceRequest)
	if err != nil {
		return 0, err
	}
	code := 0
	switch out.S("status") {
	case "pending":
		code = 4
	case "exists", "created":
	default:
		code = 1
	}
	if err := emit(out); err != nil {
		return 0, err
	}
	return code, nil
}

func (c *cliCommand) validateRequestAction(string, map[string]bool) error {
	if len(c.pos) == 0 {
		return bad("requests requires list, approve or reject")
	}
	switch c.pos[0] {
	case "list":
		if len(c.pos) > 1 {
			return bad("requests list takes no id")
		}
	case "approve", "reject":
		id, err := argumentID(c.pos[1:])
		if err != nil {
			return bad("requests approve|reject needs an id")
		}
		c.id = id
	default:
		return bad("unknown request action")
	}
	return nil
}

func (c cliCommand) executeRequestAction(db *DB) (int, error) {
	if c.pos[0] == "list" {
		rows, err := requests(db)
		if err != nil {
			return 0, err
		}
		return 0, emit(rows)
	}
	out, err := decide(db, c.id, c.pos[0] == "approve")
	if err != nil {
		return 0, err
	}
	// A recorded failed decision is a successful requests command, unlike an
	// unsuccessful request-device attempt. The JSON status carries the result.
	return 0, emit(out)
}

func (c *cliCommand) databaseCommand(f *flag.FlagSet) cliHandler {
	f.BoolVar(&c.dryRun, "dry-run", false, "count without pruning")
	return cliHandler{validate: (*cliCommand).validateDatabaseAction, execute: cliCommand.executeDatabase}
}

func (c *cliCommand) validateDatabaseAction(string, map[string]bool) error {
	if len(c.pos) != 1 || c.pos[0] != "stats" && c.pos[0] != "prune" || c.pos[0] == "stats" && c.dryRun {
		return bad("db requires stats or prune [--dry-run]")
	}
	return nil
}

func (c cliCommand) executeDatabase(db *DB) (int, error) {
	var out Row
	var err error
	if c.pos[0] == "stats" {
		out, err = stats(db)
	} else {
		out, err = prune(db, c.dryRun)
	}
	if err != nil {
		return 0, err
	}
	return 0, emit(out)
}

func (c *cliCommand) validateConfig(string, map[string]bool) error {
	if len(c.pos) > 2 {
		return bad("config expects [key [value]]")
	}
	return nil
}

func (c cliCommand) executeConfig(db *DB) (int, error) {
	return 0, config(db, c.pos)
}

func (*cliCommand) validateHook(string, map[string]bool) error {
	return bad("hook requires pretool or probe")
}

func display(v any) any {
	if v == nil {
		return "None"
	}
	return v
}

func showHistory(db *DB, limit int, asJSON bool) error {
	records, err := history(db, limit)
	if err != nil {
		return err
	}
	if asJSON {
		return emit(records)
	}
	for _, r := range records {
		end := r.S("end_reason")
		if end == "" {
			end = "active"
		}
		if _, err := fmt.Fprintf(os.Stdout, "#%d %s %s holder=%s end=%s wait=%vs runtime=%vs owner=%s\n", r.I("id"), r.S("kind"), r.S("name"), r.S("holder"), end, display(r["wait_seconds"]), display(r["runtime_seconds"]), r.S("owner_liveness")); err != nil {
			return err
		}
	}
	return nil
}

func config(db *DB, pos []string) error {
	if len(pos) == 0 {
		settings := make(map[string]int, len(defaults))
		err := db.Snapshot(func() error {
			for key := range defaults {
				value, err := db.Cfg(key)
				if err != nil {
					return err
				}
				settings[key] = value
			}
			return nil
		})
		if err != nil {
			return err
		}
		return emit(settings)
	}
	key := pos[0]
	if _, ok := defaults[key]; !ok {
		return bad("unknown key %s", key)
	}
	if len(pos) == 2 {
		if err := setConfig(db, key, pos[1]); err != nil {
			return err
		}
	}
	value, err := db.Cfg(key)
	if err != nil {
		return err
	}
	return emit(map[string]int{key: value})
}

func setConfig(db *DB, key, text string) error {
	value, err := strconv.Atoi(text)
	if err != nil {
		return bad("invalid value: %s", text)
	}
	if err := validateSetting(key, value); err != nil {
		return bad("%s", err)
	}
	return db.Tx(func() error {
		_, err := db.Exec("INSERT OR REPLACE INTO settings(key,value) VALUES(?,?)", key, strconv.Itoa(value))
		return err
	})
}

// configuredPort always initializes the registry before concurrent server work.
// Zero, whether omitted or explicit, selects config; a configured zero remains
// zero so the listener can obtain a dynamic port without another config lookup.
func configuredPort(port int) (resolved int, err error) {
	db, err := openDB(time.Second)
	if err != nil {
		return 0, err
	}
	defer func() {
		if closeErr := db.Close(); closeErr != nil {
			err = errors.Join(err, registryError{closeErr})
		}
	}()
	if port == 0 {
		return db.Cfg("port")
	}
	return port, nil
}

func (c *cliCommand) serverCommand(f *flag.FlagSet) cliHandler {
	decimalFlag(f, &c.port, "port", 0, "listen port (0: registry setting)")
	validate := (*cliCommand).validateNoPositionals
	if c.name == "service" {
		validate = (*cliCommand).validateService
	}
	return cliHandler{validate: validate, execute: cliCommand.executeServer, noRegistry: true}
}

func (c *cliCommand) validateService(string, map[string]bool) error {
	if len(c.pos) != 1 || c.pos[0] != "install" && c.pos[0] != "uninstall" {
		return bad("service requires install or uninstall")
	}
	return nil
}

func (c cliCommand) executeServer(_ *DB) (int, error) {
	port, err := configuredPort(c.port)
	if err != nil {
		return 0, err
	}
	if len(c.pos) == 0 {
		return 0, serve(port)
	}
	return 0, service(c.pos[0], port)
}

// service manages the launch agent with a resolved port. A zero here is an
// intentional dynamic-port setting; only the CLI resolves zero from config.
func service(action string, port int) error {
	if action != "install" && action != "uninstall" {
		return bad("unknown service action: %s", action)
	}
	manager, err := launchagent.New(homeDir(), stateFile("server.log"))
	if err != nil {
		return err
	}
	if action == "uninstall" {
		return manager.Uninstall()
	}
	path, err := manager.Install(port)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintln(os.Stdout, path); err != nil {
		return err
	}
	_, err = fmt.Fprintf(os.Stdout, "devlease: http://127.0.0.1:%d\n", port)
	return err
}
