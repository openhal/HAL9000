package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExtractQuestion(t *testing.T) {
	q := extractQuestion(`some preamble
{"type": "question", "text": "Which DB?", "options": ["Postgres", "SQLite"]}
trailing`)
	if q == nil {
		t.Fatal("expected question, got nil")
	}
	if q.Text != "Which DB?" || len(q.Options) != 2 {
		t.Errorf("unexpected question: %+v", q)
	}

	if extractQuestion("no question here") != nil {
		t.Error("expected nil for text without marker")
	}

	// Missing options fall back to defaults
	q = extractQuestion(`{"type": "question", "text": "Proceed?"}`)
	if q == nil || len(q.Options) != 3 {
		t.Errorf("expected default options, got %+v", q)
	}

	// Marker present but invalid JSON
	if q := extractQuestion(`the word "question" appears but no JSON`); q != nil {
		t.Errorf("expected nil for invalid JSON, got %+v", q)
	}
}

func TestExtractAllSpecs(t *testing.T) {
	h := &halConversation{}
	specs := h.extractAllSpecs("a <spec>first</spec> b <spec>second</spec> c")
	if len(specs) != 2 || specs[0] != "first" || specs[1] != "second" {
		t.Errorf("unexpected specs: %v", specs)
	}
	if got := h.extractAllSpecs("<spec>unclosed"); len(got) != 0 {
		t.Errorf("expected no specs for unclosed tag, got %v", got)
	}
}

func TestCleanDisplayText(t *testing.T) {
	in := `<voice>Hello.</voice>
Visible text.
<memory project="p" topic="notes">secret</memory>
<portfolio project="p">summary</portfolio>
<search query="x"/>
<discontinue project="p"/>
<project_path path="/tmp/x"/>
<spec>hidden spec</spec>
<start_build/>
End.`
	out := cleanDisplayText(in)
	for _, forbidden := range []string{"<voice>", "<memory", "<portfolio", "<search", "<discontinue", "<project_path", "<spec>", "<start_build", "secret", "hidden spec"} {
		if strings.Contains(out, forbidden) {
			t.Errorf("cleanDisplayText left %q in output:\n%s", forbidden, out)
		}
	}
	if !strings.Contains(out, "Visible text.") || !strings.Contains(out, "End.") {
		t.Errorf("cleanDisplayText removed visible content:\n%s", out)
	}
	if strings.Contains(out, "\n\n\n") {
		t.Error("cleanDisplayText left triple blank lines")
	}
}

func TestExtractVoiceAndTags(t *testing.T) {
	if v := extractVoice("<voice>Good morning.</voice>rest"); v != "Good morning." {
		t.Errorf("extractVoice = %q", v)
	}
	if s := extractSearch(`<search query="auth flow"/>`); s != "auth flow" {
		t.Errorf("extractSearch = %q", s)
	}
	if d := extractDiscontinue(`<discontinue project="old-app"/>`); d != "old-app" {
		t.Errorf("extractDiscontinue = %q", d)
	}
}

func TestExtractProjectPath(t *testing.T) {
	if p := extractProjectPath(`<project_path path="/tmp/myapp"/>`); p != "/tmp/myapp" {
		t.Errorf("expected /tmp/myapp, got %q", p)
	}
	if p := extractProjectPath(`<project_path path="relative/path"/>`); p != "" {
		t.Errorf("expected rejection of relative path, got %q", p)
	}
	if p := extractProjectPath(`<project_path path="/tmp/../etc"/>`); p != "" {
		t.Errorf("expected rejection of traversal path, got %q", p)
	}
}

func TestExtractAllMemories(t *testing.T) {
	mems := extractAllMemories(`<memory project="app" topic="architecture">layered</memory>
<memory project="app">untopiced</memory>`)
	if len(mems) != 2 {
		t.Fatalf("expected 2 memories, got %d", len(mems))
	}
	if mems[0].topic != "architecture" || mems[0].content != "layered" {
		t.Errorf("unexpected first memory: %+v", mems[0])
	}
	if mems[1].topic != "notes" {
		t.Errorf("expected default topic notes, got %q", mems[1].topic)
	}
}

func TestExtractSpecRepoPath(t *testing.T) {
	home, _ := os.UserHomeDir()
	cases := []struct {
		name, spec, want string
	}{
		{"plain", "# App\nRepository: /tmp/existing-repo\nBody", "/tmp/existing-repo"},
		{"bold markdown", "# App\n**Repository:** /tmp/repo2\n", "/tmp/repo2"},
		{"backticks", "# App\nRepository: `/tmp/repo3`\n", "/tmp/repo3"},
		{"bullet", "# App\n- Repository: /tmp/repo4\n", "/tmp/repo4"},
		{"repo_path variant", "# App\nrepo_path: /tmp/repo5\n", "/tmp/repo5"},
		{"tilde", "# App\nRepository: ~/code/thing\n", filepath.Join(home, "code", "thing")},
		{"relative rejected", "# App\nRepository: some/relative\n", ""},
		{"traversal rejected", "# App\nRepository: /tmp/../etc\n", ""},
		{"absent", "# App\nNo repo line here.\n", ""},
	}
	for _, c := range cases {
		if got := extractSpecRepoPath(c.spec); got != c.want {
			t.Errorf("%s: extractSpecRepoPath = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestSanitizeProjectName(t *testing.T) {
	cases := []struct{ in, want string }{
		{"shaw — resume last game toggle", "shaw-resume-last-game-toggle"},
		{"My Cool App!", "my-cool-app"},
		{"---", "project"},
		{"", "project"},
		{"already-clean", "already-clean"},
		{"..", "project"},
		{"UPPER case", "upper-case"},
	}
	for _, c := range cases {
		if got := sanitizeProjectName(c.in); got != c.want {
			t.Errorf("sanitizeProjectName(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	if strings.Contains(sanitizeProjectName("a — b — c"), "--") {
		t.Error("sanitizeProjectName left a hyphen run")
	}
}

func TestTruncAt(t *testing.T) {
	s := "héllo wörld"
	got := truncAt(s, 3)
	if !strings.HasPrefix(s, got) {
		t.Errorf("truncAt broke prefix: %q", got)
	}
	for _, r := range got {
		if r == '�' {
			t.Errorf("truncAt split a rune: %q", got)
		}
	}
	if truncAt("abc", 10) != "abc" {
		t.Error("truncAt modified short string")
	}
}

func TestExtractActivity(t *testing.T) {
	if a := extractActivity("Creating database schema for users\nmore"); a != "Creating database schema for users" {
		t.Errorf("extractActivity = %q", a)
	}
	if a := extractActivity("random chatter"); a != "" {
		t.Errorf("expected empty activity, got %q", a)
	}
	long := "Writing " + strings.Repeat("x", 100)
	if a := extractActivity(long); len(a) > 50 {
		t.Errorf("activity not truncated: %d chars", len(a))
	}
}
