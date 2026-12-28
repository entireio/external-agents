package devin

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/entireio/external-agents/agents/entire-agent-devin/internal/protocol"
)

// FetchTranscript writes the transcript of a session the user asked for by name,
// which no hook may have reported, and returns its path. Errors are shown to the
// user.
//
// Without hooks nothing tells where each message was written. So a session is
// refused if Devin says that it belongs to another repository, or if it edited
// files outside this one. The transcript says what could not be checked, and
// Entire asks the user before it saves it.
func (a *Agent) FetchTranscript(sessionID string) (string, error) {
	if err := validateSessionID(sessionID); err != nil {
		return "", err
	}
	sessionRef, err := sessionRefForID(sessionID)
	if err != nil {
		return "", err
	}
	existing, _, err := knownRecords(sessionRef)
	if err != nil {
		return "", err
	}
	s, err := loadSession(sessionID)
	switch {
	case errors.Is(err, errSessionNotFound) && len(existing) > 0:
		return "", fmt.Errorf("the content of devin session %q was removed from this repository, and devin does not have it either", sessionID)
	case errors.Is(err, errSessionNotFound):
		return "", fmt.Errorf("devin has no session %q on this machine", sessionID)
	case err != nil:
		return "", fmt.Errorf("read devin session %q: %w", sessionID, err)
	case len(s.records) == 0:
		return "", fmt.Errorf("devin session %q has no messages yet", sessionID)
	case len(existing) == 0:
		if err := s.belongsHere(); err != nil {
			return "", fmt.Errorf("devin session %q %w", sessionID, err)
		}
	}

	if err := prepareSessionDir(sessionRef); err != nil {
		return "", err
	}
	unlock, locked := lockSession(sessionRef, lockWait)
	defer unlock()
	if !locked {
		return "", fmt.Errorf("devin session %q is in use, try again", sessionID)
	}
	reported := len(existing) > 0
	if existing, _, err = knownRecords(sessionRef); err != nil {
		return "", err
	}
	if reported || len(existing) > 0 {
		// Hooks did report it. What they left out stays out.
		return sessionRef, writeRecords(sessionRef, mergeRecords(existing, s.records, s.stored))
	}
	s.records = append(s.records, notice("fetched",
		"This session was added afterwards. Its edits are in this repository, but anything else it did in another folder is included."))
	return sessionRef, writeRecords(sessionRef, s.records)
}

// belongsHere returns an error that says what shows that the session was used
// outside the current repository and its worktrees.
func (s *storedSession) belongsHere() error {
	here := newRepository(protocol.RepoRoot())
	if s.directory != "" && !here.has(s.directory) {
		return fmt.Errorf("belongs to another folder: %s", s.directory)
	}
	for _, path := range modifiedFiles(s.records) {
		if !filepath.IsAbs(path) {
			// Relative to a folder that may have changed. The one that is known
			// is all there is to go by.
			path = filepath.Join(cmp.Or(s.directory, protocol.RepoRoot()), path)
		}
		if !here.has(filepath.Dir(path)) {
			return fmt.Errorf("also edited files in another folder: %s", filepath.Dir(path))
		}
	}
	return nil
}

// repository tells which folders are in it or in another worktree of it.
type repository struct {
	dir  os.FileInfo
	seen map[string]bool
}

func newRepository(root string) *repository {
	return &repository{dir: gitDirInfo(root), seen: map[string]bool{}}
}

// has asks git, so that links, worktrees and nested repositories count as what
// they are. For a folder that is gone, the nearest one that is there decides.
func (r *repository) has(dir string) bool {
	dir = filepath.Clean(dir)
	if in, ok := r.seen[dir]; ok {
		return in
	}
	in := false
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) && filepath.Dir(dir) != dir {
		in = r.has(filepath.Dir(dir))
	} else if there := gitDirInfo(dir); r.dir != nil && there != nil {
		in = os.SameFile(r.dir, there)
	}
	r.seen[dir] = in
	return in
}

func gitDirInfo(dir string) os.FileInfo {
	common := gitCommonDir(dir)
	if common == "" {
		return nil
	}
	info, err := os.Stat(common)
	if err != nil {
		return nil
	}
	return info
}
