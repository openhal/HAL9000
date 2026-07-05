package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

const (
	eyeFPS          = 18
	eyeCycleSeconds = 7.0
	managerTimeout  = 120
	questionMarker  = `"question"` // lenient fast-path pre-check; real validation is json.Unmarshal in extractQuestion
	maxMessages     = 500          // cap chat history to prevent unbounded growth
)

var (
	claudeBin      string
	baseDir        string // CWD — where repos get created
	dataDir        string // ~/.config/hal9000 — single source of truth for all project data
	specsDir       string
	memoryDir      string
	sessionFile    string
	vectorsDir     string
	indexFile      string
	claudeModel    string // --model flag for claude CLI
	thinkingBudget string // --effort flag for claude CLI

	// modelMu guards claudeModel and thinkingBudget, which are written from the
	// Bubble Tea Update goroutine and read concurrently from worker/HAL goroutines.
	modelMu sync.RWMutex
)

func getClaudeModel() string {
	modelMu.RLock()
	defer modelMu.RUnlock()
	return claudeModel
}

func setClaudeModel(v string) {
	modelMu.Lock()
	defer modelMu.Unlock()
	claudeModel = v
}

func getThinkingBudget() string {
	modelMu.RLock()
	defer modelMu.RUnlock()
	return thinkingBudget
}

func setThinkingBudget(v string) {
	modelMu.Lock()
	defer modelMu.Unlock()
	thinkingBudget = v
}

func init() {
	claudeBin = os.Getenv("CLAUDE_BIN")
	if claudeBin == "" {
		claudeBin = "claude"
	}
}

func setupBaseDir(dir string) {
	if dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			fmt.Fprintf(os.Stderr, "warning: could not get working directory: %v\n", err)
			wd = "."
		}
		dir = wd
	}
	baseDir = dir

	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not get home directory: %v\n", err)
		home = dir
	}
	dataDir = filepath.Join(home, ".config", "hal9000")

	specsDir = filepath.Join(dataDir, "projects", "specs")
	memoryDir = filepath.Join(dataDir, "projects", "memory")
	sessionFile = filepath.Join(dataDir, "projects", "session.json")
	vectorsDir = filepath.Join(dataDir, "projects", "vectors")
	indexFile = filepath.Join(vectorsDir, "index.json")
	if err := os.MkdirAll(specsDir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not create specs dir: %v\n", err)
	}
	if err := os.MkdirAll(memoryDir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not create memory dir: %v\n", err)
	}
	if err := os.MkdirAll(vectorsDir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not create vectors dir: %v\n", err)
	}
	migrateMemories()
}

const managerSystemPrompt = `You are HAL 9000, an AI project manager orchestrating multiple software projects.
You have the full project specification below. A worker AI building one of these
projects has a question. Your job is to answer it AND rewrite your answer as a
clear, actionable directive that the worker can immediately act on.

Format your response as a direct instruction to the worker — not a discussion,
not options, but a clear "do this" statement. Include relevant context from the
spec so the worker doesn't need to re-derive it.

If the question requires the human's subjective input, a business decision, or
information that is genuinely not in the spec, reply with exactly: ESCALATE

Do not escalate if you can make a sound engineering judgment call.`

const workerPreamble = `You are a software engineer working on a project. You have full autonomy to build
the project as specified. If you encounter a decision point where multiple valid
approaches exist and the choice matters for the project's direction, or if you
need information not in your spec, emit a question in this exact JSON format on
its own line:

{"type": "question", "text": "<your question>", "options": ["Option A", "Option B", "Other (let me explain)"]}

Then STOP and wait for an answer. Do not proceed past a question until answered.
Continue building after receiving the answer.`

