package devin

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/entireio/external-agents/agents/entire-agent-devin/internal/protocol"
)

const osWindows = "windows"

// transcriptSubdir holds the transcripts this agent builds from Devin's session
// store. Devin's own transcripts are not used: it writes them only on exit.
const transcriptSubdir = "entire-devin"

// devinDataDirs returns the directories that may hold Devin's session stores:
// $DEVIN_SESSIONS_DIR when set, then Devin's per-user data directory
// (~/.local/share/devin on Unix, %APPDATA%\devin on Windows).
func devinDataDirs() ([]string, error) {
	var dirs []string
	if moved := os.Getenv("DEVIN_SESSIONS_DIR"); moved != "" {
		dirs = append(dirs, moved)
	}
	if runtime.GOOS == osWindows {
		if appData := os.Getenv("APPDATA"); appData != "" {
			return append(dirs, filepath.Join(appData, "devin")), nil
		}
		if dirs == nil {
			return nil, errors.New("APPDATA environment variable not set")
		}
		return dirs, nil
	}
	if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
		return append(dirs, filepath.Join(xdg, "devin")), nil
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		if dirs == nil {
			return nil, fmt.Errorf("failed to get home directory: %w", err)
		}
		return dirs, nil
	}
	return append(dirs, filepath.Join(homeDir, ".local", "share", "devin")), nil
}

// GetSessionDir returns the directory holding a repository's Devin transcripts.
//
// They are unredacted, so they live in the git directory: nothing a repository
// commits (a link, an ignore file, a planted transcript) reaches there, and git
// never picks them up. The common directory is used so that worktrees share a
// session. Outside a git repository, Entire's own temporary directory has to do.
func (a *Agent) GetSessionDir(repoPath string) (string, error) {
	if dir := gitCommonDir(repoPath); dir != "" {
		return filepath.Join(dir, transcriptSubdir), nil
	}
	return filepath.Join(protocol.DefaultSessionDir(repoPath), transcriptSubdir), nil
}

// gitCommonDir returns the git directory shared by a repository's worktrees, or
// "" when repoPath is not in a repository.
func gitCommonDir(repoPath string) string {
	cmd := exec.Command("git", "rev-parse", "--git-common-dir")
	cmd.Dir = repoPath
	cmd.Env = envWithoutGitDir()
	out, err := cmd.Output()
	dir := strings.TrimRight(string(out), "\r\n")
	if err != nil || dir == "" {
		return ""
	}
	dir = filepath.FromSlash(dir)
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(repoPath, dir)
	}
	return dir
}

// envWithoutGitDir leaves out what names the repository being committed to inside
// a git hook.
func envWithoutGitDir() []string {
	return slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.Contains([]string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR"}, strings.ToUpper(name))
	})
}

// prepareSessionDir creates the directory of a transcript for the user only. It
// refuses links, which nothing legitimate puts there and which would carry the
// unredacted transcript somewhere else.
func prepareSessionDir(sessionRef string) error {
	if err := refuseLinks(sessionRef); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(sessionRef), 0o700); err != nil {
		return fmt.Errorf("create transcript directory: %w", err)
	}
	return nil
}

func refuseLinks(sessionRef string) error {
	dir := filepath.Dir(sessionRef)
	paths := []string{sessionRef, dir}
	if entireTmp := filepath.Dir(dir); filepath.Base(entireTmp) == "tmp" && filepath.Base(filepath.Dir(entireTmp)) == ".entire" {
		paths = append(paths, entireTmp, filepath.Dir(entireTmp))
	}
	for _, path := range paths {
		if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to change a transcript through the link %s", path)
		}
	}
	return nil
}

var (
	windowsDevice = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[0-9]|lpt[0-9])(\.|$)`)
)

// validateSessionID refuses an ID that Entire refuses as well, because it names
// files after it, or that no system could have as a file name. Devin's IDs are
// word pairs such as "snowy-efraasia".
func validateSessionID(id string) error {
	unsafe := func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) || strings.ContainsRune(`/\:*?[<>|"`, r)
	}
	if len(id) > 200 || strings.TrimSpace(id) != id || strings.Trim(id, ".") == "" || strings.HasPrefix(id, "-") ||
		!utf8.ValidString(id) || strings.ContainsFunc(id, unsafe) || windowsDevice.MatchString(id) {
		return fmt.Errorf("refusing unsafe session ID %q", id)
	}
	return nil
}

// safePathSessionID turns a session ID into a filename stem. Devin's IDs are
// word pairs and pass through unchanged. Anything else has its unsafe
// characters replaced and a hash added, so different IDs never share a file.
// ResolveSessionFile appends .jsonl, so even ".." is a filename.
func safePathSessionID(sessionID string) string {
	if sessionID == "" {
		return "unknown"
	}
	safe := sessionIDPathSanitizer.ReplaceAllString(sessionID, "_")
	if safe == sessionID {
		return safe
	}
	sum := sha256.Sum256([]byte(sessionID))
	return safe + "-" + hex.EncodeToString(sum[:4])
}

var sessionIDPathSanitizer = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)

// ResolveSessionFile returns the transcript path for a session.
func (a *Agent) ResolveSessionFile(sessionDir, sessionID string) string {
	return filepath.Join(sessionDir, safePathSessionID(sessionID)+transcriptExt)
}

// sessionRefForID returns the current repository's transcript path for a session.
func sessionRefForID(sessionID string) (string, error) {
	dir, err := New().GetSessionDir(protocol.RepoRoot())
	if err != nil {
		return "", err
	}
	return New().ResolveSessionFile(dir, sessionID), nil
}

// sessionIDFromRef returns the session ID, or for an ID that safePathSessionID
// had to change, the filename stem.
func sessionIDFromRef(sessionRef string) string {
	return strings.TrimSuffix(filepath.Base(sessionRef), filepath.Ext(sessionRef))
}

// entireSessionID returns the ID under which Entire keeps its files for the
// session, which has every character of the real one.
func entireSessionID(sessionRef string) string {
	stem := sessionIDFromRef(sessionRef)
	if !changedStem.MatchString(stem) {
		return stem
	}
	entries, _ := os.ReadDir(entireStateDir(sessionRef))
	for _, entry := range entries {
		if id, ok := strings.CutSuffix(entry.Name(), ".json"); ok && safePathSessionID(id) == stem {
			return id
		}
	}
	return stem
}

// changedStem matches what safePathSessionID adds to an ID.
var changedStem = regexp.MustCompile(`-[0-9a-f]{8}$`)
