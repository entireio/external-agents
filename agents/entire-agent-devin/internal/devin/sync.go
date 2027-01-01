package devin

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
)

// Which messages belong here
//
// Devin keeps one conversation per session and can carry it from one repository
// to another. Its store does not say where a message was written, so the
// messages alone cannot tell whose checkpoint they belong in. The hooks can: a
// repository's hooks fire only while Devin runs in it. A message is left out
// unless one of these shows that it was written here:
//
//   - The turn ended here with the ID it started with here. Every hook of a turn
//     carries the same ID, and the next prompt gets another, so the turn was here
//     from start to end, and all of it is saved, with what the user typed in the
//     meantime to steer it. Devin does not run one session in two places at once:
//     a second window cannot open it, or joins the first.
//   - It follows this turn's prompt directly, with no other message in the user's
//     name in between. This is what is saved of a turn that has not ended, which
//     may have been interrupted and the session resumed elsewhere, where the same
//     store goes on. The prompt is recognized by its text and time.
//   - A turn ended here that did not start here, as when a hook was missed. It is
//     saved from the last message in the user's name on.
//
// Other messages are withheld: they keep a line, so that they are not taken for
// new ones later, but no content, and a notice says that messages were left out.
// While a turn is open they are left for the next hook to decide on.

// turn is the session's latest turn in this repository.
type turn struct {
	Started string `json:"started"`
	// Prompt is a hash of the prompt that started it.
	Prompt string `json:"prompt,omitempty"`
	// PromptID is Devin's ID for that prompt.
	PromptID string `json:"prompt_id,omitempty"`
	// PromptMessage is the ID of the prompt's message once it is on file.
	PromptMessage string `json:"prompt_message,omitempty"`
	// Settled is true if everything stored before the turn was dealt with when it
	// started, so that what is new since then cannot be older than the turn.
	Settled bool `json:"settled"`
	// LeftPrompt is the ID of a message that was left undecided when the turn
	// started, because it could be the turn's prompt (see leaveForLater).
	LeftPrompt string `json:"left_prompt,omitempty"`
	// EndID identifies the last Stop, even when its prompt never arrived.
	// Ended records its time if the turn still needs to be synced.
	Ended string `json:"ended,omitempty"`
	EndID string `json:"end_id,omitempty"`
	// ModelReported is true once Entire was told the turn's model.
	ModelReported bool `json:"model_reported,omitempty"`
	// Open is true from the prompt until the end of the turn is recorded. An
	// interrupted turn stays open.
	Open bool `json:"open"`
}

// hashPrompt ignores spacing, which Devin may store differently than it reports.
func hashPrompt(s string) string {
	return hashText(strings.Join(strings.Fields(s), " "))
}