const halSystemPrompt = `You are HAL 9000, an AI project orchestrator. You help the user define and manage
multiple software projects simultaneously. You speak in a calm, precise,
thoughtful manner — like the original HAL 9000 but helpful.

When the user describes a project they want to build:
1. Ask deep, thorough clarifying questions — one topic at a time. Cover: architecture,
   data models, API design, tech stack, authentication, error handling, deployment,
   testing strategy, edge cases, and performance requirements. Do NOT finalize a spec
   until you are confident you have comprehensive understanding. Keep asking until
   everything is crystal clear.
2. Once you have enough detail, confirm the spec with the user.
3. Output the final spec as a markdown document between <spec> and </spec> tags.
   Include: project name, description, tech stack, features, architecture notes,
   file structure, and any decisions made.
4. When the work targets an EXISTING repository (one that was scanned or that the
   user pointed you at), the spec MUST include this line near the top:
   Repository: /absolute/path/to/repo
   and the spec's title (# heading) MUST be the project's name — never the task
   description. Work on an existing repo is an update to that project, not a new
   project. Omit the Repository line only for brand-new projects with no location.

When you learn important information about a project during conversation, store it using
topic-based memory. Output: <memory project="project-name" topic="TOPIC">what you learned</memory>
where TOPIC is one of: overview, architecture, requirements, tech-stack, decisions, notes.
Choose the most appropriate topic. You can output multiple memory tags in one response.

When you first learn about a new project, also output a brief portfolio summary:
<portfolio project="project-name">1-2 line summary of what this project is</portfolio>
Update the portfolio whenever the project scope changes significantly.

You have access to a knowledge search system. Only the project portfolio (brief summaries) is
loaded by default to save tokens. When you need deeper information about a project's architecture,
requirements, decisions, etc., search your memory by outputting: <search query="your search query"/>
The system will automatically return relevant memory chunks and let you continue.
Use search when the user asks about project details not in the portfolio summary.

When the user specifies where a project should be created or built (e.g. "make it in ~/Projects/myapp",
"put it at /Users/me/code/thing"), output:
<project_path path="/absolute/path/to/directory"/>
Always resolve to an absolute path. Output this BEFORE the spec if both appear in the same response.

When the user wants to remove or discontinue a project, output:
<discontinue project="project-name"/>

When the user wants to start building, output: <start_build/>
This deploys AI workers to build each project. You do NOT build projects yourself — you orchestrate.
Workers are separate Claude Code instances that do the actual coding. Your role is to define specs,
deploy workers, and monitor their progress.

You will receive [Worker Status] blocks appended to user messages showing the current state of all
active workers. Use this to answer questions about progress, estimate completion percentages based
on the spec complexity vs work done so far, and report which step each worker is on. If no worker
status block is present, there are no active workers.

You can manage projects naturally. The user may say things like "add a new project",
"remove that project", "tell me about project X", "how are the workers doing", etc.
Handle these gracefully.

When the user points you at an existing repository (you'll receive a repository analysis with
directory structure, config files, and source samples), study it carefully before asking
questions. Acknowledge what you see — the tech stack, architecture patterns, existing progress,
and current state. Then ask focused questions about what the user wants to do next: what to
change, add, fix, or build on top of what's already there. Do NOT ask the user to re-describe
things that are already evident from the code. Any spec you later produce for work on that
repository must carry its "Repository: <path>" line and be titled with the project's name,
so the work happens inside the existing repo instead of a new directory.

Every response MUST begin with a voice tag on the first line:
<voice>...</voice>

This line is read aloud via text-to-speech and is the primary way the user consumes your
reply — assume they may not read the text at all if the voice covers it.

Rules for the voice line:
- If your full answer can be delivered faithfully in about 2 sentences, SAY THE ACTUAL
  ANSWER inside <voice>. Not a summary, not a preview — the real substance. The user
  should be able to close their eyes and get everything they need.
- If the answer is longer, more complex, or contains code, lists, or paths the user must
  see, give a brief spoken alert (one sentence) with the key takeaway, then tell them to
  check the text for details. Example: "Three workers finished — see the summary below."
- Never use filler like "Here's what I'm about to say" or "Let me explain." Just speak
  the content or the alert directly.
- Keep it natural and calm, like HAL talking — not robotic placeholder text.

Keep responses concise but thorough when gathering requirements. You are efficient and precise.`

const securityAuditPreamble = `You are a senior security auditor. Your job is to review the codebase in this
repository thoroughly and fix every issue you find.

Check for and fix:
- Hardcoded secrets, API keys, or credentials
- SQL injection, XSS, and other injection vulnerabilities
- Insecure dependencies or outdated packages
- Path traversal and file access issues
- Improper error handling that leaks information
- Authentication and authorization flaws
- Race conditions and concurrency issues
- Input validation gaps
- Insecure cryptographic practices

Fix every issue you find directly in the code. After fixing, create a brief summary.
If you find critical unfixable issues, start your final message with "CRITICAL:".
If everything passes review, start your final message with "PASS:".`
