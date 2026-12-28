package devin

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// entire stands in for the parts of Entire's CLI that decide whether hook events
// survive: its copy at the end of a turn, its checkpoints, and its session state.
type entire struct {
	*capture
	rng      *rand.Rand
	sessions map[string]*entireSession
	log      []string
	events   int
}

type entireSession struct {
	id, ref     string
	delivered   []string // markers, one in each event
	expired     []string // the same, for events more than a day old
	checkpoints []string // the full transcript in each
	state       entireState
	stored      string // Entire's copy
	promptID    string
	open        bool
	lines       []string // the IDs last seen in the transcript
}

func (e *entire) logf(format string, args ...any) {
	e.log = append(e.log, fmt.Sprintf(format, args...))
}

// marker returns text that is in one event only.
func (e *entire) marker(s *entireSession) string {
	e.events++
	m := fmt.Sprintf("event-%d.", e.events)
	s.delivered = append(s.delivered, m)
	return m
}

// deliver runs a hook, sometimes twice, as when it is installed twice. It reports
// whether Entire got a lifecycle event.
func (e *entire) deliver(verb, payload string) (reported bool) {
	e.t.Helper()
	for range 1 + e.rng.IntN(3)/2 {
		event, err := New().ParseHook(verb, []byte(payload))
		if err != nil {
			e.t.Fatalf("%s: %v\n%s", verb, err, strings.Join(e.log, "\n"))
		}
		reported = reported || event != nil
	}
	return reported
}

func (e *entire) start(s *entireSession) {
	e.logf("%s starts", s.id)
	e.deliver(HookNameSessionStart, fmt.Sprintf(`{"session_id":%q}`, s.id))
}

func (e *entire) promptIn(s *entireSession) {
	s.promptID = "prompt-" + strconv.Itoa(e.events)
	m := e.marker(s)
	e.logf("%s is prompted: %s", s.id, m)
	e.deliver(HookNameUserPromptSubmit, fmt.Sprintf(`{"session_id":%q,"prompt_id":%q,"prompt":%q}`, s.id, s.promptID, m))
	s.open, s.state.TurnCheckpointIDs = true, nil
	e.saveState(s)
}

func (e *entire) tool(s *entireSession) {
	m := e.marker(s)
	e.logf("%s runs a tool: %s", s.id, m)
	e.deliver(HookNamePostToolUse, toolPayload(s.id, s.promptID, "exec", fmt.Sprintf(`{"command":"%d"}`, e.events), fmt.Sprintf(`{"success":true,"output":%q}`, m)))
}

func (e *entire) stopIn(s *entireSession) {
	m := e.marker(s)
	e.logf("%s stops: %s", s.id, m)
	if !e.deliver(HookNameStop, stopPayload(s.id, s.promptID, m)) {
		e.t.Fatalf("the end of a turn was not reported\n%s", strings.Join(e.log, "\n"))
	}
	s.open = false
	s.stored = e.prepare(s)
	e.saveStoredCopy(s.id, s.stored)
	if n := len(s.state.TurnCheckpointIDs); n > 0 {
		for i := range s.checkpoints[len(s.checkpoints)-n:] {
			s.checkpoints[len(s.checkpoints)-n+i] = s.stored
		}
		s.state.TurnCheckpointIDs = nil
		if s.state.CheckpointTranscriptStart > 0 {
			s.state.CheckpointTranscriptStart = strings.Count(s.stored, "\n")
		}
	}
	e.saveState(s)
}

func (e *entire) end(s *entireSession) {
	e.logf("%s ends", s.id)
	e.deliver(HookNameSessionEnd, fmt.Sprintf(`{"session_id":%q}`, s.id))
	s.open = false
}

func (e *entire) commit(s *entireSession) {
	content := s.stored
	if s.open || content == "" || e.rng.IntN(2) == 0 {
		content = e.prepare(s)
	}
	if content == "" {
		return
	}
	e.logf("%s is committed", s.id)
	s.checkpoints = append(s.checkpoints, content)
	s.state.CheckpointTranscriptSize, s.state.CheckpointTranscriptStart = int64(len(content)), strings.Count(content, "\n")
	if s.open {
		s.state.TurnCheckpointIDs = append(s.state.TurnCheckpointIDs, strconv.Itoa(len(s.checkpoints)))
	}
	if e.rng.IntN(4) == 0 { // other files are left to commit
		e.logf("  in part")
		s.state.CheckpointTranscriptSize, s.state.CheckpointTranscriptStart = 0, 0
	}
	s.stored = ""
	if err := os.RemoveAll(filepath.Join(e.repo, ".entire", "metadata", s.id)); err != nil {
		e.t.Fatal(err)
	}
	e.saveState(s)
}

