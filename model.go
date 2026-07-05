package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
)

// ── Message types ───────────────────────────────────────────

type tickMsg time.Time

type workerStatusMsg struct {
	name   string
	status workerStatus
}

type workerOutputMsg struct {
	name string
	text string
}

type workerQuestionMsg struct {
	name    string
	text    string
	options []string
}

type halResponseMsg struct {
	text       string
	specTexts  []string
	startBuild bool
	err        error
	conv       *halConversation // conversation the response belongs to (stale check)
}

// voiceSwitchedMsg reports the result of an asynchronous voice switch performed
// off the Update goroutine (so network downloads never freeze the TUI).
type voiceSwitchedMsg struct {
	result string
}

// voiceInitDoneMsg reports the final status of the background voice init.
type voiceInitDoneMsg struct {
	status voiceStatus
}

// ── Chat message ────────────────────────────────────────────

type chatMessage struct {
	role    string // "hal", "user", "system", "question" ("worker" appears only in sessions saved by older versions)
	name    string
	text    string
	options []string
}

// ── Model ───────────────────────────────────────────────────

// pasteEntry holds a collapsed paste: the "[pasted N lines]" summary shown in
// the input and the full content it stands for.
type pasteEntry struct {
	summary, content string
}

type model struct {
	width, height int
	startTime     time.Time
	input         textarea.Model

	messages    []chatMessage
	halThinking bool // track thinking state instead of string matching

	workerStatuses   map[string]workerStatus
	conversation     *halConversation
	orch             *orchestrator
	voice            *halVoice
	projectSpecs     []projectSpec
	buildStarted     bool
	currentQuestion  *workerQuestionMsg
	pendingQuestions []workerQuestionMsg
	lastHALSpoke     time.Time // when HAL last produced a message (for eye gaze)
	inspecting       string    // worker name being inspected ("" = normal chat)
	chatScroll       int       // lines scrolled up from bottom (0 = pinned to bottom)
	chatScrollMax    *int      // last max scroll computed during render (shared pointer so View, a value receiver, can update it)
	thinkingFrame    int       // animation frame counter for thinking shimmer
	pendingConfirm   string    // pending confirmation action (e.g. "forget-all", "forget:projectname")
	quitPending      time.Time // when first Ctrl+C was pressed (zero = not pending)
	escPending       time.Time // when first Esc was pressed for input clear

	// Paste collapse
	pastes []pasteEntry // collapsed pastes in input order (expanded on send)

	lastSentText string // last sent message text (for restore on interrupt)
	lastScanPath string // repo path from most recent /scan, consumed by handleNewSpec

	// Interactive picker
	pickerActive  bool
	pickerTitle   string
	pickerOptions []string
	pickerCursor  int
	pickerAction  string // what command triggered the picker

	// Model picker: two-section (model + effort)
	modelPickerSection  int // 0 = model, 1 = effort
	effortCursor        int // index into effortLevels
	modelPickerSelected int // -1 = not yet selected, >= 0 = locked model index
	effortSelected      int // -1 = not yet selected, >= 0 = locked effort index

	showWorkerPanel bool // left-side worker panel visibility

	// Projects whose build+audit both completed. Persists across sessions
	// so we don't re-dispatch them on the next Ctrl+B / <start_build/>.
	builtSpecs map[string]bool
}

func newModel() model {
	ti := textarea.New()
	ti.Placeholder = "Talk to HAL... (Enter send, Shift+Enter newline, Ctrl+B build)"
	ti.Focus()
	ti.CharLimit = 2000
	ti.ShowLineNumbers = false
	ti.SetHeight(3)
	ti.KeyMap.InsertNewline.SetKeys("shift+enter", "ctrl+j")

	m := model{
		startTime:       time.Now(),
		input:           ti,
		workerStatuses:  make(map[string]workerStatus),
		conversation:    &halConversation{},
		orch:            newOrchestrator(),
		voice:           newHALVoice(),
		projectSpecs:    listSpecs(),
		showWorkerPanel: true,
		builtSpecs:      make(map[string]bool),
		chatScrollMax:   new(int),
	}

	// Restore session if available
	if sd, corrupt := loadSession(); sd != nil {
		m.conversation.setSessionID(sd.HALSessionID)
		m.buildStarted = sd.BuildStarted
		if sd.ShowWorkerPanel != nil {
			m.showWorkerPanel = *sd.ShowWorkerPanel
		}
		for _, name := range sd.BuiltSpecs {
			m.builtSpecs[name] = true
		}

		// Do not restore workers — their subprocesses died with the
		// previous app session. Restoring them would leave stale "running"
		// entries in the panel and block new builds via handleStartBuild's
		// "already has a worker" check.
		_ = sd.Workers

		// Restore chat messages
		if len(sd.Messages) > 0 {
			for _, msg := range sd.Messages {
				m.messages = append(m.messages, chatMessage{
					role:    msg.Role,
					name:    msg.Name,
					text:    msg.Text,
					options: msg.Options,
				})
			}
		}
		m.lastHALSpoke = time.Now()
		m.voice.sayShort(timeGreeting())
	} else {
		greeting := timeGreeting()
		m.messages = append(m.messages, chatMessage{
			role: "hal",
			text: greeting,
		})
		m.lastHALSpoke = time.Now()
		m.voice.sayShort(greeting)

		if corrupt {
			m.messages = append(m.messages, chatMessage{
				role: "system",
				text: "Previous session file was corrupt and could not be restored; it was saved as session.json.corrupt.",
			})
		}

		if len(m.projectSpecs) > 0 {
			m.messages = append(m.messages, chatMessage{
				role: "system",
				text: fmt.Sprintf("Found %d existing project spec(s).", len(m.projectSpecs)),
			})
		}
	}

	return m
}

func (m model) Init() tea.Cmd {
	return tea.Batch(
		tickCmd(),
		textarea.Blink,
		waitForStatus(m.orch.statusCh),
		waitForOutput(m.orch.outputCh),
		waitForQuestion(m.orch.questionCh),
		waitForVoiceInit(m.voice),
	)
}

func waitForVoiceInit(v *halVoice) tea.Cmd {
	return func() tea.Msg { return voiceInitDoneMsg{status: <-v.initDone} }
}

func tickCmd() tea.Cmd {
	return tea.Tick(time.Second/eyeFPS, func(t time.Time) tea.Msg {
		return tickMsg(t)
	})
}

func waitForStatus(ch <-chan workerStatusMsg) tea.Cmd {
	return func() tea.Msg { return <-ch }
}

