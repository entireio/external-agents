package devin

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/entireio/external-agents/agents/entire-agent-devin/internal/protocol"
)

// Files kept per session, next to each other in the session directory.
const (
	// transcriptExt is the transcript: unredacted, so removed once Entire has
	// its own copy.
	transcriptExt = ".jsonl"
	// indexExt is what remains of a removed transcript: its lines without their
	// content. Entire counts checkpoints in lines, so a resumed session needs
	// them to continue where it was.
	indexExt = ".lines"
	// turnExt holds the session's latest turn. It exists while hooks are firing
	// for the session.
	turnExt = ".turn"
	// claimExt marks a prompt as reported (see claimPrompt).
	claimExt = ".claim"
)

const (
	// unsavedTranscriptAge is how long a transcript that Entire has not copied
	// is kept, so that a commit made after an interrupted turn still has it.
	unsavedTranscriptAge = 24 * time.Hour
	indexAge             = 30 * 24 * time.Hour
)

func sibling(sessionRef, ext string) string {
	return strings.TrimSuffix(sessionRef, filepath.Ext(sessionRef)) + ext
}

// savedByEntire reports whether Entire holds the transcript as it is now. It
// copies it at the end of every turn, builds later checkpoints from that copy
// when the transcript is gone, and drops the copy once a checkpoint has it all.
//
// Hook events noted during a turn (see hook_capture.go) are not in a copy that is
// certain to have them all until the turn ends and they are removed.
func savedByEntire(sessionRef string, transcript os.FileInfo) bool {
	if hasEvents(sessionRef) {
		return false
	}
	if transcript.Size() == 0 {
		return true
	}
	id := sessionIDFromRef(sessionRef)
	stored, err := os.Stat(filepath.Join(protocol.RepoRoot(), ".entire", "metadata", id, "full.jsonl"))
	if err == nil && stored.Size() > 0 {
		return !stored.ModTime().Before(transcript.ModTime())
	}
	// Entire's session state is not part of the protocol. If it changes, this
	// only means that the transcript is kept for unsavedTranscriptAge.
	var state struct {
		CheckpointTranscriptSize int64 `json:"checkpoint_transcript_size"`
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(filepath.Dir(sessionRef)), "entire-sessions", id+".json"))
	return err == nil && json.Unmarshal(data, &state) == nil && state.CheckpointTranscriptSize == transcript.Size()
}

func hasEvents(sessionRef string) bool {
	_, err := os.Lstat(sibling(sessionRef, eventsExt))
	return err == nil
}

// removeTranscript replaces a transcript with its index. If hook events are
// removed with it, the index says so, unless Devin's store has the session and
// can bring them back.
func removeTranscript(sessionRef string) error {
	records, err := readRecords(sessionRef)
	if err != nil {
		return err
	}
	if stored, err := sessionIsStored(sessionIDFromRef(sessionRef)); hasEvents(sessionRef) && (!stored || err != nil) {
		n := notice("hooks-expired-"+time.Now().UTC().Format("20060102T150405"),
			"Incomplete: part of this session is missing here. A turn did not end, and what had been recorded of it was removed after a day.")
		records = append(records, n)
	}
	for i, r := range records {
		if r.Role != roleNotice && r.Role != roleWithheld {
			records[i] = record{ID: r.ID, Role: roleCleared}
		}
	}
	data, err := encodeRecords(records)
	if err != nil {
		return err
	}
	if err := atomicWriteFile(sibling(sessionRef, indexExt), data, 0o600); err != nil {
		return err
	}
	return errors.Join(removeIfPresent(sessionRef), removeIfPresent(sibling(sessionRef, eventsExt)))
}

func removeIfPresent(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// endSession removes the transcript of a session that ended, unless Entire has
// yet to copy it. sweepSessions gets what is left.
func endSession(sessionRef string) {
	_ = os.Remove(sibling(sessionRef, turnExt))
	if claims, err := filepath.Glob(sibling(sessionRef, ".*"+claimExt)); err == nil {
		for _, claim := range claims {
			_ = os.Remove(claim)
		}
	}
	if info, err := os.Lstat(sessionRef); err == nil && info.Mode().IsRegular() && savedByEntire(sessionRef, info) {
		_ = removeTranscript(sessionRef)
	}
}

// sweepSessions removes transcripts left by sessions other than current that
// ended without a hook, such as a killed process. Best-effort. A session that is
// in fact still open gets its transcript back from Devin's store.
func sweepSessions(current string) {
	dir := filepath.Dir(current)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || sessionIDFromRef(path) == sessionIDFromRef(current) {
			continue
		}
		age := time.Since(info.ModTime())
		switch filepath.Ext(path) {
		case transcriptExt:
			if events, err := os.Lstat(sibling(path, eventsExt)); err == nil {
				age = min(age, time.Since(events.ModTime()))
			}
			if savedByEntire(path, info) || age > unsavedTranscriptAge {
				_ = removeTranscript(path)
			}
		case eventsExt:
			// Normally removed with the transcript, which says that they are gone.
			ref := sibling(path, transcriptExt)
			if _, err := os.Lstat(ref); errors.Is(err, os.ErrNotExist) && age > unsavedTranscriptAge {
				_ = removeTranscript(ref)
			}
		case indexExt, turnExt:
			if age > indexAge {
				_ = os.Remove(path)
			}
		default: // a claim, or a temporary file left by a crash
			if age > unsavedTranscriptAge {
				_ = os.Remove(path)
			}
		}
	}
}

// problemFile records the last capture failure, for setup checks: Entire
// discards what hooks print. It is removed when that session is captured again.
const problemFile = "last-problem.json"

type captureProblem struct {
	Time      string `json:"time"`
	SessionID string `json:"session_id"`
	Problem   string `json:"problem"`
}

func reportProblem(sessionRef, problem string) error {
	data, err := json.Marshal(captureProblem{
		Time: time.Now().UTC().Format(time.RFC3339), SessionID: sessionIDFromRef(sessionRef), Problem: problem,
	})
	if err != nil {
		return err
	}
	return atomicWriteFile(filepath.Join(filepath.Dir(sessionRef), problemFile), append(data, '\n'), 0o600)
}

func clearProblem(sessionRef string) {
	path := filepath.Join(filepath.Dir(sessionRef), problemFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var last captureProblem
	if err == nil && json.Unmarshal(data, &last) == nil && last.SessionID != sessionIDFromRef(sessionRef) {
		return
	}
	_ = os.Remove(path)
}
