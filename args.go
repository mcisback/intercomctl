//go:build unix

package main

import (
	"fmt"
	"slices"
	"strings"
)

type flagType int

const (
	boolFlag flagType = iota
	valueFlag
	optionalFlag // takes the next argument unless it is missing or starts with --
)

type flagDef struct {
	name    string // without the leading dashes
	typ     flagType
	repeat  bool
	example string // shown by <command> --help
	help    string
}

type parsed struct {
	values map[string][]string
	help   bool
}

func (p parsed) has(name string) bool { _, ok := p.values[name]; return ok }

// get returns the last value of a flag, or "".
func (p parsed) get(name string) string {
	v := p.values[name]
	if len(v) == 0 {
		return ""
	}
	return v[len(v)-1]
}

func validFlags(defs []flagDef) string {
	names := []string{}
	for _, d := range defs {
		names = append(names, "--"+d.name)
	}
	return strings.Join(append(names, "--help"), ", ")
}

func parseArgs(cmd string, defs []flagDef, args []string) (parsed, error) {
	p := parsed{values: map[string][]string{}}
	fail := func(format string, a ...any) (parsed, error) {
		return p, fmt.Errorf("%s; valid flags of %s: %s", fmt.Sprintf(format, a...), cmd, validFlags(defs))
	}
	find := func(name string) int {
		return slices.IndexFunc(defs, func(d flagDef) bool { return d.name == name })
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "-h" || arg == "--help":
			p.help = true
			return p, nil
		case arg == "-d" && find("detach") >= 0:
			arg = "--detach"
		}
		body, ok := strings.CutPrefix(arg, "--")
		if !ok || body == "" {
			if strings.HasPrefix(arg, "-") {
				return fail("unknown flag %q", arg)
			}
			return fail("unexpected argument %q (quote a value that contains spaces and put its flag before it)", arg)
		}
		name, value, inline := strings.Cut(body, "=")
		n := find(name)
		if n < 0 {
			return fail("unknown flag --%s", name)
		}
		d := defs[n]
		switch d.typ {
		case boolFlag:
			if inline {
				return fail("--%s takes no value", name)
			}
		case valueFlag:
			if !inline {
				if i+1 >= len(args) {
					return fail("--%s needs a value", name)
				}
				i++
				value = args[i]
			}
		case optionalFlag:
			if !inline && i+1 < len(args) && !strings.HasPrefix(args[i+1], "--") {
				i++
				value, inline = args[i], true
			}
			if inline && value == "" {
				return fail("--%s was given an empty value", name)
			}
		}
		if p.has(name) && !d.repeat {
			return fail("--%s is given twice", name)
		}
		p.values[name] = append(p.values[name], value)
	}
	return p, nil
}
