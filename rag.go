package main

import (
	"crypto/md5"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// ── Data structures ─────────────────────────────────────────

type Chunk struct {
	ID       string          `json:"id"`
	Project  string          `json:"project"`
	Topic    string          `json:"topic"`
	Text     string          `json:"text"`
	FilePath string          `json:"file_path"`
	Vector   map[int]float64 `json:"vector"` // sparse TF-IDF vector
	Norm     float64         `json:"norm"`   // cached L2 magnitude of Vector
}

type VectorIndex struct {
	Chunks     []Chunk            `json:"chunks"`
	Vocabulary map[string]int     `json:"vocabulary"`
	IDF        map[string]float64 `json:"idf"`
	DocCount   int                `json:"doc_count"`
	BuildTime  string             `json:"build_time"`
	FileHashes map[string]string  `json:"file_hashes"`
}

type SearchResult struct {
	Chunk Chunk
	Score float64
}

var indexMu sync.Mutex

// ── Stop words ──────────────────────────────────────────────

var stopWords = map[string]bool{
	"a": true, "an": true, "the": true, "and": true, "or": true, "but": true,
	"in": true, "on": true, "at": true, "to": true, "for": true, "of": true,
	"with": true, "by": true, "from": true, "is": true, "are": true, "was": true,
	"were": true, "be": true, "been": true, "being": true, "have": true,
	"has": true, "had": true, "do": true, "does": true, "did": true, "will": true,
	"would": true, "could": true, "should": true, "may": true, "might": true,
	"shall": true, "can": true, "need": true, "must": true, "it": true,
	"its": true, "this": true, "that": true, "these": true, "those": true,
	"i": true, "me": true, "my": true, "we": true, "our": true, "you": true,
	"your": true, "he": true, "him": true, "his": true, "she": true, "her": true,
	"they": true, "them": true, "their": true, "what": true, "which": true,
	"who": true, "whom": true, "when": true, "where": true, "why": true,
	"how": true, "all": true, "each": true, "every": true, "both": true,
	"few": true, "more": true, "most": true, "other": true, "some": true,
	"such": true, "no": true, "not": true, "only": true, "own": true,
	"same": true, "so": true, "than": true, "too": true, "very": true,
	"just": true, "because": true, "as": true, "until": true, "while": true,
	"about": true, "between": true, "through": true, "during": true,
	"before": true, "after": true, "above": true, "below": true, "up": true,
	"down": true, "out": true, "off": true, "over": true, "under": true,
	"again": true, "then": true, "once": true, "here": true, "there": true,
	"if": true, "also": true, "into": true, "like": true, "use": true,
}

// ── Tokenizer ───────────────────────────────────────────────

var wordRe = regexp.MustCompile(`[a-z0-9]+`)

func tokenize(text string) []string {
	words := wordRe.FindAllString(strings.ToLower(text), -1)
	tokens := make([]string, 0, len(words))
	for _, w := range words {
		if len(w) < 2 || stopWords[w] {
			continue
		}
		tokens = append(tokens, stem(w))
	}
	return tokens
}

func stem(word string) string {
	n := len(word)
	// Check longer suffixes first to avoid false matches
	if n > 6 && strings.HasSuffix(word, "tion") {
		return word[:n-4]
	}
	if n > 6 && strings.HasSuffix(word, "ing") {
		return word[:n-3]
	}
	if n > 4 && strings.HasSuffix(word, "ed") {
		return word[:n-2]
	}
	if n > 4 && strings.HasSuffix(word, "ly") {
		return word[:n-2]
	}
	if n > 3 && strings.HasSuffix(word, "s") && !strings.HasSuffix(word, "ss") {
		return word[:n-1]
	}
	return word
}

// ── Chunking ────────────────────────────────────────────────

func chunkText(text string, wordsPerChunk, overlap int) []string {
	words := strings.Fields(text)
	if len(words) <= wordsPerChunk {
		return []string{text}
	}

	var chunks []string
	step := wordsPerChunk - overlap
	if step < 1 {
		step = 1
	}
	for i := 0; i < len(words); i += step {
		end := i + wordsPerChunk
		if end > len(words) {
			end = len(words)
		}
		chunks = append(chunks, strings.Join(words[i:end], " "))
		if end == len(words) {
			break
		}
	}
	return chunks
}

// ── TF-IDF ──────────────────────────────────────────────────

func buildVocabulary(tokensPerChunk [][]string) map[string]int {
	vocab := make(map[string]int)
	idx := 0
	for _, tokens := range tokensPerChunk {
		for _, t := range tokens {
			if _, ok := vocab[t]; !ok {
				vocab[t] = idx
				idx++
			}
		}
	}
	return vocab
}

func computeIDF(tokensPerChunk [][]string, vocab map[string]int) map[string]float64 {
	df := make(map[string]int)
	for _, tokens := range tokensPerChunk {
		seen := make(map[string]bool)
		for _, t := range tokens {
			if !seen[t] {
				df[t]++
				seen[t] = true
			}
		}
	}
	n := float64(len(tokensPerChunk))
	idf := make(map[string]float64, len(vocab))
	for term := range vocab {
		idf[term] = math.Log((1.0+n)/(1.0+float64(df[term]))) + 1.0
	}
	return idf
}

func vectorize(tokens []string, vocab map[string]int, idf map[string]float64) map[int]float64 {
	if len(tokens) == 0 {
		return nil
	}
	tf := make(map[string]int)
	for _, t := range tokens {
		tf[t]++
	}
	total := float64(len(tokens))
	vec := make(map[int]float64)
	for term, count := range tf {
		if idx, ok := vocab[term]; ok {
			vec[idx] = (float64(count) / total) * idf[term]
		}
	}
	return vec
}

// vectorNorm returns the L2 magnitude of a sparse vector.
func vectorNorm(v map[int]float64) float64 {
	var sum float64
	for _, x := range v {
		sum += x * x
	}
	return math.Sqrt(sum)
}

// cosineSimilarity computes cosine similarity between query vector a and
// chunk vector b. bNorm is the precomputed L2 magnitude of b (Chunk.Norm),
// avoiding a per-call recomputation of b's magnitude.
func cosineSimilarity(a, b map[int]float64, bNorm float64) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	var dot, magA float64
	for k, v := range a {
		magA += v * v
		if bv, ok := b[k]; ok {
			dot += v * bv
		}
	}
	denom := math.Sqrt(magA) * bNorm
	if denom < 1e-9 {
		return 0
	}
	return dot / denom
}

