package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// truncAt truncates s to at most n bytes without splitting a UTF-8 rune.
func truncAt(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

type workerStatus int

const (
	statusPending workerStatus = iota
	statusRunning
	statusWaiting
	statusCompleted
	statusAuditing
	statusFailed
	statusAuditFailed
)

func (s workerStatus) String() string {
	switch s {
	case statusPending:
		return "pending"
	case statusRunning:
		return "running"
	case statusWaiting:
		return "waiting"
	case statusCompleted:
		return "completed"
	case statusAuditing:
		return "auditing"
	case statusFailed:
		return "failed"
	case statusAuditFailed:
		return "audit_failed"
	}
	return "unknown"
}

type workerState struct {
	mu           sync.Mutex
	name         string
	repoPath     string
	spec         string
	status       workerStatus
	sessionID    string
	errMsg       string
	question     *workerQuestion
	outputLog    []string
	lastActivity string // short summary of what the worker is doing
	isAudit      bool
	parentName   string
	finalText    string // final assistant text from the last run (guarded by mu)
}

type workerQuestion struct {
	workerName string
	text       string
	options    []string
}

type orchestrator struct {
	mu         sync.RWMutex
	workers    map[string]*workerState
	masterSpec string
	cancel     context.CancelFunc
	ctx        context.Context
	statusCh   chan workerStatusMsg
	outputCh   chan workerOutputMsg
	questionCh chan workerQuestionMsg
}

func newOrchestrator() *orchestrator {
	ctx, cancel := context.WithCancel(context.Background())
	return &orchestrator{
		workers:    make(map[string]*workerState),
		ctx:        ctx,
		cancel:     cancel,
		statusCh:   make(chan workerStatusMsg, 100),
		outputCh:   make(chan workerOutputMsg, 1000),
		questionCh: make(chan workerQuestionMsg, 50),
	}
}

func (o *orchestrator) shutdown() {
	o.cancel()
}

func (o *orchestrator) addWorker(name, repoPath, spec string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.workers[name] = &workerState{
		name: name, repoPath: repoPath, spec: spec, status: statusPending,
	}
}

func (o *orchestrator) getWorker(name string) *workerState {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.workers[name]
}

func (o *orchestrator) startAll() {
	o.mu.RLock()
	defer o.mu.RUnlock()
	for _, w := range o.workers {
		w.mu.Lock()
		pending := w.status == statusPending
		if pending {
			// Claim the worker atomically so a concurrent startAll cannot
			// spawn a duplicate runWorker for the same pending worker.
			w.status = statusRunning
		}
		w.mu.Unlock()
		if pending {
			go o.runWorker(w)
		}
	}
}

func (o *orchestrator) answerQuestion(workerName, answer string) {
	w := o.getWorker(workerName)
	if w == nil {
		return
	}
	w.mu.Lock()
	if w.question == nil {
		w.mu.Unlock()
		return
	}
	w.question = nil
	w.mu.Unlock()
	go o.resumeWorker(w, answer)
}

func (o *orchestrator) setStatus(w *workerState, status workerStatus) {
	w.mu.Lock()
	w.status = status
	w.mu.Unlock()
	// Blocking send so terminal statuses (completed/failed) are never dropped,
	// which would stall the build->audit->done pipeline. w.mu is already
	// released above, so this holds no lock. ctx.Done (triggered by o.cancel
	// on the only quit path) guarantees this cannot block forever.
	select {
	case o.statusCh <- workerStatusMsg{name: w.name, status: status}:
	case <-o.ctx.Done():
	}
}

func (o *orchestrator) emitOutput(w *workerState, text string) {
	w.mu.Lock()
	w.outputLog = append(w.outputLog, text)
	// Cap output log to prevent unbounded growth
	if len(w.outputLog) > 5000 {
		w.outputLog = w.outputLog[len(w.outputLog)-5000:]
	}
	// Extract activity summary from meaningful lines
	if activity := extractActivity(text); activity != "" {
		w.lastActivity = activity
	}
	w.mu.Unlock()
	select {
	case o.outputCh <- workerOutputMsg{name: w.name, text: text}:
	default:
	}
}

// extractActivity pulls a short status line from worker output.
// Looks for tool use patterns (file edits, commands) and status lines.
func extractActivity(text string) string {
	text = strings.TrimSpace(text)
	if text == "" || len(text) < 5 {
		return ""
	}
	// Common Claude Code tool patterns
	for _, prefix := range []string{
		"Creating ", "Writing ", "Editing ", "Reading ",
		"Running ", "Installing ", "Building ", "Testing ",
		"Updating ", "Adding ", "Removing ", "Deleting ",
		"Configuring ", "Setting up ", "Initializing ",
		"Fixing ", "Implementing ", "Refactoring ",
	} {
		if strings.HasPrefix(text, prefix) {
			line := strings.SplitN(text, "\n", 2)[0]
			if len(line) > 50 {
				line = truncAt(line, 47) + "..."
			}
			return line
		}
	}
	return ""
}

// getLastActivity returns the worker's last activity string.
func (o *orchestrator) getLastActivity(name string) string {
	w := o.getWorker(name)
	if w == nil {
		return ""
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.lastActivity
}

func (o *orchestrator) getWorkerOutput(name string) []string {
	w := o.getWorker(name)
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]string, len(w.outputLog))
	copy(out, w.outputLog)
	return out
}

