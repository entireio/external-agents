package devin

import "time"

// A turn can occupy nonadjacent lines. Only a start or Stop establishes a
// boundary. A tool logged without the session lock may precede either.
type recordedTurn struct {
	boundary    int
	prompt      bool
	first, last time.Time
}

// All readers use the same grouping, including after a transcript is
// cleared into its index, or a store-backed session switches to hooks.
type turnHistory struct {
	hooks  map[string]*recordedTurn
	lines  []*recordedTurn
	latest time.Time
}

func groupTurns(records []record) turnHistory {
	h := turnHistory{hooks: make(map[string]*recordedTurn), lines: make([]*recordedTurn, len(records))}
	store := &recordedTurn{boundary: -1}
	for i, r := range records {
		t := store
		if key := r.HookTurn; key != "" {
			t = h.hooks[key]
			if t == nil {
				t = &recordedTurn{boundary: -1}
				h.hooks[key] = t
			}
			if r.ID == hookNoticePrefix+key {
				t.boundary = i
			}
			t.prompt = t.prompt || r.isHookPrompt()
		} else if r.Role == roleUser {
			store = &recordedTurn{boundary: i, prompt: true}
			t = store
		}
		h.lines[i] = t
		if r.Timestamp == "" {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, r.Timestamp)
		if err != nil {
			continue
		}
		if t.first.IsZero() || at.Before(t.first) {
			t.first = at
		}
		if at.After(t.last) {
			t.last = at
		}
		if at.After(h.latest) {
			h.latest = at
		}
	}
	return h
}

// A tool-started turn has its notice just before Entire takes its offset.
// A late prompt for that turn is still in scope until the next boundary.
func (h turnHistory) prompts(records []record, offset int) []string {
	prompts := []string{}
	var current *recordedTurn
	for i, r := range records {
		t := h.lines[i]
		if t.boundary == i {
			current = t
		}
		if i < offset || r.Role != roleUser || r.Synthetic || r.Text == "" {
			continue
		}
		if t.boundary >= 0 && t.boundary < offset && current != t {
			continue
		}
		prompts = append(prompts, r.Text)
	}
	return prompts
}

// Store messages have no hook IDs. Keep just the hashes displaced from
// the live turn that the transcript cannot identify. The same one-day
// lifetime as the former claim files bounds sessions without SessionEnd.
func (t *turn) remember(id string) {
	if id == "" {
		return
	}
	if t.Recent == nil {
		t.Recent = make(map[string]int64)
	}
	t.Recent[hashText(id)] = time.Now().Unix()
}

func (h turnHistory) displaced(t *turn) map[string]int64 {
	if t == nil {
		return nil
	}
	t.remember(t.PromptID)
	t.remember(t.EndID)
	for key, when := range t.Recent {
		if h.hooks[key] != nil || olderThan(time.Unix(when, 0), unsavedTranscriptAge) {
			delete(t.Recent, key)
		}
	}
	return t.Recent
}

// Look up an ID in the live turn, then in the transcript, including its
// cleared index. Only store-backed or not-yet-persisted IDs need Recent.
func (h turnHistory) lookup(t *turn, id string) (known, hasPrompt bool) {
	if id == "" {
		return false, false
	}
	if t != nil && t.Open && t.PromptID == id {
		return true, t.Prompt != ""
	}
	key := hashText(id)
	if g := h.hooks[key]; g != nil {
		if g.prompt || g.boundary >= 0 {
			return true, g.prompt
		}
		// A tool alone is evidence of a previous turn only if it
		// predates the current one.
		if t != nil && !g.first.IsZero() {
			start, _ := time.Parse(time.RFC3339Nano, t.Started)
			if start.After(g.first) {
				return true, false
			}
		}
	}
	if t == nil {
		return false, false
	}
	when, recent := t.Recent[key]
	known = id == t.PromptID || id == t.EndID || recent && !olderThan(time.Unix(when, 0), unsavedTranscriptAge)
	return known, known
}