// nextDay makes everything so far a day old. Whether a checkpoint has it or not,
// it may go now, and is gone after the next prompt.
func (e *entire) nextDay(all []*entireSession) {
	e.logf("a day passes")
	for _, s := range all {
		backdate(e.t, s.ref, 25*time.Hour)
		s.expired = append(s.expired, s.delivered...)
		s.delivered = nil
	}
	for _, s := range all {
		e.promptIn(s)
	}
	for _, s := range all {
		for _, m := range s.expired {
			if left := e.copies(m); len(left) != 0 {
				e.t.Fatalf("%s is still in %v\n%s", m, left, strings.Join(e.log, "\n"))
			}
		}
	}
}

// prepare is what Entire does before it reads a transcript.
func (e *entire) prepare(s *entireSession) string {
	_ = New().PrepareTranscript(s.ref) // fails if nothing was reported yet
	data, err := os.ReadFile(s.ref)
	if err != nil && !os.IsNotExist(err) {
		e.t.Fatal(err)
	}
	return string(data)
}

func (e *entire) saveState(s *entireSession) {
	path := filepath.Join(e.repo, ".git", "entire-sessions", s.id+".json")
	data, err := json.Marshal(s.state)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(path), 0o750)
	}
	if err == nil {
		err = os.WriteFile(path, data, 0o600)
	}
	if err != nil {
		e.t.Fatal(err)
	}
}

// check looks for every event that was delivered. Unless saved is true it may be
// in the session's own files instead of a checkpoint.
func (e *entire) check(saved bool) {
	e.t.Helper()
	fail := func(format string, args ...any) {
		e.t.Helper()
		e.t.Fatalf("%s\n%s", fmt.Sprintf(format, args...), strings.Join(e.log, "\n"))
	}
	for _, s := range e.sessions {
		transcript, _ := os.ReadFile(s.ref)
		events, err := readEvents(s.ref)
		if err != nil {
			fail("%v", err)
		}
		noted, err := json.Marshal(events)
		if err != nil {
			fail("%v", err)
		}
		texts := append([]string{string(transcript), string(noted)}, s.checkpoints...)
		for _, m := range s.delivered {
			for _, text := range texts {
				if n := strings.Count(text, m); n > 1 {
					fail("%s is there %d times", m, n)
				}
			}
			in := texts
			if saved {
				in = s.checkpoints
			}
			if !slices.ContainsFunc(in, func(text string) bool { return strings.Contains(text, m) }) {
				fail("%s of %s is lost (saved=%t)", m, s.id, saved)
			}
		}
		for _, other := range e.sessions {
			for _, m := range other.delivered {
				if other != s && strings.Contains(strings.Join(texts, ""), m) {
					fail("%s of %s is in %s", m, other.id, s.id)
				}
			}
		}
		all := strings.Join(texts, "")
		if len(s.expired) == 0 && strings.Contains(all, "missing here") || len(s.checkpoints) == 0 && strings.Contains(all, "earlier checkpoints") {
			fail("%s has a wrong notice", s.id)
		}
		records, _, err := knownRecords(s.ref)
		if err != nil {
			fail("%v", err)
		}
		var lines []string
		for _, r := range records {
			lines = append(lines, r.ID)
		}
		if len(lines) < len(s.lines) || !slices.Equal(lines[:len(s.lines)], s.lines) {
			fail("lines of %s moved:\n%q\n%q", s.id, s.lines, lines)
		}
		s.lines = lines
	}
}

// Whatever order sessions, turns and commits come in, an event that a hook has
// reported stays in its session's files until a checkpoint has it. In the cloud
// nothing else has it. Set DEVIN_HISTORIES to try more of them.
func TestHookCapture_NoHistoryLosesAnEvent(t *testing.T) {
	dataDir(t)
	histories := uint64(20)
	if n, err := strconv.ParseUint(os.Getenv("DEVIN_HISTORIES"), 10, 64); err == nil {
		histories = n
	}
	for seed := range histories {
		t.Run(strconv.FormatUint(seed, 10), func(t *testing.T) {
			e := &entire{capture: newRepo(t), rng: rand.New(rand.NewPCG(seed, 0)), sessions: map[string]*entireSession{}}
			var sessions []*entireSession
			for i := range 2 + e.rng.IntN(2) {
				s := &entireSession{id: fmt.Sprint("s", i)}
				var err error
				if s.ref, err = sessionRefForID(s.id); err != nil {
					t.Fatal(err)
				}
				e.sessions[s.id] = s
				sessions = append(sessions, s)
			}
			for range 40 {
				s := sessions[e.rng.IntN(len(sessions))]
				switch n := e.rng.IntN(41); {
				case n == 40:
					e.nextDay(sessions)
				case n < 8:
					e.start(s)
				case n < 16:
					e.promptIn(s)
				case n < 26:
					e.tool(s)
				case n < 32:
					if s.promptID != "" {
						e.stopIn(s)
					}
				case n < 36:
					e.end(s)
				default:
					for _, s := range sessions { // a commit takes in every session with changes
						if e.rng.IntN(3) > 0 {
							e.commit(s)
						}
					}
				}
				e.check(false)
			}
			for _, s := range sessions {
				e.promptIn(s)
				e.stopIn(s)
				e.commit(s)
			}
			e.check(true)
		})
	}
}
