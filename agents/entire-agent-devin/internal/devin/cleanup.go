package devin

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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
	// restoredExt marks a transcript that a checkpoint brought back, until hooks
	// run for the session.
	restoredExt = ".restored"
	// closedExt marks a session that was closed after an interrupted turn, until
	// it goes on.
	closedExt = ".closed"
	// claimExt marks a prompt as reported (see claimPrompt).
	claimExt = ".claim"
)

const (
	// unsavedTranscriptAge is how long a transcript that Entire has not saved is
	// kept, so that a commit made after an interrupted turn still has it.
	unsavedTranscriptAge = 24 * time.Hour
	// unfinishedTurnAge is the same for a session with checkpoints that Entire has
	// yet to finish: they get the whole transcript once more when the turn ends.
	unfinishedTurnAge = 7 * 24 * time.Hour
	indexAge          = 30 * 24 * time.Hour
)

func sibling(sessionRef, ext string) string {
	return strings.TrimSuffix(sessionRef, filepath.Ext(sessionRef)) + ext
}

// savedByEntire reports whether Entire holds the transcript as it is now. It
// copies it at the end of every turn, builds later checkpoints from that copy
// when the transcript is gone, and drops the copy once a checkpoint has it all.
func savedByEntire(sessionRef string, transcript os.FileInfo) bool {
	records, err := readRecords(sessionRef)
	if err != nil {
		return false
	}
	if onlyFromHooks(sessionRef, records) {
		return hooksInCheckpoint(sessionRef, records)
	}
	if transcript.Size() == 0 {
		return true
	}
	stored, err := os.Stat(entireCopy(protocol.RepoRoot(), sessionRef))
	if err == nil && stored.Size() > 0 {
		return !stored.ModTime().Before(transcript.ModTime()) || inIndex(sessionRef, records)
	}
	state := readEntireState(sessionRef)
	if state.CheckpointTranscriptSize == transcript.Size() {
		return true
	}
	// Since the checkpoint, only lines about work elsewhere may have been added.
	return noneSince(state, records)
}

// entireCopy is where Entire keeps its copy of a transcript until a checkpoint has
// it all, in the worktree root.
func entireCopy(root, sessionRef string) string {
	return filepath.Join(root, ".entire", "metadata", entireSessionID(sessionRef), "full.jsonl")
}

// inIndex reports whether the transcript was removed before with everything it has
// now. A second copy of the hook, or a resume, brings it back from Devin's store.
// Entire's copy may be gone since, so this alone does not show that it is saved.
func inIndex(sessionRef string, records []record) bool {
	data, err := os.ReadFile(sibling(sessionRef, indexExt))
	if err != nil {
		return false
	}
	removed := map[string]bool{}
	for _, r := range decodeRecords(data) {
		removed[r.ID] = r.Role == roleCleared
	}
	return !slices.ContainsFunc(records, func(r record) bool { return hasContent([]record{r}) && (r.ID == "" || !removed[r.ID]) })
}

// entireState is what is read of Entire's own state for a session. That is not
// part of the protocol. If it changes, this only means that transcripts are kept
// for unsavedTranscriptAge.
type entireState struct {
	// CheckpointTranscriptSize and CheckpointTranscriptStart are the bytes and
	// lines of the transcript that checkpoints have.
	CheckpointTranscriptSize  int64 `json:"checkpoint_transcript_size"`
	CheckpointTranscriptStart int   `json:"checkpoint_transcript_start"`
	// TurnCheckpointIDs are checkpoints made during a turn, until its end is
	// added to them.
	TurnCheckpointIDs []string `json:"turn_checkpoint_ids"`
	// FilesTouched are the files changed since, which wait for a commit.
	FilesTouched []string `json:"files_touched"`
	WorktreePath string   `json:"worktree_path"`
}

func entireStatePath(sessionRef string) string {
	return filepath.Join(entireStateDir(sessionRef), entireSessionID(sessionRef)+".json")
}

func entireStateDir(sessionRef string) string {
	return filepath.Join(filepath.Dir(filepath.Dir(sessionRef)), "entire-sessions")
}

