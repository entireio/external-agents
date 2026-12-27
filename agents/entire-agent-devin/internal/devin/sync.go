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
// repository's hooks fire only while Devin runs in it. So a message is saved
// only if this repository's hooks show that it was written here:
//
//   - When a turn ends here, what follows the last prompt.
//   - Of a turn that was started here, what comes before the next prompt. The turn
//     may have been interrupted and the session resumed elsewhere, where the same
//     store goes on. Whatever follows is settled at the next hook.
//   - Between turns, nothing.
//
// Other messages are withheld: they keep a line, so that they are not taken for
// new ones later, but no content, and a notice says that messages were left out.

// turn is the session's latest turn in this repository.
type turn struct {
	Started string `json:"started"`
	// Prompt is a hash of the prompt that started it.
	Prompt string `json:"prompt,omitempty"`
	// PromptID is Devin's ID for that prompt.
	PromptID string `json:"prompt_id,omitempty"`
	// PromptMessage is the ID of the prompt's message once it is on file.
	PromptMessage string `json:"prompt_message,omitempty"`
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

func openTurn(sessionRef, prompt, promptID string) error {
	return writeTurn(sessionRef, turn{
		Started: time.Now().UTC().Format(time.RFC3339Nano), Prompt: hashPrompt(prompt), PromptID: promptID, Open: true,
	})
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
	claim, err := os.OpenFile(sibling(sessionRef, "."+hashText(promptID)+claimExt), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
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

// syncEndedTurn records the turn that just ended in this repository.
func syncEndedTurn(sessionRef string) error {
	t := readTurn(sessionRef)
	return syncRecords(sessionRef, boundary{settle: true}, func(current, fresh []record, known bool) (head, tail int) {
		if known && t != nil && t.Open {
			head = t.own(fresh)
		}
		if lastPrompt(current) < 0 {
			return head, 0 // it was compacted away; all that is left came after it
		}
		return head, sinceLastPrompt(current, fresh)
	})
}

// syncOpenTurn records what is certain of a turn that has not ended. Entire asks
// for it when someone commits, which may be long after the turn was interrupted.
func syncOpenTurn(sessionRef string) error {
	t := readTurn(sessionRef)
	return syncRecords(sessionRef, boundary{}, func(current, fresh []record, known bool) (head, tail int) {
		switch {
		case t != nil && t.Open && known:
			return t.own(fresh), len(fresh)
		case t == nil && !known: // no hook has fired at all
			return 0, sinceLastPrompt(current, fresh)
		}
		return 0, len(fresh)
	})
}

// syncBeforeTurn settles what happened before the turn that prompt starts, so
// that it does not count as part of it. Only an interrupted turn leaves anything
// to save. A prompt of "" means the session starts or resumes.
func syncBeforeTurn(sessionRef, prompt string) error {
	t := readTurn(sessionRef)
	return syncRecords(sessionRef, boundary{settle: true, starting: true, prompt: prompt}, func(_, fresh []record, known bool) (head, tail int) {
		if known && t != nil && t.Open {
			head = t.own(fresh)
		}
		return head, len(fresh)
	})
}

// own returns how many of the messages not yet on file are certainly this
// turn's: those up to the next prompt, once its own has been seen. Messages in the
// user's name that the user did not type, just before the next prompt or at the
// end, may already belong to what follows.
func (t *turn) own(fresh []record) int {
	started, n := t.PromptMessage != "", 0
	for i, r := range fresh {
		if r.Role == roleUser {
			if r.Synthetic {
				continue
			}
			if started || hashPrompt(r.Text) != t.Prompt {
				break
			}
			started = true
		}
		if started {
			n = i + 1
		}
	}
	return n
}

// sinceLastPrompt returns where in fresh the messages from the last prompt on
// begin.
func sinceLastPrompt(current, fresh []record) int {
	start := lastPrompt(current)
	if start < 0 {
		return len(fresh)
	}
	before, n := idSet(current[:start]), 0
	for n < len(fresh) && before[fresh[n].ID] {
		n++
	}
	return n
}

func lastPrompt(records []record) int {
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Role == roleUser && !records[i].Synthetic {
			return i
		}
	}
	return -1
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
	if n := len(current); n > 0 && at.starting && t.leaveForLater(current[n-1], at.prompt) {
		current = current[:n-1]
	}

	onFile := idSet(existing)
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
			if r.Role == roleUser && !r.Synthetic && hashPrompt(r.Text) == t.Prompt {
				t.PromptMessage = r.ID
				return writeTurn(sessionRef, *t)
			}
		}
	}
	return nil
}

// leaveForLater reports whether last, the newest message when a turn or session
// starts, may be the prompt that starts it. Devin may store it before the hook
// runs and in slightly different words. Should it turn out to be an older,
// unanswered prompt, the end of the turn withholds it.
func (t *turn) leaveForLater(last record, prompt string) bool {
	if last.Role != roleUser {
		return false
	}
	if hashPrompt(last.Text) == hashPrompt(prompt) {
		return true
	}
	interrupted := t != nil && t.Open && t.PromptMessage == "" && hashPrompt(last.Text) == t.Prompt
	return !last.Synthetic && !interrupted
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
		what+" of this session not captured: written while Entire was not recording it in this repository."))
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