// ── Index building ──────────────────────────────────────────

// gatherChunks walks memoryDir once, reading and md5-hashing every .md file
// and splitting it into chunks. Both the staleness check and index building
// reuse this result so files are read/hashed only once per rebuild.
func gatherChunks() ([]Chunk, map[string]string, error) {
	var chunks []Chunk
	hashes := make(map[string]string)

	err := filepath.Walk(memoryDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, ".md") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}

		hash := fmt.Sprintf("%x", md5.Sum(data))
		hashes[path] = hash

		rel, _ := filepath.Rel(memoryDir, path)
		parts := strings.SplitN(rel, string(filepath.Separator), 2)

		project := ""
		topic := "notes"
		if len(parts) == 2 {
			project = parts[0]
			topic = strings.TrimSuffix(parts[1], ".md")
		} else {
			topic = strings.TrimSuffix(parts[0], ".md")
		}

		text := string(data)
		textChunks := chunkText(text, 200, 20)
		for i, ct := range textChunks {
			chunks = append(chunks, Chunk{
				ID:       fmt.Sprintf("%s/%s:%d", project, topic, i),
				Project:  project,
				Topic:    topic,
				Text:     ct,
				FilePath: path,
			})
		}
		return nil
	})
	return chunks, hashes, err
}

// buildIndexFromChunks computes the TF-IDF model for pre-gathered chunks,
// caches each chunk's vector norm, persists the index, and returns it.
// Callers must hold indexMu.
func buildIndexFromChunks(chunks []Chunk, hashes map[string]string) *VectorIndex {
	if len(chunks) == 0 {
		return &VectorIndex{
			Chunks:     chunks,
			Vocabulary: make(map[string]int),
			IDF:        make(map[string]float64),
			FileHashes: hashes,
			BuildTime:  time.Now().Format(time.RFC3339),
		}
	}

	tokensPerChunk := make([][]string, len(chunks))
	for i := range chunks {
		tokensPerChunk[i] = tokenize(chunks[i].Text)
	}
	vocab := buildVocabulary(tokensPerChunk)
	idf := computeIDF(tokensPerChunk, vocab)
	for i := range chunks {
		chunks[i].Vector = vectorize(tokensPerChunk[i], vocab, idf)
		chunks[i].Norm = vectorNorm(chunks[i].Vector)
	}

	idx := &VectorIndex{
		Chunks:     chunks,
		Vocabulary: vocab,
		IDF:        idf,
		DocCount:   len(chunks),
		BuildTime:  time.Now().Format(time.RFC3339),
		FileHashes: hashes,
	}

	if err := SaveIndex(idx); err != nil {
		fmt.Fprintf(os.Stderr, "warning: failed to persist RAG index: %v\n", err)
	}
	return idx
}

