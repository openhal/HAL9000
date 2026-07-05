package main

import (
	"os"
	"path/filepath"
	"strings"
)

// resolvePath expands ~ and resolves relative paths against cwd.
func resolvePath(p string) string {
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, p[2:])
		}
	}
	if !filepath.IsAbs(p) {
		// Resolve relative to cwd (e.g. /projectA becomes cwd/projectA)
		p = filepath.Join(baseDir, p)
	}
	return filepath.Clean(p)
}
