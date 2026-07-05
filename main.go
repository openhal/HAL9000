package main

import (
	"fmt"
	"os"
	"strings"

	tea "charm.land/bubbletea/v2"
)

const version = "0.2.0"

func main() {
	// Parse flags before anything else
	var dirOverride string
	args := os.Args[1:]
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--version", "-v", "version":
			fmt.Printf("hal9000 v%s\n", version)
			return
		case "--help", "-h", "help":
			fmt.Println("HAL 9000 — AI Project Orchestrator")
			fmt.Printf("Version: %s\n\n", version)
			fmt.Println("Usage: hal9000 [options]")
			fmt.Println("")
			fmt.Println("Options:")
			fmt.Println("  --dir <path>          Working directory (default: current directory)")
			fmt.Println("  --model <model>       Claude model (e.g. sonnet, opus, haiku)")
			fmt.Println("  --thinking <level>    Effort level (low, medium, high, max)")
			fmt.Println("  --version             Show version")
			fmt.Println("")
			fmt.Println("Commands inside HAL:")
			fmt.Println("  /scan <path>         Scan a repo for HAL to analyze")
			fmt.Println("  /discontinue <name>  Remove a project")
			fmt.Println("  /search <query>      Search project memory (RAG)")
			fmt.Println("  /memory <project>    Show stored memory topics")
			fmt.Println("  /inspect <name>      View a worker's output")
			fmt.Println("  /forget <project>    Delete project memory")
			fmt.Println("  /questions           View & answer pending questions")
			fmt.Println("  /panel [on|off]      Toggle worker panel")
			fmt.Println("  /model               Change model & thinking effort")
			fmt.Println("  /voice               Change voice")
			fmt.Println("  /new                 Start a fresh session")
			fmt.Println("  /clear               Clear chat history")
			fmt.Println("  /commands            Show in-app command help")
			fmt.Println("")
			fmt.Println("Keybindings:")
			fmt.Println("  Ctrl+B  Start build")
			fmt.Println("  Ctrl+Y  Copy last HAL response")
			fmt.Println("  Ctrl+W  Cycle worker inspection")
			fmt.Println("  Ctrl+Q  Quit")
			return
		case "--dir":
			if i+1 < len(args) {
				i++
				dirOverride = args[i]
			}
		case "--model":
			if i+1 < len(args) {
				i++
				if resolved, ok := resolveModelArg(args[i]); ok {
					setClaudeModel(resolved)
				} else {
					fmt.Fprintf(os.Stderr, "unknown model %q (known: %s)\n", args[i], knownModelNames())
					os.Exit(1)
				}
			}
		case "--thinking":
			if i+1 < len(args) {
				i++
				level := strings.ToLower(strings.TrimSpace(args[i]))
				valid := false
				for _, e := range effortLevels {
					if level == e {
						valid = true
						break
					}
				}
				if !valid {
					fmt.Fprintf(os.Stderr, "unknown thinking level %q (known: %s)\n", args[i], strings.Join(effortLevels, ", "))
					os.Exit(1)
				}
				if level == "medium" {
					level = "" // medium is the CLI default; pass no flag
				}
				setThinkingBudget(level)
			}
		}
	}

	setupBaseDir(dirOverride)

	p := tea.NewProgram(
		newModel(),
	)
	if _, err := p.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}