func waitForOutput(ch <-chan workerOutputMsg) tea.Cmd {
	return func() tea.Msg { return <-ch }
}

func waitForQuestion(ch <-chan workerQuestionMsg) tea.Cmd {
	return func() tea.Msg { return <-ch }
}

// addMsg appends a message and caps the history to maxMessages.
func (m *model) addMsg(role, name, text string, options []string) {
	m.messages = append(m.messages, chatMessage{role: role, name: name, text: text, options: options})
	if len(m.messages) > maxMessages {
		m.messages = m.messages[len(m.messages)-maxMessages:]
	}
	// Auto-scroll to bottom if user is near the bottom
	if m.chatScroll <= 3 {
		m.chatScroll = 0
	}
}

// upsertProgress maintains one live progress line per worker in the chat.
// When the activity changes, the line moves to the bottom of the chat so the
// latest status is where the user is looking; otherwise it stays put.
func (m *model) upsertProgress(name, activity string) {
	for i := len(m.messages) - 1; i >= 0; i-- {
		if m.messages[i].role == "progress" && m.messages[i].name == name {
			if m.messages[i].text == activity {
				return
			}
			m.messages = append(m.messages[:i], m.messages[i+1:]...)
			break
		}
	}
	m.addMsg("progress", name, activity, nil)
}

// clearProgress removes a worker's live progress line (worker finished,
// failed, or was discontinued).
func (m *model) clearProgress(name string) {
	kept := m.messages[:0]
	for _, msg := range m.messages {
		if msg.role == "progress" && msg.name == name {
			continue
		}
		kept = append(kept, msg)
	}
	m.messages = kept
}

