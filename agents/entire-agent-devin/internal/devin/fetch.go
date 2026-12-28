package devin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/entireio/external-agents/agents/entire-agent-devin/internal/protocol"
)

// fetchedNotice marks a transcript that was not written by hooks. Everything in it
// was taken from Devin's store because the user asked for the session by name.
var fetchedNotice = notice("fetched",
	"This session was added afterwards. It edited no files in other folders, as far as Devin recorded, but anything else it did or read there is included.")

// restoredNoticeID is the notice's ID once a checkpoint brought the transcript
// back, which shows that the user agreed to save it.
const restoredNoticeID = "entire-notice-attached"

// isFetched reports whether FetchTranscript wrote the records and no hook has run
// for the session since, or its hooks are done.
func isFetched(sessionRef string, records []record) bool {
	return readTurn(sessionRef) == nil && !hasEvents(sessionRef) && slices.ContainsFunc(records, func(r record) bool {
		return r.Role == roleNotice && (r.ID == fetchedNotice.ID || r.ID == restoredNoticeID)
	})
}

// markRestored returns a transcript from a checkpoint with restoredNoticeID.
func markRestored(transcript []byte) []byte {
	return bytes.Replace(transcript, []byte(`"id":"`+fetchedNotice.ID+`"`), []byte(`"id":"`+restoredNoticeID+`"`), 1)
}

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
	known, _, err := knownRecords(sessionRef)
	if err != nil {
		return "", err
	}
	s, err := loadSession(sessionID)
	switch {
	case errors.Is(err, errSessionNotFound) && len(known) > 0:
		return "", fmt.Errorf("the content of devin session %q was removed from this repository, and devin does not have it either", sessionID)
	case errors.Is(err, errSessionNotFound):
		return "", fmt.Errorf("devin has no session %q on this machine", sessionID)
	case err != nil:
		return "", fmt.Errorf("read devin session %q: %w", sessionID, err)
	case len(s.records) == 0:
		return "", fmt.Errorf("devin session %q has no messages yet", sessionID)
	case len(known) == 0: // before anything is created for it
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
	existing, _, err := knownRecords(sessionRef)
	if err != nil {
		return "", err
	}
	if len(known) > 0 || len(existing) > 0 {
		if isFetched(sessionRef, existing) {
			if err := s.addTo(sessionRef, existing); err != nil {
				return "", fmt.Errorf("devin session %q %w", sessionID, err)
			}
			return sessionRef, nil
		}
		// Hooks did report it. What they left out stays out.
		return sessionRef, writeRecords(sessionRef, mergeRecords(existing, s.records, s.stored))
	}
	return sessionRef, writeRecords(sessionRef, append(s.records, fetchedNotice))
}

// addTo brings a fetched transcript up to date, on the same condition as when it
// was fetched.
func (s *storedSession) addTo(sessionRef string, existing []record) error {
	if err := s.belongsHere(); err != nil {
		return err
	}
	return writeRecords(sessionRef, append(mergeRecords(existing, s.records, s.stored), s.notIn(existing)...))
}

func (s *storedSession) notIn(existing []record) []record {
	onFile := idSet(existing)
	return slices.DeleteFunc(slices.Clone(s.records), func(r record) bool { return onFile[r.ID] })
}

// refreshFetched is addTo for a transcript that Entire is about to read again.
// What no longer meets the condition is not added, and the transcript says so.
// fetched is false if hooks wrote the transcript.
func refreshFetched(sessionRef string) (fetched bool, err error) {
	existing, _, err := knownRecords(sessionRef)
	if err != nil || !isFetched(sessionRef, existing) {
		return false, err
	}
	s, err := loadSession(sessionIDFromRef(sessionRef))
	if errors.Is(err, errSessionNotFound) {
		return true, nil // restored from a checkpoint made elsewhere
	}
	if err != nil {
		return true, err
	}
	err = s.addTo(sessionRef, existing)
	if errors.Is(err, errNotHere) && len(s.notIn(existing)) > 0 {
		n := notice("fetched-stale", "Incomplete: later messages of this session are not here, because it may have been used in another folder since.")
		if !idSet(existing)[n.ID] {
			return true, errors.Join(err, writeRecords(sessionRef, append(existing, n)))
		}
	}
	return true, err
}

