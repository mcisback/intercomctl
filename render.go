//go:build unix

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"
)

// sanitize keeps untrusted text from driving the terminal or hiding a line
// break from the code that prefixes lines.
func sanitize(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case r < 0x20 || (r >= 0x7f && r <= 0x9f):
			fmt.Fprintf(&b, `\x%02x`, r)
		case r == '\u2028' || r == '\u2029': // some readers break lines here
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// contentLines returns the content as safe lines: strings as they are, other
// JSON indented.
func contentLines(data json.RawMessage) []string {
	var text string
	if len(data) == 0 || data[0] != '"' || json.Unmarshal(data, &text) != nil {
		var buf bytes.Buffer
		if json.Indent(&buf, data, "", "  ") == nil {
			text = buf.String()
		} else {
			text = string(data)
		}
	}
	return strings.Split(sanitize(text), "\n")
}

// renderText formats messages for injection into an agent's conversation.
// Every content line starts with "|", so only the tool writes "[" at column 0.
func renderText(msgs []Message, reader, identityFlag string) string {
	var b strings.Builder
	for i, m := range msgs {
		if i > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "[Intercom message %d from %s (%s)]\n", m.ID, m.From, m.FromKind)
		if m.Action != "" {
			fmt.Fprintf(&b, "[Action: %s]\n", m.Action)
		}
		if m.ReplyTo > 0 {
			fmt.Fprintf(&b, "[In reply to message %d]\n", m.ReplyTo)
		}
		for _, line := range contentLines(m.Data) {
			if line == "" {
				b.WriteString("|\n")
			} else {
				b.WriteString("| " + line + "\n")
			}
		}
		if m.ExpectsReply {
			fmt.Fprintf(&b, "[A reply is expected. Run: intercomctl reply %s %s --message %d --data \"...\"]\n", identityFlag, reader, m.ID)
		}
	}
	return b.String()
}

type painter bool

func (p painter) wrap(code, s string) string {
	if !p {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func renderMessage(m *Message, color painter) string {
	to := strings.Join(m.To, ", ")
	switch m.Scope {
	case scopeRole:
		to = fmt.Sprintf("role:%s (%s)", m.Role, to)
	case scopeBroadcast:
		to = "all"
	case scopeUsers, scopeMonitors:
		to = m.Scope
	}
	head := fmt.Sprintf("%s %s %s (%s) → %s", color.wrap("2", m.TS.Local().Format(time.TimeOnly)),
		color.wrap("1", fmt.Sprintf("#%d", m.ID)), color.wrap("36", m.From), m.FromKind, to)
	switch {
	case m.Action != "":
		head += "  [" + m.Action + "]"
	case m.Scope == scopeBroadcast && m.ReplyTo == 0:
		head += "  [broadcast]"
	}
	if m.ReplyTo > 0 {
		head += fmt.Sprintf("  ↳ re #%d", m.ReplyTo)
	}
	if m.ExpectsReply {
		head += "  " + color.wrap("33", "? reply expected")
	}
	var b strings.Builder
	b.WriteString(head + "\n")
	for _, line := range contentLines(m.Data) {
		b.WriteString("    " + line + "\n")
	}
	return b.String()
}

func renderParticipantEvent(at time.Time, change string, p ParticipantView, color painter) string {
	sign := map[string]string{"registered": "+", "updated": "~", "unregistered": "-"}[change]
	line := fmt.Sprintf("%s %s %s (%s) %s", at.Local().Format(time.TimeOnly), sign, p.ID, p.Kind, change)
	if len(p.Roles) > 0 {
		line += " [" + strings.Join(p.Roles, ", ") + "]"
	}
	return color.wrap("2", sanitize(line)) + "\n"
}

func renderWho(w io.Writer, list []ParticipantListItem) error {
	t := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(t, "ID\tKIND\tROLES\tONLINE\tUNREAD\tOPEN")
	for _, p := range list {
		roles, online := strings.Join(p.Roles, ","), "no"
		if roles == "" {
			roles = "-"
		}
		if p.Online {
			online = "yes"
		}
		fmt.Fprintf(t, "%s\t%s\t%s\t%s\t%d\t%d\n", sanitize(p.ID), sanitize(p.Kind), sanitize(roles), online, p.Unread, p.Open)
	}
	return t.Flush()
}
