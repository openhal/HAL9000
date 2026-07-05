package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

var errInterrupted = errors.New("interrupted")

var specNameRe = regexp.MustCompile(`[^\w\-]`)

// ── HAL Conversation ────────────────────────────────────────

type halConversation struct {
	sendMu    sync.Mutex   // serializes concurrent send() calls
	sessionMu sync.RWMutex // guards reads/writes of sessionID ONLY
	sessionID string
	cancelMu  sync.Mutex
	cancelFn  context.CancelFunc
	gen       uint64 // guarded by cancelMu; bumped on interrupt
}

// getSessionID returns the session ID under the session lock.
func (h *halConversation) getSessionID() string {
	h.sessionMu.RLock()
	defer h.sessionMu.RUnlock()
	return h.sessionID
}

// setSessionID stores the session ID under the session lock.
func (h *halConversation) setSessionID(id string) {
	h.sessionMu.Lock()
	defer h.sessionMu.Unlock()
	h.sessionID = id
}

// interrupt cancels any in-flight send
func (h *halConversation) interrupt() {
	h.cancelMu.Lock()
	defer h.cancelMu.Unlock()
	h.gen++
	if h.cancelFn != nil {
		h.cancelFn()
		h.cancelFn = nil
	}
}

// generation returns the current interrupt generation.
func (h *halConversation) generation() uint64 {
	h.cancelMu.Lock()
	defer h.cancelMu.Unlock()
	return h.gen
}

func (h *halConversation) send(gen uint64, userMsg string) (string, error) {
	h.sendMu.Lock()
	defer h.sendMu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.cancelMu.Lock()
	if h.gen != gen {
		h.cancelMu.Unlock()
		return "", errInterrupted
	}
	h.cancelFn = cancel
	h.cancelMu.Unlock()
	defer func() {
		h.cancelMu.Lock()
		h.cancelFn = nil
		h.cancelMu.Unlock()
	}()

	// Read the current session ID briefly; do NOT hold the session lock
	// across the blocking cmd.Output() exec below.
	sessionID := h.getSessionID()

	var prompt string
	if sessionID == "" {
		// First message: include system prompt + portfolio summary only (saves tokens)
		var sb strings.Builder
		sb.WriteString(halSystemPrompt)
		portfolio := loadPortfolio()
		if portfolio != "" {
			sb.WriteString("\n\n## Project Portfolio\n")
			sb.WriteString(portfolio)
		}
		sb.WriteString("\n\nUser: ")
		sb.WriteString(userMsg)
		prompt = sb.String()
	} else {
		prompt = userMsg
	}

	// Use "--" to prevent prompt from being parsed as flags
	args := []string{"-p", "--output-format", "json", "--dangerously-skip-permissions"}
	if m := getClaudeModel(); m != "" {
		args = append(args, "--model", m)
	}
	if t := getThinkingBudget(); t != "" {
		args = append(args, "--effort", t)
	}
	if sessionID != "" {
		args = append(args, "--resume", sessionID)
	}
	args = append(args, "--", prompt)

	cmd := exec.CommandContext(ctx, claudeBin, args...)

	var stderr strings.Builder
	cmd.Stderr = &stderr

	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() == context.Canceled {
			return "", errInterrupted
		}
		errDetail := strings.TrimSpace(stderr.String())
		if errDetail != "" {
			return "", fmt.Errorf("claude: %s", errDetail)
		}
		return "", fmt.Errorf("claude: %w", err)
	}

	var data struct {
		SessionID string      `json:"session_id"`
		Result    interface{} `json:"result"`
	}
	if err := json.Unmarshal(out, &data); err != nil {
		return strings.TrimSpace(string(out)), nil
	}

	if data.SessionID != "" {
		h.setSessionID(data.SessionID)
	}

	switch v := data.Result.(type) {
	case string:
		return v, nil
	case []interface{}:
		var parts []string
		for _, block := range v {
			if m, ok := block.(map[string]interface{}); ok {
				if m["type"] == "text" {
					if text, ok := m["text"].(string); ok {
						parts = append(parts, text)
					}
				}
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n"), nil
		}
	}

	return strings.TrimSpace(string(out)), nil
}

// extractAllSpecs returns every <spec>...</spec> block in response order.
// HAL may emit multiple specs in one turn (e.g. "build 3 todo apps"), so
// all blocks are collected.
func (h *halConversation) extractAllSpecs(response string) []string {
	var specs []string
	rest := response
	for {
		start := strings.Index(rest, "<spec>")
		if start < 0 {
			return specs
		}
		end := strings.Index(rest, "</spec>")
		if end < 0 || end <= start {
			return specs
		}
		specs = append(specs, strings.TrimSpace(rest[start+6:end]))
		rest = rest[end+len("</spec>"):]
	}
}