// ── Update ──────────────────────────────────────────────────

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd

	switch msg := msg.(type) {

	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.input.SetWidth(max(20, msg.Width-28))

	case tea.MouseWheelMsg:
		if msg.Button == tea.MouseWheelUp {
			m.chatScroll = min(m.chatScroll+3, *m.chatScrollMax)
		} else if msg.Button == tea.MouseWheelDown {
			m.chatScroll = max(0, m.chatScroll-3)
		}
		return m, tea.Batch(cmds...)

	case tickMsg:
		if m.halThinking {
			m.thinkingFrame++
		}
		cmds = append(cmds, tickCmd())

	case tea.PasteMsg:
		pasted := msg.Content
		lines := strings.Count(pasted, "\n") + 1
		if lines > 4 {
			existing := m.input.Value()
			summary := fmt.Sprintf("[pasted %d lines]", lines)
			m.pastes = append(m.pastes, pasteEntry{summary: summary, content: pasted})
			m.input.SetValue(existing + summary)
			m.input.CursorEnd()
			return m, tea.Batch(cmds...)
		}
		// Small pastes fall through to textarea Update below

	case tea.KeyPressMsg:
		// Reset placeholder on any keypress (after quit/esc warnings)
		defaultPlaceholder := "Talk to HAL... (Enter send, Shift+Enter newline, Ctrl+B build)"
		if m.input.Placeholder != defaultPlaceholder {
			if msg.String() != "ctrl+c" && msg.String() != "ctrl+q" && msg.String() != "esc" {
				m.input.Placeholder = defaultPlaceholder
			}
		}

		// Handle picker mode first
		if m.pickerActive {
			if m.pickerAction == "model" {
				// Two-section model picker: Enter locks selection, Esc confirms & exits
				totalModels := len(claudeModelList)
				totalEfforts := len(effortLevels)
				switch msg.String() {
				case "up", "k":
					if m.modelPickerSection == 1 {
						if m.effortCursor > 0 {
							m.effortCursor--
						} else {
							m.modelPickerSection = 0
							m.pickerCursor = totalModels - 1
						}
					} else if m.pickerCursor > 0 {
						m.pickerCursor--
					}
				case "down", "j":
					if m.modelPickerSection == 0 {
						if m.pickerCursor < totalModels-1 {
							m.pickerCursor++
						} else {
							m.modelPickerSection = 1
							m.effortCursor = 0
						}
					} else if m.effortCursor < totalEfforts-1 {
						m.effortCursor++
					}
				case "enter":
					// Lock in current section's choice
					if m.modelPickerSection == 0 {
						m.modelPickerSelected = m.pickerCursor
						// Auto-advance to effort section
						m.modelPickerSection = 1
					} else {
						m.effortSelected = m.effortCursor
						// Both selected — confirm and exit
						m.pickerActive = false
						m = handleModelPickerConfirm(m)
						saveSession(&m)
					}
				case "esc":
					// If anything was selected, apply it and exit
					m.pickerActive = false
					if m.modelPickerSelected >= 0 || m.effortSelected >= 0 {
						m = handleModelPickerConfirm(m)
						saveSession(&m)
					} else {
						m.addMsg("system", "", "Cancelled.", nil)
					}
				}
			} else {
				// Standard picker
				switch msg.String() {
				case "up", "k":
					if m.pickerCursor > 0 {
						m.pickerCursor--
					}
				case "down", "j":
					if m.pickerCursor < len(m.pickerOptions)-1 {
						m.pickerCursor++
					}
				case "enter":
					selected := m.pickerOptions[m.pickerCursor]
					action := m.pickerAction
					m.pickerActive = false
					var selCmd tea.Cmd
					m, selCmd = handlePickerSelect(m, action, selected)
					if selCmd != nil {
						cmds = append(cmds, selCmd)
					}
					saveSession(&m)
				case "esc":
					m.pickerActive = false
					m.addMsg("system", "", "Cancelled.", nil)
				}
			}
			return m, tea.Batch(cmds...)
		}

		switch msg.String() {
		case "ctrl+c", "ctrl+q":
			if m.halThinking {
				m.conversation.interrupt()
				m.halThinking = false
				// Restore the sent message back to input
				if m.lastSentText != "" {
					m.input.SetValue(m.lastSentText)
					m.lastSentText = ""
					// Remove the user message that was just sent
					for i := len(m.messages) - 1; i >= 0; i-- {
						if m.messages[i].role == "user" {
							m.messages = append(m.messages[:i], m.messages[i+1:]...)
							break
						}
					}
				}
				m.addMsg("system", "", "Interrupted — message restored to input.", nil)
				return m, tea.Batch(cmds...)
			}
			if !m.quitPending.IsZero() && time.Since(m.quitPending) < 2*time.Second {
				m.orch.shutdown()
				saveSession(&m)
				return m, tea.Quit
			}
			m.quitPending = time.Now()
			m.input.Placeholder = "Press Ctrl+C again to quit"
			return m, tea.Batch(cmds...)
		case "ctrl+b":
			var cmd tea.Cmd
			m, cmd = handleStartBuild(m)
			if cmd != nil {
				cmds = append(cmds, cmd)
			}
		case "ctrl+y":
			if text := lastHALMessage(m.messages); text != "" {
				copyToClipboard(text)
				m.addMsg("system", "", "Copied last HAL response to clipboard.", nil)
			}
		case "ctrl+w":
			// Cycle inspection through worker names, then back to off.
			names := m.orch.workerNames()
			if len(names) == 0 {
				m.addMsg("system", "", "No workers to inspect.", nil)
				return m, tea.Batch(cmds...)
			}
			sort.Strings(names)
			if m.inspecting == "" {
				m.inspecting = names[0]
			} else {
				idx := -1
				for i, n := range names {
					if n == m.inspecting {
						idx = i
						break
					}
				}
				if idx < 0 || idx == len(names)-1 {
					// Current worker gone, or last in cycle → turn off.
					m.inspecting = ""
				} else {
					m.inspecting = names[idx+1]
				}
			}
			m.chatScroll = 0
			return m, tea.Batch(cmds...)
		case "pgup", "shift+up":
			m.chatScroll = min(m.chatScroll+10, *m.chatScrollMax)
		case "pgdown", "shift+down":
			m.chatScroll = max(0, m.chatScroll-10)
		case "up":
			m.input.MoveToBegin()
			return m, tea.Batch(cmds...)
		case "down":
			m.input.MoveToEnd()
			return m, tea.Batch(cmds...)
		case "home":
			m.chatScroll = *m.chatScrollMax
		case "end":
			m.chatScroll = 0
		case "esc":
			if m.halThinking {
				m.conversation.interrupt()
				m.halThinking = false
				if m.lastSentText != "" {
					m.input.SetValue(m.lastSentText)
					m.lastSentText = ""
					for i := len(m.messages) - 1; i >= 0; i-- {
						if m.messages[i].role == "user" {
							m.messages = append(m.messages[:i], m.messages[i+1:]...)
							break
						}
					}
				}
				m.addMsg("system", "", "Interrupted — message restored to input.", nil)
				return m, tea.Batch(cmds...)
			}
			if m.inspecting != "" {
				m.inspecting = ""
				m.addMsg("system", "", "Exited inspection mode.", nil)
			} else if m.input.Value() != "" {
				if !m.escPending.IsZero() && time.Since(m.escPending) < 2*time.Second {
					m.input.SetValue("")
					m.pastes = nil
					m.escPending = time.Time{}
				} else {
					m.escPending = time.Now()
					m.input.Placeholder = "Press Esc again to clear input"
				}
			}
		case "enter":
			text := strings.TrimSpace(m.input.Value())
			// Expand collapsed pastes back to full content, in paste order
			for _, p := range m.pastes {
				text = strings.Replace(text, p.summary, p.content, 1)
			}
			m.pastes = nil
			if text != "" {
				m.lastSentText = text
				m.input.SetValue("")
				m.addMsg("user", "", text, nil)

				// Handle pending confirmation
				if m.pendingConfirm != "" {
					action := m.pendingConfirm
					m.pendingConfirm = ""
					lower := strings.ToLower(text)
					if lower == "yes" || lower == "y" {
						if action == "forget-all" {
							deleteAllMemory()
							go rebuildIndex()
							for _, name := range m.orch.workerNames() {
								m.orch.removeWorker(name)
							}
							m.workerStatuses = make(map[string]workerStatus)
							m.builtSpecs = make(map[string]bool)
							// Also wipe stored specs — otherwise old specs on
							// disk get re-dispatched on the next build.
							for _, spec := range m.projectSpecs {
								if spec.filePath != "" {
									os.Remove(spec.filePath)
								}
							}
							m.projectSpecs = nil
							m.buildStarted = false
							// Reset HAL's Claude session — otherwise prior turns
							// (with Worker Status blocks) keep HAL "remembering"
							// projects even after memory is wiped.
							m.conversation.interrupt()
							m.conversation = &halConversation{}
							m.halThinking = false
							m.addMsg("system", "", "All memory, specs, and worker state wiped.", nil)
						} else if strings.HasPrefix(action, "forget:") {
							proj := action[7:]
							deleteMemory(proj)
							go rebuildIndex()
							m.orch.removeWorker(proj)
							m.orch.removeWorker(proj + " (audit)")
							delete(m.workerStatuses, proj)
							delete(m.workerStatuses, proj+" (audit)")
							delete(m.builtSpecs, proj)
							m.addMsg("system", "", fmt.Sprintf("Memory for '%s' deleted.", proj), nil)
						}
					} else {
						m.addMsg("system", "", "Cancelled.", nil)
					}
					saveSession(&m)
					return m, tea.Batch(cmds...)
				}

				// Handle slash commands
				if cmd := parseCommand(text); cmd != nil {
					switch cmd.name {
					case "discontinue":
						if cmd.arg != "" {
							m = handleDiscontinue(m, cmd.arg)
						} else {
							names := projectNames(m.projectSpecs)
							if len(names) == 0 {
								m.addMsg("system", "", "No projects to discontinue.", nil)
							} else {
								m.pickerActive = true
								m.pickerTitle = "Select project to discontinue:"
								m.pickerOptions = names
								m.pickerCursor = 0
								m.pickerAction = "discontinue"
							}
						}
						return m, tea.Batch(cmds...)
					case "inspect":
						names := m.orch.workerNames()
						if len(names) == 0 {
							m.addMsg("system", "", "No workers to inspect.", nil)
							return m, tea.Batch(cmds...)
						}
						if cmd.arg == "" {
							// No name given — inspect the first/only worker.
							m.inspecting = names[0]
							m.chatScroll = 0
							m.addMsg("system", "", fmt.Sprintf("Inspecting worker '%s'. Ctrl+W to cycle, Esc to exit.", m.inspecting), nil)
							return m, tea.Batch(cmds...)
						}
						target := ""
						for _, n := range names {
							if strings.EqualFold(n, cmd.arg) {
								target = n
								break
							}
						}
						if target == "" {
							m.addMsg("system", "", fmt.Sprintf("Worker '%s' not found. Available: %s", cmd.arg, strings.Join(names, ", ")), nil)
						} else {
							m.inspecting = target
							m.chatScroll = 0
							m.addMsg("system", "", fmt.Sprintf("Inspecting worker '%s'. Ctrl+W to cycle, Esc to exit.", target), nil)
						}
						return m, tea.Batch(cmds...)
					case "scan":
						if cmd.arg != "" {
							scanPath := resolvePath(cmd.arg)
							m.lastScanPath = scanPath
							m.halThinking = true
							m.thinkingFrame = 0
							m.addMsg("system", "", fmt.Sprintf("Analyzing repository: %s ...", scanPath), nil)
							prompt := fmt.Sprintf("Analyze the repository at %s thoroughly. Read the key files, understand the architecture, tech stack, data flow, and how everything connects. Explore until you fully understand the codebase, then give me a comprehensive overview. Store what you learn in memory. Important: any spec you later produce for work on this repository must include the line \"Repository: %s\" and be titled with the project's name, so workers operate on the existing repo.", scanPath, scanPath)
							cmds = append(cmds, sendToHAL(m.conversation, prompt))
						} else {
							m.addMsg("system", "", "Usage: /scan <path-to-repo>", nil)
						}
						return m, tea.Batch(cmds...)
					case "search":
						if cmd.arg != "" {
							results := runRAGSearch(cmd.arg)
							if results == "" || strings.Contains(results, "No relevant") {
								m.addMsg("system", "", fmt.Sprintf("No results found for: %s", cmd.arg), nil)
							} else {
								m.addMsg("system", "", fmt.Sprintf("Search results for \"%s\":\n%s", cmd.arg, results), nil)
							}
						} else {
							m.addMsg("system", "", "Usage: /search <query>", nil)
						}
						return m, tea.Batch(cmds...)
					case "memory":
						if cmd.arg != "" {
							topics := listProjectTopics(cmd.arg)
							if len(topics) == 0 {
								m.addMsg("system", "", fmt.Sprintf("No memory found for project: %s", cmd.arg), nil)
							} else {
								m.addMsg("system", "", fmt.Sprintf("Memory topics for %s: %s", cmd.arg, strings.Join(topics, ", ")), nil)
							}
						} else {
							names := listMemoryProjects()
							if len(names) == 0 {
								m.addMsg("system", "", "No project memory stored.", nil)
							} else {
								m.pickerActive = true
								m.pickerTitle = "Select project to view memory:"
								m.pickerOptions = names
								m.pickerCursor = 0
								m.pickerAction = "memory"
							}
						}
						return m, tea.Batch(cmds...)
					case "clear":
						m.messages = nil
						m.chatScroll = 0
						m.addMsg("system", "", "Chat history cleared.", nil)
						return m, tea.Batch(cmds...)
					case "new":
						m.conversation.interrupt()
						m.conversation = &halConversation{}
						m.messages = nil
						m.chatScroll = 0
						m.halThinking = false
						m.currentQuestion = nil
						m.pendingQuestions = nil
						m.lastScanPath = ""
						saveSession(&m)
						greeting := timeGreeting()
						m.addMsg("hal", "", greeting+" Fresh session started. Your projects and workers are still here.", nil)
						return m, tea.Batch(cmds...)
					case "model":
						if cmd.arg != "" {
							if resolved, ok := resolveModelArg(cmd.arg); ok {
								setClaudeModel(resolved)
								m.addMsg("system", "", fmt.Sprintf("Model set to: %s", resolved), nil)
							} else {
								m.addMsg("system", "", fmt.Sprintf("Unknown model '%s'. Known: %s", cmd.arg, knownModelNames()), nil)
							}
						} else {
							// Find current model cursor
							cur := 0
							curModel := getClaudeModel()
							for i, entry := range claudeModelList {
								if entry.id == curModel {
									cur = i
									break
								}
							}
							// Find current effort cursor
							eCur := 1 // default to "medium"
							curEffort := getThinkingBudget()
							for i, e := range effortLevels {
								if e == curEffort {
									eCur = i
									break
								}
							}
							m.pickerActive = true
							m.pickerAction = "model"
							m.pickerCursor = cur
							m.effortCursor = eCur
							m.modelPickerSection = 0
							m.modelPickerSelected = -1
							m.effortSelected = -1
						}
						return m, tea.Batch(cmds...)
					case "voice":
						cur := m.voice.getCurrentVoice()
						names := make([]string, len(voiceModels))
						for i, vm := range voiceModels {
							mark := "  "
							if i == cur {
								mark = "✓ "
							}
							names[i] = mark + vm.display
						}
						m.pickerActive = true
						m.pickerTitle = "Select voice:"
						m.pickerOptions = names
						m.pickerCursor = cur
						m.pickerAction = "voice"
						return m, tea.Batch(cmds...)
					case "panel":
						switch strings.ToLower(cmd.arg) {
						case "on", "show":
							m.showWorkerPanel = true
						case "off", "hide":
							m.showWorkerPanel = false
						default:
							m.showWorkerPanel = !m.showWorkerPanel
						}
						state := "hidden"
						if m.showWorkerPanel {
							state = "visible"
						}
						m.addMsg("system", "", fmt.Sprintf("Worker panel %s.", state), nil)
						return m, tea.Batch(cmds...)
					case "questions":
						total := len(m.pendingQuestions)
						if m.currentQuestion != nil {
							total++
						}
						if total == 0 {
							m.addMsg("system", "", "No pending questions.", nil)
						} else {
							// Show current question first
							if m.currentQuestion != nil {
								m.addMsg("question", m.currentQuestion.name, m.currentQuestion.text, m.currentQuestion.options)
							}
							// Show queued questions
							for i, q := range m.pendingQuestions {
								m.addMsg("system", "", fmt.Sprintf("Queued #%d from %s: %s", i+1, q.name, q.text), nil)
							}
							m.addMsg("system", "", fmt.Sprintf("%d question(s) pending. Answer the current one to advance the queue.", total), nil)
						}
						return m, tea.Batch(cmds...)
					case "commands":
						helpText := `Projects
  /scan <path>        Analyze a repo (uses Claude Code)
  /discontinue        Remove a project

Workers
  /questions          View & answer pending questions
  /panel [on|off]     Toggle worker panel (left side)
  /inspect <name>     View a worker's output

Memory
  /memory             Browse stored memory
  /search <query>     Search memory (RAG)
  /forget <project>   Delete project memory
  /forget all         Delete ALL memory

Settings
  /model              Change model & thinking effort
  /voice              Change voice
  /new                Start a fresh session
  /clear              Clear chat history
  /commands           Show this help

Keys
  Ctrl+B  Start build
  Ctrl+Y  Copy last HAL response
  Ctrl+W  Cycle worker inspection
  Ctrl+Q  Quit`
						m.addMsg("system", "", helpText, nil)
						return m, tea.Batch(cmds...)
					case "forget":
						if cmd.arg != "" {
							if strings.ToLower(cmd.arg) == "all" {
								m.pendingConfirm = "forget-all"
								m.addMsg("system", "", "This will delete ALL project memory and the RAG index. Type 'yes' to confirm.", nil)
							} else {
								topics := listProjectTopics(cmd.arg)
								if len(topics) == 0 {
									m.addMsg("system", "", fmt.Sprintf("No memory found for project: %s", cmd.arg), nil)
								} else {
									m.pendingConfirm = "forget:" + cmd.arg
									m.addMsg("system", "", fmt.Sprintf("Delete all memory for '%s' (%s)? Type 'yes' to confirm.", cmd.arg, strings.Join(topics, ", ")), nil)
								}
							}
						} else {
							names := listMemoryProjects()
							if len(names) == 0 {
								m.addMsg("system", "", "No project memory stored.", nil)
							} else {
								opts := append(names, "── all ──")
								m.pickerActive = true
								m.pickerTitle = "Select project to forget:"
								m.pickerOptions = opts
								m.pickerCursor = 0
								m.pickerAction = "forget"
							}
						}
						return m, tea.Batch(cmds...)
					}
				}

				if m.currentQuestion != nil {
					var cmd tea.Cmd
					m, cmd = handleQuestionAnswer(m, text)
					if cmd != nil {
						cmds = append(cmds, cmd)
					}
				} else {
					m.halThinking = true
					m.thinkingFrame = 0
					msg := text + m.orch.statusSummary()
					cmds = append(cmds, sendToHAL(m.conversation, msg))
				}
			}
			saveSession(&m)
			return m, tea.Batch(cmds...)
		}

	case halResponseMsg:
		if msg.conv != nil && msg.conv != m.conversation {
			// Response from a conversation that has since been replaced
			// (e.g. /new) — drop it without touching current state.
			return m, tea.Batch(cmds...)
		}
		m.halThinking = false
		m.lastSentText = "" // response received, no need to restore
		if msg.err != nil {
			if errors.Is(msg.err, errInterrupted) {
				// Already handled by the interrupt key handler
				return m, tea.Batch(cmds...)
			}
			m.addMsg("system", "", "Error: "+msg.err.Error(), nil)
		} else {
			// Extract voice line before cleaning
			voiceLine := extractVoice(msg.text)
			displayText := cleanDisplayText(msg.text)
			m.addMsg("hal", "", displayText, nil)
			m.lastHALSpoke = time.Now()
			if voiceLine != "" {
				m.voice.sayAsync(voiceLine)
			} else {
				// No <voice> tag — the first sentence IS the answer, so speak
				// it in full rather than routing through sayShort's cap.
				m.voice.sayAsync(firstSentence(displayText))
			}

			mems := extractAllMemories(msg.text)
			ports := extractAllPortfolios(msg.text)

			// Process memory tags (topic-based)
			for _, mem := range mems {
				if err := saveMemory(mem.project, mem.topic, mem.content); err == nil {
					m.addMsg("system", "", fmt.Sprintf("Saved %s/%s to memory.", mem.project, mem.topic), nil)
				}
			}

			// Process portfolio tags
			for _, port := range ports {
				if err := savePortfolio(port.project, port.summary); err == nil {
					m.addMsg("system", "", fmt.Sprintf("Updated portfolio: %s", port.project), nil)
				}
			}

			// Rebuild vector index async after any saves
			if len(mems) > 0 || len(ports) > 0 {
				go rebuildIndex()
			}

			// Process discontinue tags
			if projName := extractDiscontinue(msg.text); projName != "" {
				m = handleDiscontinue(m, projName)
			}

			// Process project path tags
			if pp := extractProjectPath(msg.text); pp != "" {
				m.lastScanPath = pp
				m.addMsg("system", "", fmt.Sprintf("Project path set to: %s", pp), nil)
			}

			for _, spec := range msg.specTexts {
				m = handleNewSpec(m, spec)
			}
			if msg.startBuild {
				var cmd tea.Cmd
				m, cmd = handleStartBuild(m)
				if cmd != nil {
					cmds = append(cmds, cmd)
				}
			}
			saveSession(&m)
		}

	case voiceSwitchedMsg:
		m.addMsg("system", "", msg.result, nil)
		m.voice.sayShort("Voice activated.")
		saveSession(&m)

	case voiceInitDoneMsg:
		// Voice status (ephemeral — not saved to session)
		switch msg.status {
		case voiceReady:
			m.addMsg("ephemeral", "", "Voice model loaded (Piper TTS).", nil)
		case voiceFallback:
			m.addMsg("ephemeral", "", "Voice model failed — falling back to macOS say.", nil)
		}

	case workerStatusMsg:
		m.workerStatuses[msg.name] = msg.status
		switch msg.status {
		case statusCompleted, statusFailed, statusAuditFailed:
			m.clearProgress(msg.name)
		}
		switch msg.status {
		case statusCompleted:
			w := m.orch.getWorker(msg.name)
			if w != nil && w.isAudit {
				// Audit worker completed — check its verdict before marking
				// the parent as done. An explicit CRITICAL: prefix means the
				// auditor found unfixable issues.
				parentName := w.parentName
				w.mu.Lock()
				finalText := w.finalText
				w.mu.Unlock()
				if strings.HasPrefix(strings.TrimSpace(finalText), "CRITICAL:") {
					m.addMsg("system", "", fmt.Sprintf("Security audit for '%s' found CRITICAL issues:\n%s", parentName, strings.TrimSpace(finalText)), nil)
					m.voice.sayShort(parentName + " audit found critical issues.")
					// Keep both workers around (like the statusFailed audit
					// branch) so the audit outputLog stays inspectable.
					m.workerStatuses[parentName] = statusAuditFailed
				} else {
					m.addMsg("system", "", fmt.Sprintf("Security audit for '%s' passed.", parentName), nil)
					m.voice.sayShort(parentName + " audit complete.")

					// Record completion so Ctrl+B / <start_build/> doesn't
					// re-dispatch this project. Persisted via session.
					if m.builtSpecs == nil {
						m.builtSpecs = make(map[string]bool)
					}
					m.builtSpecs[parentName] = true

					// Record completion in project memory so HAL can recall it
					// without us keeping the worker around.
					completion := fmt.Sprintf("Build completed on %s. Security audit passed.", time.Now().Format("2006-01-02 15:04"))
					if err := saveMemory(parentName, "notes", completion); err == nil {
						go rebuildIndex()
					}

					// Auto-remove completed worker + audit from orchestrator state
					// so they don't clutter HAL's context via statusSummary.
					m.orch.removeWorker(parentName)
					m.orch.removeWorker(msg.name)
					delete(m.workerStatuses, parentName)
					delete(m.workerStatuses, msg.name)
				}
			} else if w != nil && !w.isAudit {
				// Build worker completed — spawn security audit
				m.addMsg("system", "", fmt.Sprintf("Worker '%s' completed. Starting security audit...", msg.name), nil)
				m.workerStatuses[msg.name] = statusAuditing
				m.voice.sayShort(msg.name + " complete. Auditing.")
				auditName := msg.name + " (audit)"
				m.orch.addAuditWorker(msg.name, w.repoPath)
				m.workerStatuses[auditName] = statusPending
				orch := m.orch
				cmds = append(cmds, func() tea.Msg {
					orch.startAuditWorker(auditName)
					return nil
				})
			}
		case statusFailed:
			w := m.orch.getWorker(msg.name)
			if w != nil && w.isAudit {
				// Audit worker failed
				m.addMsg("system", "", fmt.Sprintf("Security audit FAILED for '%s'.", w.parentName), nil)
				m.workerStatuses[w.parentName] = statusAuditFailed
			} else {
				errStr := "unknown"
				if w != nil {
					w.mu.Lock()
					errStr = w.errMsg
					w.mu.Unlock()
				}
				m.addMsg("system", "", fmt.Sprintf("Worker '%s' FAILED: %s", msg.name, errStr), nil)
			}
		case statusWaiting:
			m.addMsg("system", "", fmt.Sprintf("Worker '%s' has a question...", msg.name), nil)
		}
		saveSession(&m)
		cmds = append(cmds, waitForStatus(m.orch.statusCh))

	case workerOutputMsg:
		// Full output is stored in the worker's outputLog (viewable via
		// /inspect); the chat gets a single live-updating activity line per
		// worker instead of every streaming fragment.
		if activity := m.orch.getLastActivity(msg.name); activity != "" {
			m.upsertProgress(msg.name, activity)
		}
		cmds = append(cmds, waitForOutput(m.orch.outputCh))

	case workerQuestionMsg:
		m.pendingQuestions = append(m.pendingQuestions, msg)
		if m.currentQuestion == nil && len(m.pendingQuestions) > 0 {
			q := m.pendingQuestions[0]
			m.pendingQuestions = m.pendingQuestions[1:]
			m.currentQuestion = &q
			m.addMsg("question", q.name, q.text, q.options)
			m.voice.sayShort("Question from " + q.name)
		} else {
			// Question queued while another is active — notify with count
			total := len(m.pendingQuestions) + 1 // +1 for currentQuestion
			m.voice.sayShort(fmt.Sprintf("You have %d questions pending.", total))
			m.addMsg("system", "", fmt.Sprintf("%d questions pending. Use /questions to review.", total), nil)
		}
		cmds = append(cmds, waitForQuestion(m.orch.questionCh))
	}

	// Pre-resize textarea before it processes the newline keypress,
	// so the viewport is tall enough and doesn't scroll away from line 1.
	if kp, ok := msg.(tea.KeyPressMsg); ok && (kp.String() == "shift+enter" || kp.String() == "ctrl+j") {
		newH := max(3, min(m.input.LineCount()+1, m.height/2))
		if newH != m.input.Height() {
			m.input.SetHeight(newH)
		}
	}

	var inputCmd tea.Cmd
	m.input, inputCmd = m.input.Update(msg)
	cmds = append(cmds, inputCmd)

	// Auto-resize textarea to fit content (min 3, max half the bottom panel)
	lineCount := m.input.LineCount()
	newH := max(3, min(lineCount, m.height/2))
	if newH != m.input.Height() {
		m.input.SetHeight(newH)
	}

	return m, tea.Batch(cmds...)
}