func (o *orchestrator) addAuditWorker(buildWorkerName, repoPath string) {
	auditName := buildWorkerName + " (audit)"
	o.mu.Lock()
	defer o.mu.Unlock()
	o.workers[auditName] = &workerState{
		name:       auditName,
		repoPath:   repoPath,
		status:     statusPending,
		isAudit:    true,
		parentName: buildWorkerName,
	}
}

func (o *orchestrator) runAuditWorker(w *workerState) {
	o.setStatus(w, statusRunning)

	prompt := securityAuditPreamble + "\n\nThe repository to audit is at: " + w.repoPath +
		"\nScan all source files. Fix every issue you find."

	o.spawnClaude(w, prompt, false, 0)
}

func (o *orchestrator) startAuditWorker(auditName string) {
	w := o.getWorker(auditName)
	if w == nil {
		return
	}
	go o.runAuditWorker(w)
}

func (o *orchestrator) removeWorker(name string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.workers, name)
}

func (o *orchestrator) statusSummary() string {
	o.mu.RLock()
	defer o.mu.RUnlock()
	if len(o.workers) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("\n\n[Worker Status]\n")
	for _, w := range o.workers {
		w.mu.Lock()
		name := w.name
		status := w.status.String()
		activity := w.lastActivity
		spec := w.spec
		outputLen := len(w.outputLog)
		var recentOutput string
		if len(w.outputLog) > 0 {
			start := len(w.outputLog) - 5
			if start < 0 {
				start = 0
			}
			recentOutput = strings.Join(w.outputLog[start:], "")
		}
		w.mu.Unlock()

		specSummary := spec
		if len(specSummary) > 200 {
			specSummary = truncAt(specSummary, 200) + "..."
		}

		sb.WriteString(fmt.Sprintf("- %s: %s (%d output lines)\n", name, status, outputLen))
		if specSummary != "" {
			sb.WriteString(fmt.Sprintf("  Spec: %s\n", specSummary))
		}
		if activity != "" {
			sb.WriteString(fmt.Sprintf("  Current: %s\n", activity))
		}
		if recentOutput != "" && len(recentOutput) > 0 {
			recent := recentOutput
			if len(recent) > 300 {
				start := len(recent) - 300
				for start < len(recent) && !utf8.RuneStart(recent[start]) {
					start++
				}
				recent = recent[start:]
			}
			sb.WriteString(fmt.Sprintf("  Recent output: %s\n", strings.TrimSpace(recent)))
		}
	}
	return sb.String()
}

func (o *orchestrator) workerNames() []string {
	o.mu.RLock()
	defer o.mu.RUnlock()
	names := make([]string, 0, len(o.workers))
	for n := range o.workers {
		names = append(names, n)
	}
	return names
}

func (o *orchestrator) runWorker(w *workerState) {
	o.setStatus(w, statusRunning)

	prompt := workerPreamble + "\n\n## Project Specification\n\n" + w.spec +
		"\n\nBuild this project now. The repository is at: " + w.repoPath +
		"\nIf the repository is empty, start by creating the project structure. If it already " +
		"contains code, work within the existing codebase — follow its conventions and do not " +
		"scaffold a new project. Implement everything the specification asks for."

	prepareRepo(w.repoPath, w.name)
	o.spawnClaude(w, prompt, false, 0)
}

