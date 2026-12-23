package devlease

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"unicode"
)

// cliCommand contains validated command-line input, without opening the registry
// or performing device operations. A nonempty help replaces command execution.
type cliCommand struct {
	name          string
	handler       cliHandler
	reservation   reservation
	deviceRequest DeviceRequest
	appKind       string
	appDevice     string
	appOperation  deviceOperation
	pos           []string
	id            int
	asJSON        bool
	keepBooted    bool
	dryRun        bool
	limit         int
	port          int
	help          string
}

// cliHandler keeps each command's validation and execution together. Callbacks
// take the command explicitly so copying parsed input never captures stale data.
type cliHandler struct {
	validate   func(*cliCommand, string, map[string]bool) error
	execute    func(cliCommand, *DB) (int, error)
	opaqueArgs bool
	noRegistry bool
}

// decimalInt keeps Python's decimal integer syntax: leading zeroes are not octal.
type decimalInt int

// String implements flag.Value using the integer's decimal representation.
func (v *decimalInt) String() string { return strconv.Itoa(int(*v)) }

// Set implements flag.Value without interpreting leading zeroes as octal.
func (v *decimalInt) Set(text string) error {
	n, err := strconv.Atoi(text)
	if err != nil {
		return err
	}
	*v = decimalInt(n)
	return nil
}

func decimalFlag(f *flag.FlagSet, target *int, name string, value int, description string) {
	*target = value
	f.Var((*decimalInt)(target), name, description)
}

func duration(text string) (float64, error) {
	raw := strings.TrimSpace(text)
	scale := 1.0
	if len(raw) > 0 {
		switch raw[len(raw)-1] {
		case 's':
			raw = raw[:len(raw)-1]
		case 'm':
			scale = 60
			raw = raw[:len(raw)-1]
		case 'h':
			scale = 3600
			raw = raw[:len(raw)-1]
		}
	}
	n, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n*scale, 0) {
		return 0, bad("invalid value: %q", text)
	}
	return n * scale, nil
}

func argumentID(args []string) (int, error) {
	if len(args) != 1 {
		return 0, bad("expected a numeric id")
	}
	id, err := strconv.Atoi(args[0])
	if err != nil || id <= 0 {
		return 0, bad("invalid id: %s", args[0])
	}
	return id, nil
}

func parseCLI(args []string) (cliCommand, error) {
	var c cliCommand
	if len(args) == 0 {
		return c, bad("%s", usage)
	}
	c.name = args[0]
	if c.name == "--help" || c.name == "-h" {
		c.help = usage + "\n"
		return c, nil
	}
	f := flag.NewFlagSet(c.name, flag.ContinueOnError)
	f.SetOutput(io.Discard)
	var ttlText string
	handler, err := c.selectCommand(f, &ttlText)
	if err != nil {
		return c, err
	}
	c.handler = handler
	pos, err := parsePositionals(f, handler.opaqueArgs, args[1:])
	if errors.Is(err, flag.ErrHelp) {
		var help bytes.Buffer
		help.WriteString(usage + "\n")
		f.SetOutput(&help)
		f.PrintDefaults()
		c.help = help.String()
		return c, nil
	}
	if err != nil {
		return c, bad("%v", err)
	}
	c.pos = pos
	seen := make(map[string]bool)
	f.Visit(func(fl *flag.Flag) { seen[fl.Name] = true })
	if err := handler.validate(&c, ttlText, seen); err != nil {
		return c, err
	}
	return c, nil
}

// parsePositionals accepts flags after IDs and subcommands. A run's child argv
// and config values are opaque, including negative values and child --help.
func parsePositionals(f *flag.FlagSet, opaque bool, args []string) ([]string, error) {
	var pos []string
	for len(args) > 0 {
		if args[0] == "--" {
			return append(pos, args[1:]...), nil
		}
		if !isCLIOption(args[0]) {
			if opaque {
				return append(pos, args...), nil
			}
			pos = append(pos, args[0])
			args = args[1:]
			continue
		}
		count, err := parseCLIOption(f, args)
		if err != nil {
			return nil, err
		}
		args = args[count:]
	}
	return pos, nil
}

// parseCLIOption prevents flag.Parse from consuming another option as a value.
// An equals sign opts into literal values, as in --note=--boot.
func parseCLIOption(f *flag.FlagSet, args []string) (int, error) {
	name, _, explicit := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(args[0], "-"), "-"), "=")
	count := 1
	if option := f.Lookup(name); option != nil && !explicit {
		boolean, ok := option.Value.(interface{ IsBoolFlag() bool })
		if !ok || !boolean.IsBoolFlag() {
			if len(args) < 2 || missingCLIValue(f, args[1]) {
				return 0, fmt.Errorf("flag needs an argument: -%s", name)
			}
			count = 2
		}
	}
	return count, f.Parse(args[:count])
}

// A quoted "- QA check" is a literal value in argparse. A recognized
// --device=Demo phone is still an option even when its value has spaces.
func missingCLIValue(f *flag.FlagSet, text string) bool {
	if !isCLIOption(text) {
		return false
	}
	if !strings.Contains(text, " ") {
		return true
	}
	name, _, explicit := strings.Cut(strings.TrimPrefix(text, "--"), "=")
	return explicit && f.Lookup(name) != nil
}

// isCLIOption follows argparse's distinction between options and negative
// numbers: -1 and -.5 are values, but -1m and -1e3 still look like options.
func isCLIOption(text string) bool {
	if len(text) < 2 || text[0] != '-' {
		return false
	}
	integer, fraction, decimal := strings.Cut(text[1:], ".")
	if decimal {
		return (integer != "" && !decimalDigits(integer)) || !decimalDigits(fraction)
	}
	return !decimalDigits(integer)
}

func decimalDigits(text string) bool {
	if text == "" {
		return false
	}
	for _, digit := range text {
		if !unicode.IsDigit(digit) {
			return false
		}
	}
	return true
}