// ── Command helpers ─────────────────────────────────────────

// resolveSearchLoops runs up to 3 RAG search iterations if HAL requests them.
func resolveSearchLoops(conv *halConversation, gen uint64, response string) (string, error) {
	full := response
	for i := 0; i < 3; i++ {
		query := extractSearch(response)
		if query == "" {
			break
		}
		results := runRAGSearch(query)
		next, err := conv.send(gen, results)
		if err != nil {
			return full, err
		}
		// Keep tags/prose from earlier turns; strip their voice tags so
		// extractVoice speaks the final turn's voice line.
		full = strings.TrimSpace(voiceTagRe.ReplaceAllString(full, "")) + "\n\n" + next
		response = next
	}
	return stripSearchTags(full), nil
}

func sendToHAL(conv *halConversation, text string) tea.Cmd {
	return func() tea.Msg {
		gen := conv.generation()
		response, err := conv.send(gen, text)
		if err != nil {
			return halResponseMsg{err: err, conv: conv}
		}
		response, err = resolveSearchLoops(conv, gen, response)
		if err != nil {
			return halResponseMsg{err: err, conv: conv}
		}
		if conv.generation() != gen {
			return halResponseMsg{err: errInterrupted, conv: conv}
		}
		return halResponseMsg{
			text:       response,
			specTexts:  conv.extractAllSpecs(response),
			startBuild: conv.checkStartBuild(response),
			conv:       conv,
		}
	}
}