func (h *halConversation) checkStartBuild(response string) bool {
	return strings.Contains(response, "<start_build/>") || strings.Contains(response, "<start_build />")
}

// specRepoLineRe matches a "Repository: /abs/path" line inside a spec,
// tolerating markdown decoration (bold markers, list bullets, backticks).
var specRepoLineRe = regexp.MustCompile(`(?mi)^[ \t>*-]*\**(?:repository|repo[ _-]?path)\**[ \t]*:\**[ \t]*(.+)$`)

// extractSpecRepoPath returns the repository path a spec declares itself to
// apply to, or "" if the spec has no valid Repository line. Only absolute,
// traversal-free paths are accepted (~ is expanded).
func extractSpecRepoPath(specText string) string {
	m := specRepoLineRe.FindStringSubmatch(specText)
	if len(m) < 2 {
		return ""
	}
	p := strings.Trim(strings.TrimSpace(m[1]), "`*\"'")
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, p[2:])
		}
	}
	if strings.Contains(p, "..") {
		return ""
	}
	p = filepath.Clean(p)
	if !filepath.IsAbs(p) {
		return ""
	}
	return p
}

// ── Project Specs ───────────────────────────────────────────

type projectSpec struct {
	name        string
	description string
	repoPath    string
	specText    string
	filePath    string
}

func listSpecs() []projectSpec {
	var specs []projectSpec
	entries, err := os.ReadDir(specsDir)
	if err != nil {
		return specs
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		fpath := filepath.Join(specsDir, e.Name())
		data, err := os.ReadFile(fpath)
		if err != nil {
			continue
		}
		text := string(data)
		name := strings.TrimSuffix(e.Name(), ".md")
		desc := ""
		repoPath := ""

		if strings.HasPrefix(text, "---") {
			end := strings.Index(text[3:], "---")
			if end > 0 {
				meta := text[3 : 3+end]
				for _, line := range strings.Split(meta, "\n") {
					line = strings.TrimSpace(line)
					if strings.HasPrefix(line, "name:") {
						name = strings.TrimSpace(line[5:])
					} else if strings.HasPrefix(line, "description:") {
						desc = strings.TrimSpace(line[12:])
					} else if strings.HasPrefix(line, "repo_path:") {
						rp := strings.TrimSpace(line[10:])
						if rp != "" {
							// Validate repo_path is under projects dir
							if !filepath.IsAbs(rp) || strings.Contains(rp, "..") {
								rp = filepath.Join(filepath.Dir(specsDir), filepath.Base(rp))
							}
							repoPath = rp
						}
					}
				}
				text = strings.TrimSpace(text[3+end+3:])
			}
		}

		if repoPath == "" {
			repoPath = filepath.Join(baseDir, sanitizeProjectName(name))
		}

		specs = append(specs, projectSpec{
			name: name, description: desc, repoPath: repoPath,
			specText: text, filePath: fpath,
		})
	}
	return specs
}

func saveSpec(name, desc, repoPath, specText string) (string, error) {
	safeName := specNameRe.ReplaceAllString(strings.ToLower(strings.TrimSpace(name)), "_")
	if safeName == "" {
		safeName = "project"
	}
	// Strip any path separators from sanitized name
	safeName = filepath.Base(safeName)

	fpath := filepath.Join(specsDir, safeName+".md")
	counter := 1
	for counter < 1000 { // prevent infinite loop on persistent stat errors
		if _, err := os.Stat(fpath); os.IsNotExist(err) {
			break
		} else if err != nil {
			return "", fmt.Errorf("checking spec file: %w", err)
		}
		fpath = filepath.Join(specsDir, fmt.Sprintf("%s_%d.md", safeName, counter))
		counter++
	}

	if err := writeSpecFile(fpath, name, desc, repoPath, specText); err != nil {
		return fpath, err
	}
	return fpath, nil
}

func writeSpecFile(fpath, name, desc, repoPath, specText string) error {
	content := fmt.Sprintf("---\nname: %s\ndescription: %s\nrepo_path: %s\ncreated_at: %s\n---\n\n%s\n",
		name, desc, repoPath, time.Now().Format(time.RFC3339), specText)
	if err := os.WriteFile(fpath, []byte(content), 0o644); err != nil {
		return fmt.Errorf("writing spec: %w", err)
	}
	return nil
}

func buildMasterSpec(specs []projectSpec) string {
	var sb strings.Builder
	sb.WriteString("# Master Project Specification\n\n")
	for i, spec := range specs {
		fmt.Fprintf(&sb, "## Project %d: %s\n\n", i+1, spec.name)
		fmt.Fprintf(&sb, "**Repo:** %s\n\n", spec.repoPath)
		sb.WriteString(spec.specText)
		sb.WriteString("\n\n---\n\n")
	}
	return sb.String()
}
