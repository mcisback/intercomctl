//go:build unix

package main

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseArgs(t *testing.T) {
	defs := []flagDef{
		{name: "data", typ: valueFlag},
		{name: "to", typ: valueFlag, repeat: true},
		{name: "peek", typ: boolFlag},
		{name: "to-user", typ: optionalFlag},
		{name: "detach", typ: boolFlag},
	}
	ok := []struct {
		args []string
		want map[string][]string
	}{
		{[]string{"--data", "x"}, map[string][]string{"data": {"x"}}},
		{[]string{"--data=a=b"}, map[string][]string{"data": {"a=b"}}},
		{[]string{"--data="}, map[string][]string{"data": {""}}},
		{[]string{"--data", "-"}, map[string][]string{"data": {"-"}}},
		{[]string{"--data", "--x"}, map[string][]string{"data": {"--x"}}},
		{[]string{"--data", "-h"}, map[string][]string{"data": {"-h"}}},
		{[]string{"--peek", "--to", "a", "--to=b,c"}, map[string][]string{"peek": {""}, "to": {"a", "b,c"}}},
		{[]string{"--to-user"}, map[string][]string{"to-user": {""}}},
		{[]string{"--to-user", "--peek"}, map[string][]string{"to-user": {""}, "peek": {""}}},
		{[]string{"--to-user", "Ann"}, map[string][]string{"to-user": {"Ann"}}},
		{[]string{"--to-user=Ann"}, map[string][]string{"to-user": {"Ann"}}},
		{[]string{"-d"}, map[string][]string{"detach": {""}}},
	}
	for _, c := range ok {
		p, err := parseArgs("x", defs, c.args)
		if err != nil || !reflect.DeepEqual(p.values, c.want) {
			t.Errorf("%q: got %v, %v", c.args, p.values, err)
		}
	}
	for _, args := range [][]string{
		{"--nope"}, {"--data"}, {"stray"}, {"--peek=1"}, {"-x"}, {"-p"}, {"--"},
		{"--data", "a", "--data", "b"}, {"--to-user="},
	} {
		_, err := parseArgs("x", defs, args)
		if err == nil || !strings.Contains(err.Error(), "valid flags of x: --data, --to, --peek") {
			t.Errorf("%q: got %v", args, err)
		}
	}
	for _, args := range [][]string{{"-h"}, {"--help"}, {"--peek", "--help"}} {
		if p, err := parseArgs("x", defs, args); err != nil || !p.help {
			t.Errorf("%q: no help, %v", args, err)
		}
	}
	// -d exists only where there is a --detach flag.
	if _, err := parseArgs("x", defs[:2], []string{"-d"}); err == nil {
		t.Error("-d accepted without --detach")
	}
}

func TestParseDuration(t *testing.T) {
	for in, want := range map[string]time.Duration{"30s": 30 * time.Second, "2m": 2 * time.Minute, "90": 90 * time.Second, "0": 0, "1.5": 1500 * time.Millisecond} {
		if got, err := parseDuration(in); err != nil || got != want {
			t.Errorf("%q: %v %v", in, got, err)
		}
	}
	for _, in := range []string{"", "x", "-1", "-5s", "NaN", "Inf", "1e30"} {
		if _, err := parseDuration(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
	if got := formatDuration(90 * time.Second); got != "90s" {
		t.Error(got)
	}
}