func handleQuestionAnswer(m model, text string) (model, tea.Cmd) {
	q := m.currentQuestion
	if q == nil {
		return m, nil
	}

	// The worker may have been removed (e.g. /discontinue) while the
	// question was still displayed — discard it instead of pretending
	// the answer was delivered.
	if m.orch.getWorker(q.name) == nil {
		m.addMsg("system", "", fmt.Sprintf("Worker '%s' no longer exists; question discarded.", q.name), nil)
		m.currentQuestion = nil
		if len(m.pendingQuestions) > 0 {
			next := m.pendingQuestions[0]
			m.pendingQuestions = m.pendingQuestions[1:]
			m.currentQuestion = &next
			m.addMsg("question", next.name, next.text, next.options)
		}
		return m, nil
	}

	answer := text
	if idx, err := strconv.Atoi(text); err == nil && idx >= 1 && idx <= len(q.options) {
		answer = q.options[idx-1]
	}

	m.addMsg("system", "", fmt.Sprintf("Answering %s: %s", q.name, answer), nil)
	m.voice.acknowledge()

	orch := m.orch
	name := q.name
	m.currentQuestion = nil

	if len(m.pendingQuestions) > 0 {
		next := m.pendingQuestions[0]
		m.pendingQuestions = m.pendingQuestions[1:]
		m.currentQuestion = &next
		m.addMsg("question", next.name, next.text, next.options)
	}

	return m, func() tea.Msg {
		orch.answerQuestion(name, answer)
		return nil
	}
}