func (o *orchestrator) resumeWorker(w *workerState, answer string) {
	o.setStatus(w, statusRunning)
	o.spawnClaude(w, answer, true, 0)
}

const maxQuestionDepth = 5

func (o *orchestrator) spawnClaude(w *workerState, prompt string, isContinue bool, questionDepth int) {
	// Use "--" to separate flags from prompt (prevents flag injection)
	args := []string{"-p", "--output-format", "stream-json", "--verbose", "--dangerously-skip-permissions"}
	if m := getClaudeModel(); m != "" {
		args = append(args, "--model", m)
	}
	if t := getThinkingBudget(); t != "" {
		args = append(args, "--effort", t)
	}

	w.mu.Lock()
	sid := w.sessionID
	w.mu.Unlock()

	if isContinue && sid != "" {
		args = append(args, "--resume", sid)
	}
	args = append(args, "--", prompt)

	cmd := exec.CommandContext(o.ctx, claudeBin, args...)
	cmd.Dir = w.repoPath

	var stderrBuf strings.Builder
	cmd.Stderr = &stderrBuf

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		w.mu.Lock()
		w.errMsg = err.Error()
		w.mu.Unlock()
		o.setStatus(w, statusFailed)
		return
	}

	if err := cmd.Start(); err != nil {
		w.mu.Lock()
		w.errMsg = err.Error()
		w.mu.Unlock()
		o.setStatus(w, statusFailed)
		return
	}

	var assistantText strings.Builder
	resultSeen := false
	resultIsError := false
	scanner := bufio.NewScanner(stdout)
	// 10MB cap so a single large stream-json event does not trip
	// bufio.ErrTooLong and silently truncate output / drop a question.
	const maxScanBuf = 10 * 1024 * 1024
	scanner.Buffer(make([]byte, 64*1024), maxScanBuf)

	for scanner.Scan() {
		// Check for cancellation
		select {
		case <-o.ctx.Done():
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			return
		default:
		}

		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		var event map[string]interface{}
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			o.emitOutput(w, line)
			continue
		}

		eventType, _ := event["type"].(string)

		if eventType == "system" {
			if sid, ok := event["session_id"].(string); ok {
				w.mu.Lock()
				w.sessionID = sid
				w.mu.Unlock()
			}
		}

		if eventType == "assistant" {
			// Claude Code nests the assistant message under "message":
			// {"type":"assistant","message":{"content":[{"type":"text",...}]}}
			// Emit text blocks for LIVE DISPLAY ONLY. Do NOT append to
			// assistantText: the final "result" event already carries the
			// full final text that feeds extractQuestion/completion detection,
			// so appending here would double-feed the question extractor.
			if msg, ok := event["message"].(map[string]interface{}); ok {
				switch c := msg["content"].(type) {
				case string:
					o.emitOutput(w, c)
				case []interface{}:
					for _, block := range c {
						if m, ok := block.(map[string]interface{}); ok {
							if m["type"] == "text" {
								if t, ok := m["text"].(string); ok {
									o.emitOutput(w, t)
								}
							}
						}
					}
				}
			}
		}

		if eventType == "content_block_delta" {
			if delta, ok := event["delta"].(map[string]interface{}); ok {
				if delta["type"] == "text_delta" {
					if t, ok := delta["text"].(string); ok {
						assistantText.WriteString(t)
						o.emitOutput(w, t)
					}
				}
			}
		}

		if eventType == "result" {
			resultSeen = true
			if b, ok := event["is_error"].(bool); ok && b {
				resultIsError = true
			}
			if st, ok := event["subtype"].(string); ok && st != "success" {
				resultIsError = true
			}
			if sid, ok := event["session_id"].(string); ok {
				w.mu.Lock()
				w.sessionID = sid
				w.mu.Unlock()
			}
			switch r := event["result"].(type) {
			case string:
				assistantText.WriteString(r)
			case []interface{}:
				for _, block := range r {
					if m, ok := block.(map[string]interface{}); ok {
						if m["type"] == "text" {
							if t, ok := m["text"].(string); ok {
								assistantText.WriteString(t)
							}
						}
					}
				}
			}
		}
	}

	// Check for scanner errors (e.g. bufio.ErrTooLong on an oversized event)
	// before Wait(). A scan error is indistinguishable from clean EOF, so an
	// unchecked failure would silently truncate output and could drop a
	// question or the result event entirely.
	scanErr := scanner.Err()

	waitErr := cmd.Wait()

	fullText := assistantText.String()

	// If scanning failed and we never saw a result event, the run did not
	// complete cleanly: mark it failed with an explanatory message rather
	// than silently treating it as completed. If a result event was already
	// processed, the run legitimately finished and is not turned into a failure.
	if scanErr != nil && !resultSeen {
		detail := fmt.Sprintf("output stream read error: %v", scanErr)
		w.mu.Lock()
		w.errMsg = detail
		w.mu.Unlock()
		o.emitOutput(w, fmt.Sprintf("\n[Error: %s]\n", detail))
		o.setStatus(w, statusFailed)
		return
	}

	if waitErr != nil || resultIsError {
		errDetail := strings.TrimSpace(stderrBuf.String())
		if errDetail == "" {
			if waitErr != nil {
				errDetail = waitErr.Error()
			} else {
				errDetail = "claude reported an error result"
			}
		}
		if trimmed := strings.TrimSpace(fullText); trimmed != "" {
			errDetail = errDetail + ": " + trimmed
		}
		w.mu.Lock()
		w.errMsg = errDetail
		w.mu.Unlock()
		o.emitOutput(w, fmt.Sprintf("\n[Error: %s]\n", errDetail))
		o.setStatus(w, statusFailed)
		return
	}

	if q := extractQuestion(fullText); q != nil {
		wq := &workerQuestion{workerName: w.name, text: q.Text, options: q.Options}
		w.mu.Lock()
		w.question = wq
		w.mu.Unlock()
		o.setStatus(w, statusWaiting)

		// Prevent unbounded manager->answer->spawn recursion
		if questionDepth < maxQuestionDepth {
			managerAnswer := o.askManager(w.name, q.Text)
			if managerAnswer != "" {
				o.emitOutput(w, fmt.Sprintf("\n[Manager answered: %s]\n", managerAnswer))
				w.mu.Lock()
				w.question = nil
				w.mu.Unlock()
				o.setStatus(w, statusRunning)
				o.spawnClaude(w, managerAnswer, true, questionDepth+1)
				return
			}
		}
		// Escalate to user
		select {
		case o.questionCh <- workerQuestionMsg{name: w.name, text: q.Text, options: q.Options}:
		case <-o.ctx.Done():
		}
	} else {
		w.mu.Lock()
		w.finalText = fullText
		w.mu.Unlock()
		o.setStatus(w, statusCompleted)
	}
}