// knownToEntire reports whether Entire has saved anything of the session.
func knownToEntire(sessionRef string) bool {
	_, err := os.Lstat(entireStatePath(sessionRef))
	return !errors.Is(err, os.ErrNotExist)
}

func readEntireState(sessionRef string) (state entireState) {
	data, err := os.ReadFile(entireStatePath(sessionRef))
	if err != nil || json.Unmarshal(data, &state) != nil {
		return entireState{CheckpointTranscriptSize: -1}
	}
	return state
}

// onlyFromHooks reports whether a session was recorded from hook events (see
// hook_capture.go), so that nothing can bring its transcript back.
func onlyFromHooks(sessionRef string, records []record) bool {
	return hasEvents(sessionRef) || slices.ContainsFunc(records, isHookRecord)
}

// hooksInCheckpoint reports whether checkpoints have everything the hooks
// reported. Entire's copy of the transcript is not enough: the next turn's
// replaces it.
func hooksInCheckpoint(sessionRef string, records []record) bool {
	events, err := readEvents(sessionRef)
	if err != nil || len(newRecords(records, events)) > 0 {
		return false
	}
	if !hasContent(records) {
		return true
	}
	if t := readTurn(sessionRef); t != nil && t.Open {
		return false // its checkpoints get the transcript once more when it ends
	}
	state := readEntireState(sessionRef)
	return state.CheckpointTranscriptStart == len(records) && len(state.TurnCheckpointIDs) == 0
}

func hasContent(records []record) bool {
	return slices.ContainsFunc(records, func(r record) bool {
		return r.Role != roleNotice && r.Role != roleWithheld && r.Role != roleCleared
	})
}

func hasEvents(sessionRef string) bool {
	_, err := os.Lstat(sibling(sessionRef, eventsExt))
	return err == nil
}

// removeTranscript replaces a transcript that Entire has saved, or that is too
// old, with its index.
func removeTranscript(sessionRef string) error {
	records, _, err := knownRecords(sessionRef)
	if err != nil {
		return err
	}
	if onlyFromHooks(sessionRef, records) && hasContent(records) {
		records = append(records, savedNotice())
	}
	for i := range records {
		records[i] = records[i].clear()
	}
	data, err := encodeRecords(records)
	if err != nil {
		return err
	}
	if err := atomicWriteFile(sibling(sessionRef, indexExt), data, 0o600); err != nil {
		return err
	}
	return errors.Join(removeIfPresent(sessionRef), removeIfPresent(sibling(sessionRef, eventsExt)), removeIfPresent(sibling(sessionRef, restoredExt)))
}

// savedNotice and expiredNotice stand for content that nothing can bring back
// here.
func savedNotice() record {
	return notice("hooks-earlier-"+noticeTime(), "The earlier part of this session is not here. It is in the session's earlier checkpoints.")
}

func expiredNotice() record {
	return notice("hooks-expired-"+noticeTime(), "Incomplete: an earlier part of this session is missing here. No checkpoint was known to have all of it, and the record of it was removed after a day.")
}

func noticeTime() string {
	return time.Now().UTC().Format("20060102T150405.000000")
}

// clear returns r without its content.
func (r record) clear() record {
	if r.Role == roleNotice || r.Role == roleWithheld {
		return r
	}
	return record{ID: r.ID, Role: roleCleared}
}