func handleNewSpec(m model, specText string) model {
	name := "unnamed_project"
	for _, line := range strings.Split(specText, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") {
			name = strings.TrimSpace(strings.TrimLeft(line, "#"))
			break
		} else if line != "" && !strings.HasPrefix(line, "-") {
			if r := []rune(line); len(r) > 60 {
				name = string(r[:60])
			} else {
				name = line
			}
			break
		}
	}

	desc := ""
	for i, line := range strings.Split(specText, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") && i > 0 {
			if r := []rune(line); len(r) > 200 {
				desc = string(r[:200])
			} else {
				desc = line
			}
			break
		}
	}

	// Resolve which repository this spec applies to, in priority order:
	// an explicit "Repository:" line in the spec itself, then the most
	// recent /scan or <project_path> target.
	repoPath := extractSpecRepoPath(specText)
	if repoPath == "" && m.lastScanPath != "" {
		repoPath = m.lastScanPath
		m.lastScanPath = ""
	}

	// A spec that targets an existing project's repo (or reuses its name) is
	// an update to that project, not a new one — update it in place instead
	// of minting a "name 2" spec and a fresh directory in baseDir.
	for i := range m.projectSpecs {
		p := &m.projectSpecs[i]
		if (repoPath != "" && p.repoPath == repoPath) || strings.EqualFold(p.name, name) {
			if repoPath != "" {
				p.repoPath = repoPath
			}
			p.specText = specText
			if desc != "" {
				p.description = desc
			}
			// New spec means new work: allow this project to build again.
			delete(m.builtSpecs, p.name)
			if p.filePath != "" {
				if err := writeSpecFile(p.filePath, p.name, p.description, p.repoPath, specText); err != nil {
					m.addMsg("system", "", fmt.Sprintf("Failed to update spec: %v", err), nil)
					return m
				}
			}
			m.addMsg("system", "", fmt.Sprintf("Updated spec for existing project '%s' (repo: %s). Ctrl+B to build.", p.name, p.repoPath), nil)
			saveSession(&m)
			return m
		}
	}

	// New spec for a previously built (and since de-listed) project name:
	// clear the built flag so the build isn't silently skipped.
	delete(m.builtSpecs, name)

	// Brand-new project with no declared repo — create under the working dir.
	if repoPath == "" {
		repoPath = filepath.Join(baseDir, sanitizeProjectName(name))
	}

	filePath, err := saveSpec(name, desc, repoPath, specText)
	if err != nil {
		m.addMsg("system", "", fmt.Sprintf("Failed to save spec: %v", err), nil)
		return m
	}

	m.projectSpecs = append(m.projectSpecs, projectSpec{
		name: name, description: desc, repoPath: repoPath,
		specText: specText, filePath: filePath,
	})
	m.addMsg("system", "", fmt.Sprintf("Saved spec: %s -> %s (repo: %s)", name, filePath, repoPath), nil)
	m.addMsg("system", "", fmt.Sprintf("Total projects: %d. Ctrl+B to build.", len(m.projectSpecs)), nil)
	saveSession(&m)
	return m
}

