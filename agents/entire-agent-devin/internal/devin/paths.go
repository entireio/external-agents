package devin

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"

	"github.com/entireio/external-agents/agents/entire-agent-devin/internal/protocol"
)

// transcriptSubdir holds the transcripts this agent builds from Devin's session
// store. Devin's own transcripts are not used: it writes them only on exit.
const transcriptSubdir = "devin"

// devinDataDir returns Devin's per-user data directory
// (~/.local/share/devin on Unix, %APPDATA%\devin on Windows).
func devinDataDir() (string, error) {
	if runtime.GOOS == "windows" {
		appData := os.Getenv("APPDATA")
		if appData == "" {
			return "", errors.New("APPDATA environment variable not set")
		}
		return filepath.Join(appData, "devin"), nil
	}
	if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
		return filepath.Join(xdg, "devin"), nil
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to get home directory: %w", err)
	}
	return filepath.Join(homeDir, ".local", "share", "devin"), nil
}

// GetSessionDir returns the repo-local directory holding Devin transcripts.
func (a *Agent) GetSessionDir(repoPath string) (string, error) {
	return filepath.Join(protocol.DefaultSessionDir(repoPath), transcriptSubdir), nil
}

// safePathSessionID replaces runs outside A-Za-z0-9_.- with an underscore
// and maps an empty ID to "unknown". Dots are preserved; ResolveSessionFile
// appends .jsonl so even "." and ".." become filenames rather than path
// segments.
func safePathSessionID(sessionID string) string {
	if sessionID == "" {
		return "unknown"
	}
	return sessionIDPathSanitizer.ReplaceAllString(sessionID, "_")
}

var sessionIDPathSanitizer = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)

// ResolveSessionFile returns the transcript path for a session.
func (a *Agent) ResolveSessionFile(sessionDir, sessionID string) string {
	return filepath.Join(sessionDir, safePathSessionID(sessionID)+".jsonl")
}

// sessionRefForID returns the current repo's transcript path for a session.
func sessionRefForID(sessionID string) string {
	return filepath.Join(protocol.DefaultSessionDir(protocol.RepoRoot()), transcriptSubdir, safePathSessionID(sessionID)+".jsonl")
}