// withdrawFetched takes the content out of a fetched transcript that Entire never
// saved, because the user did not agree to it. It runs when a hook does, before
// the session is recorded like any other. Its lines stay, in case the user is
// being asked right now.
func withdrawFetched(sessionRef string) error {
	if readTurn(sessionRef) != nil {
		return nil
	}
	records, _, err := knownRecords(sessionRef)
	if err != nil || !isFetched(sessionRef, records) || !idSet(records)[fetchedNotice.ID] || knownToEntire(sessionRef) {
		return nil //nolint:nilerr // a transcript that cannot be read is dealt with later
	}
	records = withhold(records)
	for i, r := range records {
		if r.ID == fetchedNotice.ID {
			records[i] = record{ID: r.ID, Role: roleWithheld}
		}
	}
	return writeRecords(sessionRef, records)
}

// errNotHere is in every error of belongsHere.
var errNotHere = errors.New("may belong to another repository")

type notHereError struct{ reason string }

func (e notHereError) Error() string        { return e.reason }
func (e notHereError) Is(target error) bool { return target == errNotHere }

// belongsHere returns an error that says what shows that the session was used
// outside the current repository and its worktrees, or that nothing shows it was
// used here.
func (s *storedSession) belongsHere() error {
	here := newRepository(protocol.RepoRoot())
	if s.directory != "" && !here.has(s.directory) {
		return notHereError{"belongs to another folder" + here.whyNot(s.directory)}
	}
	files := modifiedFiles(s.records)
	if s.directory == "" && len(files) == 0 {
		return notHereError{"has no folder that Devin recorded and edited no files, so nothing shows that it belongs here"}
	}
	for _, path := range append(files, namedFiles(s.records, false)...) {
		if dir := s.folderOf(path); !here.has(dir) {
			return notHereError{"also edited files in another folder" + here.whyNot(dir)}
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
// they are. A folder that is gone may have been another repository, inside this
// one. It counts if this repository's history has files in it.
func (r *repository) has(dir string) bool {
	if dir == "" {
		return false
	}
	dir = filepath.Clean(dir)
	if in, ok := r.seen[dir]; ok {
		return in
	}
	in := false
	parent, gone := nearestFolder(dir)
	if there := gitDirInfo(parent); r.dir != nil && there != nil {
		in = os.SameFile(r.dir, there) && (gone == "" || hadFiles(parent, gone))
	}
	r.seen[dir] = in
	return in
}

// whyNot names a folder that has refused, for an error.
func (r *repository) whyNot(dir string) string {
	if dir == "" {
		return ", which Devin did not record"
	}
	if _, gone := nearestFolder(dir); gone != "" {
		return fmt.Sprintf(": %s, which is gone, and this repository's history has no files in it", dir)
	}
	return ": " + dir
}

// nearestFolder splits dir into the part that is there and the part that is gone.
func nearestFolder(dir string) (there, gone string) {
	there = dir
	for {
		_, err := os.Stat(there)
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(there) == there {
			return there, gone
		}
		gone = filepath.Join(filepath.Base(there), gone)
		there = filepath.Dir(there)
	}
}

// hadFiles reports whether a commit of the repository at parent touched a file in
// the folder sub. A submodule or nested repository there is not a file in it, and
// Entire's own branches do not count: they may hold copies of untracked files.
func hadFiles(parent, sub string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), historyWait)
	defer cancel()
	sub = filepath.ToSlash(sub)
	cmd := exec.CommandContext(ctx, "git", "log",
		"--exclude=refs/heads/entire/*", "--exclude=refs/remotes/*/entire/*", "--exclude=refs/entire/*", "--all", "HEAD",
		"--max-count=1", "--format=", "--name-only", "--no-renames", "--relative", "-z", "--", ":(literal)"+sub)
	cmd.Dir = parent
	cmd.Env = envWithoutGitDir()
	out, err := cmd.Output()
	return err == nil && slices.ContainsFunc(strings.Split(string(out), "\x00"), func(name string) bool {
		return strings.HasPrefix(strings.TrimLeft(name, "\n"), sub+"/")
	})
}

// historyWait limits the search for one folder in a long history.
const historyWait = 10 * time.Second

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
