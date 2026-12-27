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
// only if it appeared between this repository's hooks, during a turn. Any other
// message is withheld: it keeps a line, so that it is not taken for a new one
// later, but no content, and a notice says that messages were left out.

// turn is the session's latest turn in this repository.
type turn struct {
	Started string `json:"started"`
	// Prompt is a hash of the prompt that started it.
	Prompt string `json:"prompt,omitempty"`
	// PromptID is Devin's ID for that prompt.
	PromptID string `json:"prompt_id,omitempty"`
	// Open is true from the prompt until the end of the turn is recorded. An
	// interrupted turn stays open.
	Open bool `json:"open"`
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
		Started: time.Now().UTC().Format(time.RFC3339Nano), Prompt: hashText(prompt), PromptID: promptID, Open: true,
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

// syncTurn records the messages of the turn now running or just ended.
func syncTurn(sessionRef string) error {
	t := readTurn(sessionRef)
	return syncRecords(sessionRef, nil, func(current, fresh []record, known bool) (from, to int) {
		if known && t != nil && t.Open {
			return 0, len(fresh)
		}
		// The start of the turn was missed. It began at the last prompt.
		start := lastPrompt(current)
		if start < 0 {
			return 0, 0
		}
		before := idSet(current[:start])
		for from < len(fresh) && before[fresh[from].ID] {
			from++
		}
		return from, len(fresh)
	})
}

// syncBeforeTurn records what happened before the turn that prompt starts, so
// that it does not count as part of it. Only an interrupted turn leaves
// anything to save: a finished one is already recorded. A prompt of "" means
// the session starts or resumes.
func syncBeforeTurn(sessionRef, prompt string) error {
	t := readTurn(sessionRef)
	return syncRecords(sessionRef, &prompt, func(_, fresh []record, known bool) (from, to int) {
		if !known || t == nil || !t.Open {
			return 0, 0
		}
		for to < len(fresh) {
			if r := fresh[to]; r.Role == roleUser && (to > 0 || hashText(r.Text) != t.Prompt) {
				break // another turn, which may have run in another repository
			}
			to++
		}
		return 0, to
	})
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

// syncRecords brings the transcript up to date with Devin's store. ours says
// which of the messages not yet on file (fresh) belong to this repository, as
// the range fresh[from:to].
//
// starting is set between turns, to the prompt of the turn about to start if
// there is one. Devin may already have stored that prompt; it belongs to the
// turn, so it is left for later.
func syncRecords(sessionRef string, starting *string, ours func(current, fresh []record, known bool) (from, to int)) error {
	if err := prepareSessionDir(sessionRef); err != nil {
		return err
	}
	existing, known, err := knownRecords(sessionRef)
	if err != nil {
		return err
	}
	s, loadErr := loadSession(sessionIDFromRef(sessionRef))
	if loadErr != nil {
		if starting != nil && (known || errors.Is(loadErr, errSessionNotFound)) {
			// Nothing to record yet. Leave a transcript behind to show that
			// this repository saw the session start.
			return errors.Join(loadErr, writeRecords(sessionRef, existing))
		}
		return loadErr
	}
	current := s.records
	if n := len(current); n > 0 && starting != nil && *starting != "" &&
		current[n-1].Role == roleUser && current[n-1].Text == *starting {
		current = current[:n-1]
	}

	onFile := idSet(existing)
	fresh := slices.DeleteFunc(slices.Clone(current), func(r record) bool { return onFile[r.ID] })
	from, to := ours(current, fresh, known)
	merged := slices.Concat(mergeRecords(existing, current, s.stored),
		withhold(fresh[:from]), fresh[from:to], withhold(fresh[to:]))
	if err := writeRecords(sessionRef, merged); err != nil {
		return err
	}
	clearProblem(sessionRef)
	return nil
}

// withhold strips messages that are not known to belong to this repository and
// adds a notice saying so.
func withhold(records []record) []record {
	var out []record
	count := 0
	for _, r := range records {
		if r.Role != roleNotice {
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
