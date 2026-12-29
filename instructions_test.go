//go:build unix

package main

import (
	"os"
	"strings"
	"testing"
)

func TestSkillAndReadmeAreComplete(t *testing.T) {
	front, _, ok := strings.Cut(strings.TrimPrefix(agentInstructions, "---\n"), "\n---\n")
	if !ok || !strings.HasPrefix(agentInstructions, "---\n") || !strings.Contains(front, "name: intercomctl\n") || !strings.Contains(front, "description: Use when") {
		t.Error("SKILL.md lacks its frontmatter")
	}
	// ASCII survives every shell and redirect.
	for _, r := range agentInstructions {
		if r > 127 {
			t.Errorf("non-ASCII character %q in SKILL.md", r)
			break
		}
	}
	readme, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range commands() {
		for name, doc := range map[string]string{"SKILL.md": agentInstructions, "README.md": string(readme)} {
			if !strings.Contains(doc, c.name) {
				t.Errorf("%s does not mention %s", name, c.name)
			}
		}
	}
}