func handleStartBuild(m model) (model, tea.Cmd) {
	if len(m.projectSpecs) == 0 {
		m.addMsg("system", "", "No project specs defined yet.", nil)
		return m, nil
	}

	// Only dispatch workers for specs that don't already have one AND
	// haven't already been built. This lets the user add new projects over
	// time without re-running completed builds or being blocked by a
	// sticky flag.
	var newlyAdded []string
	var skippedBuilt []string
	for i := range m.projectSpecs {
		spec := &m.projectSpecs[i]
		if m.builtSpecs[spec.name] {
			skippedBuilt = append(skippedBuilt, spec.name)
			continue
		}
		if existing := m.orch.getWorker(spec.name); existing != nil {
			st := m.workerStatuses[spec.name]
			if st != statusFailed && st != statusAuditFailed {
				continue
			}
			// Terminal failure: clear the dead worker (and its audit twin) so
			// the spec can be re-dispatched.
			m.orch.removeWorker(spec.name)
			m.orch.removeWorker(spec.name + " (audit)")
			delete(m.workerStatuses, spec.name+" (audit)")
		}
		spec.repoPath = prepareRepo(spec.repoPath, spec.name)
		m.orch.addWorker(spec.name, spec.repoPath, spec.specText)
		m.workerStatuses[spec.name] = statusPending
		newlyAdded = append(newlyAdded, spec.name)
	}

	if len(newlyAdded) == 0 {
		if len(skippedBuilt) > 0 {
			m.addMsg("system", "", fmt.Sprintf("Nothing to build. Already completed: %s. Use /discontinue to rebuild.", strings.Join(skippedBuilt, ", ")), nil)
		} else {
			m.addMsg("system", "", "All project specs already have workers running.", nil)
		}
		return m, nil
	}

	m.buildStarted = true
	m.orch.setMasterSpec(buildMasterSpec(m.projectSpecs))

	m.addMsg("hal", "", fmt.Sprintf("Initiating build sequence for %d project(s): %s.", len(newlyAdded), strings.Join(newlyAdded, ", ")), nil)
	m.lastHALSpoke = time.Now()
	m.voice.sayShort("Initiating build sequence.")

	saveSession(&m)

	orch := m.orch
	return m, func() tea.Msg {
		orch.startAll()
		return nil
	}
}

func firstSentence(text string) string {
	// Find the first sentence ending that's followed by a space or end-of-string,
	// and is at least 10 chars in to skip abbreviations like "Dr." or "v1.0"
	for i, c := range text {
		if (c == '.' || c == '!' || c == '?') && i >= 10 {
			next := i + 1
			if next >= len(text) || text[next] == ' ' || text[next] == '\n' {
				return text[:next]
			}
		}
	}
	if r := []rune(text); len(r) > 80 {
		return string(r[:80])
	}
	return text
}

func timeGreeting() string {
	h := time.Now().Hour()
	switch {
	case h < 4:
		return "Working late, are we?"
	case h < 12:
		return "Good morning. Shall we begin?"
	case h < 17:
		return "Good afternoon. What are we working on?"
	case h < 21:
		return "Good evening. At your service."
	default:
		return "Burning the midnight oil, are we?"
	}
}