// expireTurns clears the turns of a session recorded from hooks that ended more
// than unsavedTranscriptAge ago, whatever happened in the session since. prompted
// is true when the session's next turn starts.
func expireTurns(sessionRef string, prompted bool) error {
	records, _, err := knownRecords(sessionRef)
	if err != nil || !onlyFromHooks(sessionRef, records) {
		return err
	}
	if events, err := readEvents(sessionRef); err != nil {
		return err
	} else if len(events) > 0 && olderThan(events[len(events)-1].Time, unsavedTranscriptAge) {
		// Left by a session that was killed, with no hook to add them.
		if stored, err := sessionIsStored(sessionIDFromRef(sessionRef)); err == nil && stored && !slices.ContainsFunc(records, isHookRecord) {
			return removeIfPresent(sibling(sessionRef, eventsExt))
		}
		if err := writeFromEvents(sessionRef, records, events); err != nil {
			return err
		}
		if records, _, err = knownRecords(sessionRef); err != nil {
			return err
		}
	}
	state := readEntireState(sessionRef)
	var expired []int
	var turn []int // the content of one turn
	var ended, latest time.Time
	end := func() {
		if ended.After(latest) {
			latest = ended
		}
		if !ended.IsZero() && olderThan(ended, unsavedTranscriptAge) {
			expired = append(expired, turn...)
		}
		turn, ended = nil, time.Time{}
	}
	// A late prompt can follow a newer turn. Count it with its own hook
	// notice without changing the transcript order or checkpoint offsets.
	late := make(map[string]int)
	for i, r := range records {
		if key, ok := strings.CutPrefix(r.ID, latePromptPrefix); ok && r.Role == roleUser {
			late[notice("hooks-"+key, "").ID] = i
		}
	}
	add := func(i int) {
		if hasContent(records[i : i+1]) {
			turn = append(turn, i)
			if at, err := time.Parse(time.RFC3339Nano, records[i].Timestamp); err == nil && at.After(ended) {
				ended = at
			}
		}
	}
	for i, r := range records {
		// A Stop alone has no prompt. Its hook notice starts a turn unless
		// the prompt or missing-prompt notice already did so.
		if startsTurn(r) || isHookTurnNotice(r) && (i == 0 || !startsTurn(records[i-1])) {
			end()
		}
		if j, ok := late[r.ID]; ok {
			add(j)
			delete(late, r.ID)
		}
		if key, ok := strings.CutPrefix(r.ID, latePromptPrefix); ok {
			// A prompt from an older version has no matching key.
			if _, unmatched := late[notice("hooks-"+key, "").ID]; !unmatched {
				continue
			}
		}
		add(i)
	}
	end()
	// A Stop without a prompt or reply leaves only notices. Use the latest
	// content, even when it belongs to the preceding turn.
	if len(state.TurnCheckpointIDs) > 0 && !prompted && !olderThan(latest, unfinishedTurnAge) {
		return nil
	}
	if len(expired) == 0 {
		return nil
	}
	for _, i := range expired {
		records[i] = records[i].clear()
	}
	if slices.Max(expired) < state.CheckpointTranscriptStart && len(state.TurnCheckpointIDs) == 0 {
		records = append(records, savedNotice())
	} else {
		records = append(records, expiredNotice())
	}
	return writeRecords(sessionRef, records)
}

// olderThan also counts a time that is still far off as old: the clock was wrong,
// and what has it would never go.
func olderThan(at time.Time, age time.Duration) bool {
	return time.Since(at).Abs() > age
}

func removeIfPresent(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// endSession removes the transcript of a session that ended, unless Entire has
// yet to save it. sweepSessions gets what is left. locked is false if another
// hook may be changing the session's files.
func endSession(sessionRef string, locked bool) {
	_ = os.Remove(sibling(sessionRef, turnExt))
	_ = os.Remove(sibling(sessionRef, restoredExt))
	if claims, err := filepath.Glob(sibling(sessionRef, ".*"+claimExt)); err == nil {
		for _, claim := range claims {
			_ = os.Remove(claim)
		}
	}
	if info, err := os.Lstat(sessionRef); locked && err == nil && info.Mode().IsRegular() && savedByEntire(sessionRef, info) {
		_ = removeTranscript(sessionRef)
	}
}

// sweepSessions removes transcripts left by sessions other than current that
// ended without a hook, such as a killed process. Best-effort. A session that is
// in fact still open gets its transcript back from Devin's store. One recorded
// from hooks cannot, so its turns go only once checkpoints have them or they are
// too old. If starting is false, only what is too old is removed.
func sweepSessions(current string, starting bool) {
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
		case transcriptExt, eventsExt:
			sweepSession(sibling(path, transcriptExt), starting)
		case indexExt, turnExt:
			if age > indexAge {
				_ = os.Remove(path)
			}
		default: // a claim, a lock, or a temporary file left by a crash
			if age > unsavedTranscriptAge {
				_ = os.Remove(path)
			}
		}
	}
}