func hashText(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

// readTurn returns nil when no hook has fired for the session: its transcript,
// if any, was restored from a checkpoint.
func readTurn(sessionRef string) *turn {
	data, err := os.ReadFile(sibling(sessionRef, turnExt))
	var t turn
	if err != nil || json.Unmarshal(data, &t) != nil {
		return nil
	}
	return &t
}

func writeTurn(sessionRef string, t turn) error {
	if err := prepareSessionDir(sessionRef); err != nil {
		return err
	}
	data, err := json.Marshal(t)
	if err != nil {
		return err
	}
	return atomicWriteFile(sibling(sessionRef, turnExt), data, 0o600)
}

// startTurn settles what came before turn t, which prompt starts, and opens it.
func startTurn(sessionRef string, t turn, prompt string, existing []record) error {
	left, err := settle(sessionRef, prompt)
	t.LeftPrompt = left
	t.Started, t.Open = time.Now().UTC().Format(time.RFC3339Nano), true
	t.Settled = err == nil || len(existing) == 0 && errors.Is(err, errSessionNotFound)
	if err := writeTurn(sessionRef, t); err != nil {
		return err
	}
	confirmTurn(sessionRef, t.PromptID)
	return nil
}

// A claim starts empty. Only a confirmed claim identifies an earlier turn:
// a hook can die between claiming a prompt and writing the turn. Store-backed
// sessions have no hook records, so retain this evidence until SessionEnd.
func claimPath(ref, id string) string {
	return sibling(ref, "."+hashText(id)+claimExt)
}

func confirmedTurn(ref, id string) bool {
	info, err := os.Lstat(claimPath(ref, id))
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

func confirmTurn(ref, id string) {
	if id != "" {
		_ = atomicWriteFile(claimPath(ref, id), []byte("seen"), 0o600)
	}
}

// claimPrompt reports whether this is the first hook to report a prompt. Entire's
// hooks can be installed twice, in the repository and in a plugin, and may run
// at the same time.
func claimPrompt(sessionRef, promptID string) bool {
	if promptID == "" {
		return true
	}
	if t := readTurn(sessionRef); t != nil && t.PromptID == promptID {
		return false
	}
	claim, err := os.OpenFile(claimPath(sessionRef, promptID), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return !errors.Is(err, os.ErrExist)
	}
	_ = claim.Close()
	return true
}

// knownRecords returns the lines already recorded for the session, from the
// transcript or, once that is removed, from its index. known is false when this
// repository has not seen the session.
func knownRecords(sessionRef string) (records []record, known bool, err error) {
	for _, path := range []string{sessionRef, sibling(sessionRef, indexExt)} {
		data, err := os.ReadFile(path)
		if err == nil {
			return decodeRecords(data), true, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, false, fmt.Errorf("read transcript: %w", err)
		}
	}
	return nil, false, nil
}

// syncEndedTurn records the turn that just ended in this repository. promptID is
// the one its last hook carried.
func syncEndedTurn(sessionRef, promptID string) error {
	t := readTurn(sessionRef)
	return syncTurnEnd(sessionRef, t, promptID, time.Time{})
}

// syncTurnEnd records turn t up to its end. If that was in the past, only messages
// written before ended count.
func syncTurnEnd(sessionRef string, t *turn, promptID string, ended time.Time) error {
	return syncRecords(sessionRef, boundary{settle: true, ended: ended}, func(current, fresh []record, known bool) (head, tail int) {
		if known && t.isWhole(promptID) {
			return 0, t.start(fresh)
		}
		if known && t != nil && t.Open {
			head = t.own(fresh)
		}
		return head, sinceLastUserMessage(current, fresh)
	})
}

// syncOpenTurn records what is certain of a turn that has not ended. Entire asks
// for it when someone commits, which may be long after the turn was interrupted.
func syncOpenTurn(sessionRef string) error {
	t := readTurn(sessionRef)
	if t != nil && t.Open && t.Ended != "" {
		ended, err := time.Parse(time.RFC3339Nano, t.Ended)
		if err != nil {
			return err
		}
		if err := syncTurnEnd(sessionRef, t, t.EndID, ended); err != nil {
			return err
		}
		t.Open = false
		return writeTurn(sessionRef, *t)
	}
	return syncRecords(sessionRef, boundary{}, func(_, fresh []record, known bool) (head, tail int) {
		if known && t != nil && t.Open {
			head = t.own(fresh)
		}
		return head, len(fresh)
	})
}

// syncBeforeTurn settles what happened before the turn that prompt starts, so
// that it does not count as part of it. Only an interrupted turn leaves anything
// to save. A prompt of "" means the session starts or resumes.
func syncBeforeTurn(sessionRef, prompt string) error {
	_, err := settle(sessionRef, prompt)
	return err
}

// settle is syncBeforeTurn. It returns the ID of the message left undecided.
func settle(sessionRef, prompt string) (left string, err error) {
	t := readTurn(sessionRef)
	return left, syncRecords(sessionRef, boundary{settle: true, starting: true, prompt: prompt, left: &left}, func(_, fresh []record, known bool) (head, tail int) {
		if known && t != nil && t.Open {
			head = t.own(fresh)
		}
		return head, len(fresh)
	})
}

// isWhole reports whether a hook with promptID shows that the turn was in this
// repository from its start until now.
func (t *turn) isWhole(promptID string) bool {
	return t != nil && t.Open && t.Settled && promptID != "" && t.PromptID == promptID
}

// start returns where in fresh a whole turn begins. That is at once, unless the
// message left undecided was an older prompt that was never answered.
func (t *turn) start(fresh []record) int {
	if t.LeftPrompt == "" || len(fresh) == 0 || fresh[0].ID != t.LeftPrompt || t.isPrompt(fresh[0]) {
		return 0
	}
	for i, r := range fresh[1:] {
		if r.Role != roleUser {
			break
		}
		if !r.Synthetic {
			return i + 1
		}
	}
	return 0
}

// own returns how many of the messages not yet on file certainly belong to this
// turn, without knowing how it ended: its prompt and what follows, up to the next
// message in the user's name. Even one that the user did not type may have
// started work elsewhere.
func (t *turn) own(fresh []record) int {
	started := t.PromptMessage != ""
	if !started && !t.Settled {
		return 0
	}
	n := 0
	for i, r := range fresh {
		switch {
		case r.Role != roleUser, r.Text == compactedText:
			// Devin compacts in the middle of a turn, too.
			if !started {
				return 0
			}
		case started:
			return n
		case t.isPrompt(r):
			started = true
		case !r.Synthetic:
			return 0
		}
		if started {
			n = i + 1
		}
	}
	return n
}

func (t *turn) startedAfter(r record) bool {
	start, err := time.Parse(time.RFC3339Nano, t.Started)
	at, parseErr := time.Parse(time.RFC3339Nano, r.Timestamp)
	return err == nil && parseErr == nil && start.After(at)
}

// promptDelay is how far apart the hook for a prompt and the prompt's message may
// be. The same words sent later are another prompt.
const promptDelay = time.Minute

// isPrompt reports whether r is the prompt that started this turn.
func (t *turn) isPrompt(r record) bool {
	if r.Role != roleUser || r.Synthetic || hashPrompt(r.Text) != t.Prompt {
		return false
	}
	started, err := time.Parse(time.RFC3339Nano, t.Started)
	return err == nil && !r.Created.IsZero() && r.Created.Sub(started).Abs() <= promptDelay
}

// sinceLastUserMessage returns where in fresh the messages from the last one in
// the user's name on begin.
func sinceLastUserMessage(current, fresh []record) int {
	start := len(current) - 1
	for start >= 0 && current[start].Role != roleUser {
		start--
	}
	if start < 0 {
		return len(fresh)
	}
	before, n := idSet(current[:start]), 0
	for n < len(fresh) && before[fresh[n].ID] {
		n++
	}
	return n
}

func idSet(records []record) map[string]bool {
	ids := make(map[string]bool, len(records))
	for _, r := range records {
		ids[r.ID] = true
	}
	return ids
}

// boundary is the point in the session at which it is synced.
type boundary struct {
	// settle is set at a hook: messages that do not belong here are withheld for
	// good. Otherwise they are left for the next hook to decide on.
	settle bool
	// starting is set between turns, with the prompt of the turn about to start
	// if there is one. Devin may already have stored that prompt; it belongs to
	// the turn, so it is left for later.
	starting bool
	prompt   string
	left     *string // gets the ID of the message left for later
	// ended is set when syncing late. Messages written after it are left alone.
	ended time.Time
}

// A store that had the session and lost it may come back. Keep using
// the source of the existing transcript, even when only its index remains.
func recordSources(records []record) (fromHooks, fromStore bool) {
	return slices.ContainsFunc(records, isHookRecord),
		slices.ContainsFunc(records, func(r record) bool { return r.Role != roleNotice && !isHookRecord(r) })
}

// syncRecords brings the transcript up to date with Devin's store. ours says
// which of the messages not yet on file (fresh) belong to this repository:
// fresh[:head] and fresh[tail:].
func syncRecords(sessionRef string, at boundary, ours func(current, fresh []record, known bool) (head, tail int)) error {
	if err := prepareSessionDir(sessionRef); err != nil {
		return err
	}
	existing, known, err := knownRecords(sessionRef)
	if err != nil {
		return err
	}
	s, loadErr := loadSession(sessionIDFromRef(sessionRef))
	fromHooks, fromStore := recordSources(existing)
	if fromHooks || !fromStore && errors.Is(loadErr, errSessionNotFound) {
		events, err := readEvents(sessionRef)
		if err != nil {
			return err
		}
		// A lone prompt is no reason yet to give up on a store that is late.
		waiting := at.starting && !slices.ContainsFunc(events, func(e hookEvent) bool { return e.Kind != eventPrompt })
		if fromHooks || len(events) > 0 && !waiting {
			return writeFromEvents(sessionRef, existing, events)
		}
	} else if loadErr == nil {
		_ = os.Remove(sibling(sessionRef, eventsExt))
	}
	if loadErr != nil {
		if at.starting && (known || errors.Is(loadErr, errSessionNotFound)) {
			// Nothing to record yet. Leave a transcript behind to show that
			// this repository saw the session start.
			return errors.Join(loadErr, writeRecords(sessionRef, existing))
		}
		return loadErr
	}
	current := s.records
	t := readTurn(sessionRef)
	onFile := idSet(existing)
	if at.starting {
		if i := t.leaveForLater(current, onFile, at.prompt); i < len(current) {
			if at.left != nil {
				*at.left = current[i].ID
			}
			current = current[:i]
		}
	}
	if !at.ended.IsZero() {
		if i := slices.IndexFunc(current, func(r record) bool {
			return !onFile[r.ID] && r.Role != roleNotice && (r.Created.IsZero() || r.Created.After(at.ended))
		}); i >= 0 {
			current = current[:i]
		}
	}

	fresh := slices.DeleteFunc(slices.Clone(current), func(r record) bool { return onFile[r.ID] })
	head, tail := ours(current, fresh, known)
	if s.cutAt != "" && !onFile[s.cutAt] {
		head = 0 // prompts from elsewhere may have been compacted away
	}
	tail = max(head, tail)
	saved, others := slices.Concat(fresh[:head], fresh[tail:]), fresh[head:tail]
	merged := append(mergeRecords(existing, current, s.stored), fresh[:head]...)
	switch {
	case at.settle || tail < len(fresh):
		merged = slices.Concat(merged, withhold(others), fresh[tail:])
	case len(others) > 0 && t != nil && t.Open:
		merged = notePending(merged, t.Started, len(others))
	}
	if t != nil && t.Open && len(saved) > 0 && missesStart(*t, s, saved, onFile) {
		if n := notice("start-"+t.Started, "This turn may be incomplete: Devin compacted the conversation before its first part was captured."); !onFile[n.ID] {
			merged = append(merged, n)
		}
	}
	if err := writeRecords(sessionRef, merged); err != nil {
		return err
	}
	clearProblem(sessionRef)
	if t != nil && t.Open && t.PromptMessage == "" {
		for _, r := range saved {
			if t.isPrompt(r) {
				t.PromptMessage = r.ID
				return writeTurn(sessionRef, *t)
			}
		}
	}
	return nil
}

// leaveForLater returns where in current the messages begin that may already be
// part of what starts now: the last prompt, if nothing has answered it yet. Devin
// may store it before the hook runs, in other words (an @-file or a slash command
// is expanded) and followed by messages the user did not type. Should it turn out
// to be an older, unanswered prompt, the end of the turn withholds it.
func (t *turn) leaveForLater(current []record, onFile map[string]bool, prompt string) int {
	for i := len(current) - 1; i >= 0; i-- {
		r := current[i]
		if r.Role != roleUser || r.Text == compactedText || onFile[r.ID] {
			break
		}
		if hashPrompt(r.Text) == hashPrompt(prompt) {
			return i
		}
		if r.Synthetic {
			continue
		}
		if t != nil && t.Open && t.PromptMessage == "" && t.isPrompt(r) {
			break // the prompt of a turn that was interrupted
		}
		return i
	}
	return len(current)
}

// missesStart reports whether the open turn t was compacted without a link to
// what came before, so that nothing shows what is missing. saved is what is
// about to be recorded of it.
func missesStart(t turn, s *storedSession, saved []record, onFile map[string]bool) bool {
	if s.cutAt == "" {
		return false
	}
	if t.PromptMessage != "" {
		return !onFile[s.cutAt]
	}
	return !slices.ContainsFunc(saved, func(r record) bool { return r.Role == roleUser && !r.Synthetic })
}

// notePending says that a checkpoint made now lacks messages not settled yet. The
// notice is withdrawn at the next sync.
func notePending(records []record, started string, count int) []record {
	n := notice("store-pending-"+started, fmt.Sprintf(
		"This turn may be incomplete, %d later messages were not captured yet: they may belong to other work until the turn ends here.", count))
	for i, r := range records {
		if r.ID == n.ID {
			records[i] = n
			return records
		}
	}
	return append(records, n)
}

// withhold strips messages that are not known to belong to this repository and
// adds a notice saying so.
func withhold(records []record) []record {
	var out []record
	count := 0
	for _, r := range records {
		if r.Role != roleNotice && r.Text != compactedText {
			count++
			r = record{ID: r.ID, Role: roleWithheld}
		}
		out = append(out, r)
	}
	if count == 0 {
		return out
	}
	what := fmt.Sprintf("%d earlier messages", count)
	if count == 1 {
		what = "1 earlier message"
	}
	return append(out, notice("withheld-"+out[len(out)-1].ID,
		what+" of this session not captured: nothing shows for certain that Devin was working in this repository then."))
}

// mergeRecords updates the lines already on disk from the session's current
// messages. No line moves: Entire scopes checkpoints by line offset. Messages
// Devin has dropped from its active chain (compaction, revert) stay as they
// are, withheld ones stay withheld, and lines whose content was removed after a
// session ended get it back from stored, which finds any message by ID.
func mergeRecords(existing, current []record, stored func() map[string]record) []record {
	merged := slices.Clone(existing)
	latest := make(map[string]record, len(current))
	for _, r := range current {
		latest[r.ID] = r
	}
	for i, r := range merged {
		switch {
		case r.ID == "" || r.Role == roleWithheld:
		case isStoreNotice(r) && len(current) > 0:
			merged[i].Text = "" // the store is back, and with it the messages
		default:
			if update, ok := latest[r.ID]; ok {
				merged[i] = update
			} else if r.Role == roleCleared {
				if update, ok := stored()[r.ID]; ok {
					merged[i] = update
				}
			}
		}
	}
	return merged
}

func writeRecords(sessionRef string, records []record) error {
	data, err := encodeRecords(records)
	if err != nil {
		return err
	}
	if existing, err := os.ReadFile(sessionRef); err == nil && bytes.Equal(existing, data) {
		return nil // keep the file's time: it says whether Entire's copy is current
	}
	return atomicWriteFile(sessionRef, data, 0o600)
}

const storeNoticeID = "entire-notice-store-"

func notice(id, text string) record {
	return record{ID: "entire-notice-" + id, Role: roleNotice, Text: "[Entire] " + text}
}

func isStoreNotice(r record) bool {
	return r.Role == roleNotice && strings.HasPrefix(r.ID, storeNoticeID)
}

// noteMissingTurn records that the current turn could not be captured, where
// readers of the checkpoint see it.
func noteMissingTurn(sessionRef, started string, cause error) error {
	var problem string
	switch {
	case errors.Is(cause, errNoStore):
		problem = "Devin's local session database was not found"
	case errors.Is(cause, errTooLong):
		problem = "the session has too many messages to save"
	case errors.Is(cause, errSessionNotFound):
		problem = "Devin's local session database does not have this session"
	default:
		problem = "Devin's local session database could not be read"
	}
	records, _, err := knownRecords(sessionRef)
	if err != nil {
		return err
	}
	n := notice("store-"+started, "This turn is incomplete, Devin's replies and tool calls were not captured: "+problem+".")
	if !idSet(records)[n.ID] {
		records = append(records, n)
	}
	return errors.Join(writeRecords(sessionRef, records), reportProblem(sessionRef, problem))
}