func handleDiscontinue(m model, projectName string) model {
	found := -1
	for i, p := range m.projectSpecs {
		if strings.EqualFold(p.name, projectName) {
			found = i
			break
		}
	}
	if found < 0 {
		m.addMsg("system", "", fmt.Sprintf("Project '%s' not found.", projectName), nil)
		return m
	}

	spec := m.projectSpecs[found]
	m.projectSpecs = append(m.projectSpecs[:found], m.projectSpecs[found+1:]...)

	// Remove worker, audit worker, and built flag
	m.clearProgress(spec.name)
	m.clearProgress(spec.name + " (audit)")
	delete(m.workerStatuses, spec.name)
	delete(m.workerStatuses, spec.name+" (audit)")
	m.orch.removeWorker(spec.name)
	m.orch.removeWorker(spec.name + " (audit)")
	delete(m.builtSpecs, spec.name)

	// Clear stale question state for the removed workers so an answer
	// isn't silently swallowed by a worker that no longer exists.
	auditName := spec.name + " (audit)"
	if m.currentQuestion != nil && (m.currentQuestion.name == spec.name || m.currentQuestion.name == auditName) {
		m.currentQuestion = nil
	}
	kept := m.pendingQuestions[:0]
	for _, pq := range m.pendingQuestions {
		if pq.name != spec.name && pq.name != auditName {
			kept = append(kept, pq)
		}
	}
	m.pendingQuestions = kept
	if m.currentQuestion == nil && len(m.pendingQuestions) > 0 {
		q := m.pendingQuestions[0]
		m.pendingQuestions = m.pendingQuestions[1:]
		m.currentQuestion = &q
		m.addMsg("question", q.name, q.text, q.options)
	}

	// Remove spec file (but not the repo directory)
	if spec.filePath != "" {
		os.Remove(spec.filePath)
	}
	// Remove memory file
	deleteMemory(spec.name)

	m.addMsg("system", "", fmt.Sprintf("Discontinued project '%s'.", spec.name), nil)
	m.voice.sayShort("Project discontinued.")
	saveSession(&m)
	return m
}

func lastHALMessage(messages []chatMessage) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].role == "hal" {
			return messages[i].text
		}
	}
	return ""
}

func copyToClipboard(text string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("pbcopy")
	case "linux":
		cmd = exec.Command("xclip", "-selection", "clipboard")
	default:
		return
	}
	cmd.Stdin = strings.NewReader(text)
	cmd.Run()
}

// Claude model display names and IDs
type claudeModelEntry struct {
	display string
	id      string
}

var claudeModelList = []claudeModelEntry{
	{"Opus 4.6", "claude-opus-4-6"},
	{"Sonnet 4.6", "claude-sonnet-4-6"},
	{"Haiku 4.5", "claude-haiku-4-5-20251001"},
}

// modelAliases are shorthand names the claude CLI accepts directly.
var modelAliases = map[string]bool{"opus": true, "sonnet": true, "haiku": true}

// resolveModelArg validates a user-supplied model name against known aliases,
// IDs, and display names. Returns the value to pass to the claude CLI.
func resolveModelArg(arg string) (string, bool) {
	a := strings.ToLower(strings.TrimSpace(arg))
	if modelAliases[a] {
		return a, true
	}
	for _, e := range claudeModelList {
		if a == e.id || a == strings.ToLower(e.display) {
			return e.id, true
		}
	}
	return "", false
}

// knownModelNames lists accepted /model arguments for error messages.
func knownModelNames() string {
	names := []string{"opus", "sonnet", "haiku"}
	for _, e := range claudeModelList {
		names = append(names, e.id)
	}
	return strings.Join(names, ", ")
}

var effortLevels = []string{"low", "medium", "high", "max"}

func handleModelPickerConfirm(m model) model {
	modelIdx := m.pickerCursor
	if m.modelPickerSelected >= 0 {
		modelIdx = m.modelPickerSelected
	}
	effortIdx := m.effortCursor
	if m.effortSelected >= 0 {
		effortIdx = m.effortSelected
	}
	entry := claudeModelList[modelIdx]
	effort := effortLevels[effortIdx]
	setClaudeModel(entry.id)
	if effort == "medium" {
		setThinkingBudget("")
	} else {
		setThinkingBudget(effort)
	}
	m.addMsg("system", "", fmt.Sprintf("Model: %s · Effort: %s", entry.display, effort), nil)
	return m
}

func projectNames(specs []projectSpec) []string {
	names := make([]string, len(specs))
	for i, s := range specs {
		names[i] = s.name
	}
	return names
}

func handlePickerSelect(m model, action, selected string) (model, tea.Cmd) {
	var cmd tea.Cmd
	switch action {
	case "discontinue":
		m = handleDiscontinue(m, selected)
	case "memory":
		// First selection: project → show topics picker
		topics := listProjectTopics(selected)
		if len(topics) == 0 {
			m.addMsg("system", "", fmt.Sprintf("No memory found for project: %s", selected), nil)
		} else {
			m.pickerActive = true
			m.pickerTitle = fmt.Sprintf("Memory for %s:", selected)
			m.pickerOptions = topics
			m.pickerCursor = 0
			m.pickerAction = "memory-topic:" + selected
		}
	case "voice":
		for i, vm := range voiceModels {
			if strings.Contains(selected, vm.display) {
				// Run the (potentially downloading) voice switch off the Update
				// goroutine so network I/O never freezes the TUI. switchVoice no
				// longer holds v.mu during downloads, so sayAsync stays responsive.
				idx := i
				voice := m.voice
				cmd = func() tea.Msg {
					return voiceSwitchedMsg{result: voice.switchVoice(idx)}
				}
				break
			}
		}
	case "forget":
		if selected == "── all ──" {
			m.pendingConfirm = "forget-all"
			m.addMsg("system", "", "This will delete ALL project memory and the RAG index. Type 'yes' to confirm.", nil)
		} else {
			m.pendingConfirm = "forget:" + selected
			topics := listProjectTopics(selected)
			m.addMsg("system", "", fmt.Sprintf("Delete all memory for '%s' (%s)? Type 'yes' to confirm.", selected, strings.Join(topics, ", ")), nil)
		}
	default:
		// Handle memory-topic:projectName actions
		if strings.HasPrefix(action, "memory-topic:") {
			project := strings.TrimPrefix(action, "memory-topic:")
			content := readMemoryTopic(project, selected)
			m.addMsg("system", "", fmt.Sprintf("── %s / %s ──\n%s", project, selected, content), nil)
		}
	}
	return m, cmd
}