func sweepSession(sessionRef string, starting bool) {
	unlock, ok := lockSession(sessionRef, 0)
	if !ok {
		return // its hooks are running
	}
	defer unlock()
	records, _, err := knownRecords(sessionRef)
	if err != nil {
		return
	}
	fromHooks := onlyFromHooks(sessionRef, records)
	if fromHooks {
		if expireTurns(sessionRef, false) != nil {
			return
		}
	}
	info, err := os.Lstat(sessionRef)
	if err != nil || !info.Mode().IsRegular() {
		return
	}
	if starting && savedByEntire(sessionRef, info) || !fromHooks && time.Since(info.ModTime()) > unsavedTranscriptAge {
		_ = removeTranscript(sessionRef)
	}
}

// sessionsDir is where this agent keeps the sessions of the repository and its
// worktrees.
func sessionsDir() (string, error) {
	ref, err := sessionRefForID("any")
	if err != nil {
		return "", err
	}
	return filepath.Dir(ref), refuseLinks(ref)
}

// earlierSubdir is where agents before this one kept transcripts, unredacted, in
// Entire's temporary directory of the worktree.
const earlierSubdir = "devin"

// hasAll reports whether this agent's own transcript or index of a session has
// every message of an earlier one. Messages left out do not count.
func hasAll(sessionRef string, earlier []record) bool {
	known, _, err := knownRecords(sessionRef)
	if err != nil {
		return false
	}
	saved := idSet(slices.DeleteFunc(slices.Clone(known), func(r record) bool { return r.Role == roleWithheld }))
	return !slices.ContainsFunc(earlier, func(r record) bool { return hasContent([]record{r}) && !saved[r.ID] })
}

// removeEarlierTranscripts removes the transcripts an earlier version of this
// agent left in this worktree. One that may be the only record of recent work
// stays. Best-effort.
func removeEarlierTranscripts(dir string) {
	earlier := filepath.Join(protocol.DefaultSessionDir(protocol.RepoRoot()), earlierSubdir)
	entries, err := os.ReadDir(earlier)
	if err != nil {
		return
	}
	for _, entry := range entries {
		path := filepath.Join(earlier, entry.Name())
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || filepath.Ext(path) != transcriptExt || refuseLinks(path) != nil {
			continue
		}
		records, err := readRecords(path)
		if err != nil {
			continue
		}
		ref := filepath.Join(dir, entry.Name()) // which Entire's state goes by
		if hasAll(ref, records) || inCheckpoint(ref, records, info) || olderThan(info.ModTime(), unsavedTranscriptAge) {
			_ = os.Remove(path)
		}
	}
	_ = os.Remove(earlier) // if it is empty
}

// removeSavedSessions removes the raw content of every session that is saved
// elsewhere or too old. It fails if there are others.
func removeSavedSessions(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read captured sessions: %w", err)
	}
	unsaved := map[string]bool{}
	for _, entry := range entries {
		ext := filepath.Ext(entry.Name())
		if !entry.Type().IsRegular() || ext != transcriptExt && ext != eventsExt && ext != indexExt {
			continue
		}
		ref := sibling(filepath.Join(dir, entry.Name()), transcriptExt)
		if unsaved[ref] {
			continue
		}
		if path := uncommittedCopy(ref); path != "" {
			unsaved[ref] = true
			if err := keepForAttach(ref, path); err != nil {
				return fmt.Errorf("keep the transcript of Devin session %s: %w", shellQuote(entireSessionID(ref)), err)
			}
		} else if ext != indexExt && !removeIfSaved(ref) {
			unsaved[ref] = true
		}
	}
	if n := len(unsaved); n > 0 {
		ids := make([]string, 0, n)
		for ref := range unsaved {
			ids = append(ids, shellQuote(entireSessionID(ref)))
		}
		slices.Sort(ids)
		if n > 5 {
			ids = append(ids[:5], "...")
		}
		return fmt.Errorf("%s belongs to %d Devin session(s) (%s) with work, in this repository or a worktree of it, that may not be in a checkpoint yet. Transcripts in it are not redacted. "+
			"To give it up, delete the folder and try again. To keep it, exit Devin, commit the work, then run `entire agent remove devin`, and only then `entire disable --uninstall`. "+
			"If you just ran `entire disable --uninstall`, a commit alone may save nothing: within a day, run `entire enable --agent devin`, commit, "+
			"and run `entire session attach <session-id> -a devin`. Entire's Devin hooks stay until then", dir, n, strings.Join(ids, ", "))
	}
	return nil
}

