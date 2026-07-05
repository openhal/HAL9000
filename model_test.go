package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// setupTestDirs points the global data-dir variables at a temp directory so
// tests never touch ~/.config/hal9000 or the user's working directory.
func setupTestDirs(t *testing.T) {
	t.Helper()
	tmp := t.TempDir()
	oldBase, oldData, oldSpecs, oldMem, oldSess, oldVec, oldIdx :=
		baseDir, dataDir, specsDir, memoryDir, sessionFile, vectorsDir, indexFile
	baseDir = filepath.Join(tmp, "work")
	dataDir = filepath.Join(tmp, "data")
	specsDir = filepath.Join(dataDir, "projects", "specs")
	memoryDir = filepath.Join(dataDir, "projects", "memory")
	sessionFile = filepath.Join(dataDir, "projects", "session.json")
	vectorsDir = filepath.Join(dataDir, "projects", "vectors")
	indexFile = filepath.Join(vectorsDir, "index.json")
	for _, d := range []string{baseDir, specsDir, memoryDir, vectorsDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		baseDir, dataDir, specsDir, memoryDir, sessionFile, vectorsDir, indexFile =
			oldBase, oldData, oldSpecs, oldMem, oldSess, oldVec, oldIdx
	})
}

func newTestModel(t *testing.T) model {
	t.Helper()
	setupTestDirs(t)
	return model{
		conversation:   &halConversation{},
		orch:           newOrchestrator(),
		workerStatuses: make(map[string]workerStatus),
		builtSpecs:     make(map[string]bool),
		chatScrollMax:  new(int),
	}
}

func TestParseCommand(t *testing.T) {
	if c := parseCommand("/scan ~/repo"); c == nil || c.name != "scan" || c.arg != "~/repo" {
		t.Errorf("parseCommand(/scan) = %+v", c)
	}
	if c := parseCommand("/q"); c == nil || c.name != "questions" {
		t.Errorf("expected /q alias to map to questions, got %+v", c)
	}
	if parseCommand("hello world") != nil {
		t.Error("non-slash text should not parse as command")
	}
	if parseCommand("/bogus") != nil {
		t.Error("unknown command should return nil")
	}
	if c := parseCommand("/FORGET all"); c == nil || c.name != "forget" || c.arg != "all" {
		t.Errorf("expected case-insensitive command, got %+v", c)
	}
}

func TestFirstSentence(t *testing.T) {
	if s := firstSentence("Hello there, friend. Second sentence."); s != "Hello there, friend." {
		t.Errorf("firstSentence = %q", s)
	}
	// Early period (< 10 chars in) is skipped as a likely abbreviation
	if s := firstSentence("Dr. Smith says the build is done. More."); s != "Dr. Smith says the build is done." {
		t.Errorf("firstSentence = %q", s)
	}
	// No sentence end: capped at 80 runes without splitting multibyte
	long := strings.Repeat("é", 120)
	if got := firstSentence(long); len([]rune(got)) != 80 {
		t.Errorf("expected 80-rune cap, got %d runes", len([]rune(got)))
	}
}

func TestResolveModelArg(t *testing.T) {
	if got, ok := resolveModelArg("sonnet"); !ok || got != "sonnet" {
		t.Errorf("alias: got %q ok=%v", got, ok)
	}
	if got, ok := resolveModelArg("Opus 4.6"); !ok || got != "claude-opus-4-6" {
		t.Errorf("display name: got %q ok=%v", got, ok)
	}
	if got, ok := resolveModelArg("claude-haiku-4-5-20251001"); !ok || got == "" {
		t.Errorf("id: got %q ok=%v", got, ok)
	}
	if _, ok := resolveModelArg("gpt-9"); ok {
		t.Error("expected rejection of unknown model")
	}
}

func TestSaveSpecListSpecsRoundtrip(t *testing.T) {
	setupTestDirs(t)
	repo := filepath.Join(baseDir, "myapp")
	fpath, err := saveSpec("My App", "a test app", repo, "# My App\nBody")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(filepath.Base(fpath), "my_app") {
		t.Errorf("unexpected spec filename: %s", fpath)
	}

	// Second save with the same name must not clobber the first
	fpath2, err := saveSpec("My App", "another", repo, "# My App\nOther")
	if err != nil {
		t.Fatal(err)
	}
	if fpath2 == fpath {
		t.Error("saveSpec overwrote an existing spec file")
	}

	specs := listSpecs()
	if len(specs) != 2 {
		t.Fatalf("expected 2 specs, got %d", len(specs))
	}
	found := false
	for _, s := range specs {
		if s.name == "My App" && s.repoPath == repo && strings.Contains(s.specText, "Body") {
			found = true
		}
	}
	if !found {
		t.Errorf("roundtrip lost data: %+v", specs)
	}
}

