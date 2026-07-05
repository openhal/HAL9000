package main

import (
	"strings"
	"testing"
)

func TestTokenize(t *testing.T) {
	tokens := tokenize("The quick brown foxes are running through the API!")
	joined := strings.Join(tokens, " ")
	for _, stop := range []string{"the", "are"} {
		for _, tok := range tokens {
			if tok == stop {
				t.Errorf("stop word %q survived tokenization", stop)
			}
		}
	}
	if !strings.Contains(joined, "fox") {
		t.Errorf("expected stemmed 'fox' in %v", tokens)
	}
	if !strings.Contains(joined, "api") {
		t.Errorf("expected lowercased 'api' in %v", tokens)
	}
}

func TestStem(t *testing.T) {
	cases := []struct{ in, want string }{
		{"running", "runn"},
		{"databases", "database"},
		{"class", "class"}, // ss suffix preserved
		{"cat", "cat"},
	}
	for _, c := range cases {
		if got := stem(c.in); got != c.want {
			t.Errorf("stem(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestChunkText(t *testing.T) {
	words := make([]string, 500)
	for i := range words {
		words[i] = "word"
	}
	text := strings.Join(words, " ")
	chunks := chunkText(text, 200, 20)
	if len(chunks) < 2 {
		t.Fatalf("expected multiple chunks, got %d", len(chunks))
	}
	if got := chunkText("short text", 200, 20); len(got) != 1 || got[0] != "short text" {
		t.Errorf("short text should be a single chunk, got %v", got)
	}
}

func TestBuildIndexAndSearch(t *testing.T) {
	setupTestDirs(t)
	if err := saveMemory("alpha", "architecture", "The backend uses a Postgres database with a REST API layer."); err != nil {
		t.Fatal(err)
	}
	if err := saveMemory("beta", "notes", "The mobile client is written in Swift and renders charts."); err != nil {
		t.Fatal(err)
	}

	idx, err := BuildIndex()
	if err != nil {
		t.Fatal(err)
	}
	if len(idx.Chunks) < 2 {
		t.Fatalf("expected at least 2 chunks, got %d", len(idx.Chunks))
	}

	results := Search(idx, "postgres database backend", 5)
	if len(results) == 0 {
		t.Fatal("expected search results")
	}
	if results[0].Chunk.Project != "alpha" {
		t.Errorf("top result project = %q, want alpha", results[0].Chunk.Project)
	}

	// Persistence roundtrip
	loaded, err := LoadIndex()
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Chunks) != len(idx.Chunks) {
		t.Errorf("loaded %d chunks, saved %d", len(loaded.Chunks), len(idx.Chunks))
	}

	// Staleness detection
	_, hashes, err := gatherChunks()
	if err != nil {
		t.Fatal(err)
	}
	if indexIsStale(loaded, hashes) {
		t.Error("fresh index reported stale")
	}
	if err := saveMemory("alpha", "notes", "New fact appended."); err != nil {
		t.Fatal(err)
	}
	_, hashes2, _ := gatherChunks()
	if !indexIsStale(loaded, hashes2) {
		t.Error("index not reported stale after memory change")
	}
}

func TestRunRAGSearchEmptyCorpus(t *testing.T) {
	setupTestDirs(t)
	out := runRAGSearch("anything")
	if !strings.Contains(out, "No relevant") {
		t.Errorf("expected no-results message, got %q", out)
	}
}

func TestSaveMemoryTopicRouting(t *testing.T) {
	setupTestDirs(t)
	if err := saveMemory("proj", "architecture", "fact one"); err != nil {
		t.Fatal(err)
	}
	if err := saveMemory("proj", "not-a-real-topic", "fact two"); err != nil {
		t.Fatal(err)
	}
	topics := listProjectTopics("proj")
	hasArch, hasNotes := false, false
	for _, tp := range topics {
		if tp == "architecture" {
			hasArch = true
		}
		if tp == "notes" {
			hasNotes = true
		}
	}
	if !hasArch || !hasNotes {
		t.Errorf("expected architecture+notes topics, got %v", topics)
	}
	if got := readMemoryTopic("proj", "architecture"); !strings.Contains(got, "fact one") {
		t.Errorf("readMemoryTopic = %q", got)
	}
}