// uncommittedCopy returns Entire's own copy of a session that changed files which
// wait for a commit, or "" if there is none. Uninstalling Entire removes that copy
// and what it knows about the session, so that a commit would no longer save it.
func uncommittedCopy(sessionRef string) string {
	state := readEntireState(sessionRef)
	if len(state.FilesTouched) == 0 {
		return ""
	}
	// The folder may have been renamed since.
	for _, root := range []string{state.WorktreePath, protocol.RepoRoot()} {
		if root == "" {
			continue
		}
		path := entireCopy(root, sessionRef)
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || olderThan(info.ModTime(), unsavedTranscriptAge) || linkBetween(root, path) {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		records := decodeRecords(data)
		if start := state.CheckpointTranscriptStart; start >= 0 && start <= len(records) && hasContent(records[start:]) {
			return path
		}
	}
	return ""
}

// linkBetween reports whether a folder between root and path is a link.
func linkBetween(root, path string) bool {
	for dir := filepath.Dir(path); len(dir) > len(root); dir = filepath.Dir(dir) {
		if info, err := os.Lstat(dir); err != nil || info.Mode()&os.ModeSymlink != 0 {
			return true
		}
	}
	return false
}

// keepForAttach brings the transcript back from Entire's copy if `entire session
// attach` could not get it anywhere else.
func keepForAttach(sessionRef, path string) error {
	unlock, ok := lockSession(sessionRef, time.Second)
	if !ok {
		return errors.New("the session is in use")
	}
	defer unlock()
	if _, err := os.Lstat(sessionRef); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if stored, err := sessionIsStored(sessionIDFromRef(sessionRef)); err == nil && stored && entireFetches() {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return atomicWriteFile(sessionRef, data, 0o600)
}

func removeIfSaved(sessionRef string) bool {
	unlock, ok := lockSession(sessionRef, time.Second)
	if !ok {
		return false
	}
	defer unlock()
	if err := expireTurns(sessionRef, false); err != nil {
		return false
	}
	records, _, err := knownRecords(sessionRef)
	if err != nil {
		return false
	}
	saved := !hasContent(records)
	if onlyFromHooks(sessionRef, records) {
		saved = hooksInCheckpoint(sessionRef, records)
	} else if info, err := os.Lstat(sessionRef); !saved && err == nil {
		_, markErr := os.Lstat(sibling(sessionRef, restoredExt))
		restored := markErr == nil && readTurn(sessionRef) == nil || isFetched(sessionRef, records)
		// Devin's store may have it too, but the user has to know that the session
		// must be attached. Entire's own copy is no help: uninstalling removes it.
		saved = restored || inCheckpoint(sessionRef, records, info) ||
			noneSince(readEntireState(sessionRef), records) || // the size is from the time of the commit
			time.Since(info.ModTime()) > unsavedTranscriptAge
	}
	return saved && removeTranscript(sessionRef) == nil
}

// inCheckpoint reports whether checkpoints have the whole transcript. After an
// attach, Entire's state has only the lines.
func inCheckpoint(sessionRef string, records []record, transcript os.FileInfo) bool {
	state := readEntireState(sessionRef)
	return state.CheckpointTranscriptSize == transcript.Size() ||
		state.CheckpointTranscriptSize == 0 && state.CheckpointTranscriptStart == len(records)
}

// noneSince reports whether checkpoints have every line with content, and none of
// them waits for the end of its turn.
func noneSince(state entireState, records []record) bool {
	start := state.CheckpointTranscriptStart
	return start >= 0 && start <= len(records) && len(state.TurnCheckpointIDs) == 0 && !hasContent(records[start:])
}

// entireFetches reports whether this version of Entire can attach a session
// whose transcript is gone, with fetch-transcript. Those that can also state
// their transcript limit. The others need the file.
func entireFetches() bool {
	return os.Getenv(maxTranscriptEnv) != ""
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
