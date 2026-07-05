package main

import (
	"encoding/json"
	"fmt"
	"os"
	"time"
)

type chatMessageData struct {
	Role    string   `json:"role"`
	Name    string   `json:"name,omitempty"`
	Text    string   `json:"text"`
	Options []string `json:"options,omitempty"`
}

type sessionData struct {
	HALSessionID    string               `json:"hal_session_id"`
	BuildStarted    bool                 `json:"build_started"`
	Projects        []projectSessionData `json:"projects"`
	Workers         []workerSessionData  `json:"workers"`
	Messages        []chatMessageData    `json:"messages,omitempty"`
	ShowWorkerPanel *bool                `json:"show_worker_panel,omitempty"`
	BuiltSpecs      []string             `json:"built_specs,omitempty"`
	SavedAt         string               `json:"saved_at"`
}

type projectSessionData struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	RepoPath    string `json:"repo_path"`
	SpecFile    string `json:"spec_file"`
}

type workerSessionData struct {
	Name      string `json:"name"`
	RepoPath  string `json:"repo_path"`
	Status    string `json:"status"`
	SessionID string `json:"session_id"`
	IsAudit   bool   `json:"is_audit"`
}

func saveSession(m *model) {
	showPanel := m.showWorkerPanel
	var built []string
	for name := range m.builtSpecs {
		built = append(built, name)
	}
	sd := sessionData{
		HALSessionID:    m.conversation.getSessionID(),
		BuildStarted:    m.buildStarted,
		ShowWorkerPanel: &showPanel,
		BuiltSpecs:      built,
		SavedAt:         time.Now().Format(time.RFC3339),
	}

	// Save chat messages (cap to last maxMessages)
	msgs := m.messages
	if len(msgs) > maxMessages {
		msgs = msgs[len(msgs)-maxMessages:]
	}
	for _, msg := range msgs {
		// Ephemeral and live-progress lines are transient UI, not history.
		if msg.role == "ephemeral" || msg.role == "progress" {
			continue
		}
		sd.Messages = append(sd.Messages, chatMessageData{
			Role:    msg.role,
			Name:    msg.name,
			Text:    msg.text,
			Options: msg.options,
		})
	}

	for _, p := range m.projectSpecs {
		sd.Projects = append(sd.Projects, projectSessionData{
			Name:        p.name,
			Description: p.description,
			RepoPath:    p.repoPath,
			SpecFile:    p.filePath,
		})
	}

	m.orch.mu.RLock()
	for _, w := range m.orch.workers {
		w.mu.Lock()
		// Skip terminal states — restoring a completed/failed worker on
		// relaunch puts stale entries back into HAL's statusSummary.
		switch w.status {
		case statusCompleted, statusFailed, statusAuditFailed:
			w.mu.Unlock()
			continue
		}
		sd.Workers = append(sd.Workers, workerSessionData{
			Name:      w.name,
			RepoPath:  w.repoPath,
			Status:    w.status.String(),
			SessionID: w.sessionID,
			IsAudit:   w.isAudit,
		})
		w.mu.Unlock()
	}
	m.orch.mu.RUnlock()

	data, err := json.MarshalIndent(sd, "", "  ")
	if err != nil {
		return
	}
	tmp := sessionFile + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not save session: %v\n", err)
		return
	}
	if err := os.Rename(tmp, sessionFile); err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not save session: %v\n", err)
	}
}

// loadSession returns the saved session, plus a bool indicating the file
// existed but was corrupt (in which case the bytes are preserved aside).
func loadSession() (*sessionData, bool) {
	data, err := os.ReadFile(sessionFile)
	if err != nil {
		return nil, false
	}
	var sd sessionData
	if err := json.Unmarshal(data, &sd); err != nil {
		// Preserve the corrupt file for possible manual recovery.
		_ = os.Rename(sessionFile, sessionFile+".corrupt")
		return nil, true
	}
	return &sd, false
}