func BuildIndex() (*VectorIndex, error) {
	indexMu.Lock()
	defer indexMu.Unlock()

	chunks, hashes, err := gatherChunks()
	if err != nil {
		return nil, err
	}
	return buildIndexFromChunks(chunks, hashes), nil
}

func Search(index *VectorIndex, query string, topK int) []SearchResult {
	if index == nil || len(index.Chunks) == 0 {
		return nil
	}

	tokens := tokenize(query)
	qVec := vectorize(tokens, index.Vocabulary, index.IDF)
	if len(qVec) == 0 {
		return nil
	}

	results := make([]SearchResult, 0, len(index.Chunks))
	for i := range index.Chunks {
		c := index.Chunks[i]
		// Backfill Norm for indexes saved before Norm was persisted.
		if c.Norm == 0 {
			c.Norm = vectorNorm(c.Vector)
			index.Chunks[i].Norm = c.Norm
		}
		score := cosineSimilarity(qVec, c.Vector, c.Norm)
		if score > 0.01 {
			results = append(results, SearchResult{Chunk: c, Score: score})
		}
	}

	sort.Slice(results, func(i, j int) bool {
		return results[i].Score > results[j].Score
	})

	if len(results) > topK {
		results = results[:topK]
	}
	return results
}

// ── Persistence ─────────────────────────────────────────────

func SaveIndex(index *VectorIndex) error {
	data, err := json.Marshal(index)
	if err != nil {
		return err
	}
	tmp := indexFile + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, indexFile)
}

func LoadIndex() (*VectorIndex, error) {
	data, err := os.ReadFile(indexFile)
	if err != nil {
		return nil, err
	}
	var idx VectorIndex
	if err := json.Unmarshal(data, &idx); err != nil {
		return nil, err
	}
	// Backfill cached norms for indexes persisted before Norm existed.
	for i := range idx.Chunks {
		if idx.Chunks[i].Norm == 0 {
			idx.Chunks[i].Norm = vectorNorm(idx.Chunks[i].Vector)
		}
	}
	return &idx, nil
}

// indexIsStale reports whether the already-loaded index is stale relative to
// the given current file hashes.
func indexIsStale(idx *VectorIndex, currentHashes map[string]string) bool {
	if len(currentHashes) != len(idx.FileHashes) {
		return true
	}
	for path, hash := range currentHashes {
		if idx.FileHashes[path] != hash {
			return true
		}
	}
	return false
}

// ── Convenience ─────────────────────────────────────────────

func rebuildIndex() {
	BuildIndex()
}

func runRAGSearch(query string) string {
	var idx *VectorIndex

	// Walk + read + hash the corpus exactly once for this request.
	chunks, hashes, gerr := gatherChunks()

	if gerr == nil {
		if loaded, err := LoadIndex(); err == nil && !indexIsStale(loaded, hashes) {
			idx = loaded
		}
	}

	if idx == nil {
		if gerr == nil {
			// Reuse the already-gathered chunks/hashes; no second read.
			indexMu.Lock()
			idx = buildIndexFromChunks(chunks, hashes)
			indexMu.Unlock()
		} else {
			var err error
			idx, err = BuildIndex()
			if err != nil {
				return "[Search failed: could not build index]"
			}
		}
	}

	results := Search(idx, query, 5)
	if len(results) == 0 {
		return "[No relevant results found for: " + query + "]"
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("[Search results for \"%s\"]:\n", query))
	for _, r := range results {
		sb.WriteString(fmt.Sprintf("\n--- [%s] (score: %.2f) ---\n", r.Chunk.ID, r.Score))
		text := r.Chunk.Text
		if len(text) > 800 {
			text = truncAt(text, 800) + "..."
		}
		sb.WriteString(text)
		sb.WriteByte('\n')
	}
	return sb.String()
}