type questionJSON struct {
	Type    string   `json:"type"`
	Text    string   `json:"text"`
	Options []string `json:"options"`
}

func extractQuestion(text string) *questionJSON {
	if !strings.Contains(text, questionMarker) {
		return nil
	}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var q questionJSON
		if err := json.Unmarshal([]byte(line), &q); err == nil {
			if q.Type == "question" && q.Text != "" {
				if len(q.Options) == 0 {
					q.Options = []string{"Yes", "No", "Other (let me explain)"}
				}
				return &q
			}
		}
	}
	return nil
}

func (o *orchestrator) setMasterSpec(s string) {
	o.mu.Lock()
	o.masterSpec = s
	o.mu.Unlock()
}

func (o *orchestrator) askManager(workerName, questionText string) string {
	o.mu.RLock()
	spec := o.masterSpec
	o.mu.RUnlock()
	prompt := managerSystemPrompt + "\n\n## Master Project Specification\n\n" +
		spec + "\n\n## Question from worker '" + workerName + "'\n\n" + questionText

	ctx, cancel := context.WithTimeout(o.ctx, time.Duration(managerTimeout)*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, claudeBin, "-p", "--dangerously-skip-permissions", "--", prompt)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}

	response := strings.TrimSpace(string(out))
	if strings.Contains(strings.ToUpper(response), "ESCALATE") {
		return ""
	}
	return response
}

func prepareRepo(repoPath, name string) string {
	os.MkdirAll(repoPath, 0o755)
	gitDir := filepath.Join(repoPath, ".git")
	if _, err := os.Stat(gitDir); os.IsNotExist(err) {
		cmd := exec.Command("git", "init")
		cmd.Dir = repoPath
		cmd.Run()
	}
	return repoPath
}