func TestHandleNewSpecUsesRepositoryLine(t *testing.T) {
	m := newTestModel(t)
	repo := filepath.Join(baseDir, "existing-repo")
	spec := "# shaw\nRepository: " + repo + "\n\nAdd a resume-last-game toggle."

	m = handleNewSpec(m, spec)

	if len(m.projectSpecs) != 1 {
		t.Fatalf("expected 1 project, got %d", len(m.projectSpecs))
	}
	if got := m.projectSpecs[0].repoPath; got != repo {
		t.Errorf("repoPath = %q, want %q", got, repo)
	}
	// The junk directory that the old code would have created must not exist
	junk := filepath.Join(baseDir, "shaw")
	if _, err := os.Stat(junk); err == nil && junk != repo {
		t.Errorf("junk directory created at %s", junk)
	}
}

func TestHandleNewSpecUpdatesExistingProjectInPlace(t *testing.T) {
	m := newTestModel(t)
	repo := filepath.Join(baseDir, "shaw")

	m = handleNewSpec(m, "# shaw\nRepository: "+repo+"\n\nInitial build.")
	if len(m.projectSpecs) != 1 {
		t.Fatalf("expected 1 project, got %d", len(m.projectSpecs))
	}
	m.builtSpecs["shaw"] = true // simulate a completed build

	// A follow-up task spec pointing at the same repo, task-flavored title
	m = handleNewSpec(m, "# shaw — resume last game toggle\nRepository: "+repo+"\n\nAdd the toggle.")

	if len(m.projectSpecs) != 1 {
		t.Fatalf("expected in-place update to keep 1 project, got %d: %+v", len(m.projectSpecs), projectNames(m.projectSpecs))
	}
	p := m.projectSpecs[0]
	if p.name != "shaw" {
		t.Errorf("project renamed to %q", p.name)
	}
	if p.repoPath != repo {
		t.Errorf("repoPath changed to %q", p.repoPath)
	}
	if !strings.Contains(p.specText, "Add the toggle.") {
		t.Error("spec text was not updated")
	}
	if m.builtSpecs["shaw"] {
		t.Error("built flag not cleared — new work would be silently skipped")
	}
}

func TestHandleNewSpecMatchesExistingByName(t *testing.T) {
	m := newTestModel(t)
	m = handleNewSpec(m, "# todo-app\n\nA todo application.")
	first := m.projectSpecs[0].repoPath

	// Same project name, no Repository line and no scan path → update, not "todo-app 2"
	m = handleNewSpec(m, "# todo-app\n\nNow with dark mode.")
	if len(m.projectSpecs) != 1 {
		t.Fatalf("expected 1 project, got %d", len(m.projectSpecs))
	}
	if m.projectSpecs[0].repoPath != first {
		t.Errorf("repoPath changed from %q to %q", first, m.projectSpecs[0].repoPath)
	}
	if !strings.Contains(m.projectSpecs[0].specText, "dark mode") {
		t.Error("spec text was not updated")
	}
}

func TestHandleNewSpecConsumesScanPath(t *testing.T) {
	m := newTestModel(t)
	scanned := filepath.Join(baseDir, "scanned-repo")
	m.lastScanPath = scanned

	m = handleNewSpec(m, "# fresh-task\n\nDo the thing.")
	if m.projectSpecs[0].repoPath != scanned {
		t.Errorf("repoPath = %q, want scanned path %q", m.projectSpecs[0].repoPath, scanned)
	}
	if m.lastScanPath != "" {
		t.Error("lastScanPath not consumed")
	}
}

func TestHandleNewSpecBrandNewProject(t *testing.T) {
	m := newTestModel(t)
	m = handleNewSpec(m, "# Brand New App\n\nA new thing.")
	want := filepath.Join(baseDir, "brand-new-app")
	if m.projectSpecs[0].repoPath != want {
		t.Errorf("repoPath = %q, want %q", m.projectSpecs[0].repoPath, want)
	}
}

func TestProgressLineUpsertAndClear(t *testing.T) {
	m := newTestModel(t)
	m.addMsg("system", "", "build started", nil)

	m.upsertProgress("shaw", "Creating database schema")
	m.upsertProgress("shaw", "Creating database schema") // no-op, same text
	if n := countProgress(m.messages, "shaw"); n != 1 {
		t.Fatalf("expected 1 progress line, got %d", n)
	}

	m.addMsg("system", "", "something else", nil)
	m.upsertProgress("shaw", "Running tests")
	if n := countProgress(m.messages, "shaw"); n != 1 {
		t.Fatalf("expected 1 progress line after update, got %d", n)
	}
	last := m.messages[len(m.messages)-1]
	if last.role != "progress" || last.text != "Running tests" {
		t.Errorf("updated progress line should move to bottom, got %+v", last)
	}

	// Second worker keeps its own independent line
	m.upsertProgress("other", "Installing deps")
	if n := countProgress(m.messages, "other"); n != 1 {
		t.Fatalf("expected 1 progress line for other worker, got %d", n)
	}

	m.clearProgress("shaw")
	if n := countProgress(m.messages, "shaw"); n != 0 {
		t.Errorf("expected shaw progress cleared, got %d", n)
	}
	if n := countProgress(m.messages, "other"); n != 1 {
		t.Errorf("clearProgress removed the wrong worker's line")
	}
}

func countProgress(msgs []chatMessage, name string) int {
	n := 0
	for _, msg := range msgs {
		if msg.role == "progress" && msg.name == name {
			n++
		}
	}
	return n
}
