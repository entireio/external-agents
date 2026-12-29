//go:build e2e

package pipeline

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// cloudAPI stands in for Devin's API. It follows
// https://docs.devin.ai/v3-openapi.json and has never been compared with the real one.
type cloudAPI struct {
	key      string
	sessions []map[string]any
	messages map[string][]map[string]any

	mu    sync.Mutex
	asked []string // method and path
}

func (a *cloudAPI) add(id, status, pullRequest string, messages ...map[string]any) {
	prs := []map[string]any{}
	if pullRequest != "" {
		prs = append(prs, map[string]any{"pr_url": pullRequest, "pr_state": "open"})
	}
	a.sessions = append(a.sessions, map[string]any{
		"session_id": id, "url": "https://app.devin.ai/sessions/" + id, "status": status, "title": "Title of " + id,
		"org_id": "org-1", "created_at": 1798333916, "updated_at": 1798333916, "pull_requests": prs,
	})
	a.messages[id] = messages
}

func said(event, source, who, text string) map[string]any {
	return map[string]any{"event_id": event, "source": source, "message": text, "created_at": 1798333916, "user_id": who}
}

// ServeHTTP gives one item a page, so that a client that stops early is noticed.
func (a *cloudAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	a.asked = append(a.asked, r.Method+" "+r.URL.Path)
	a.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+a.key {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	const list = "/v3/organizations/org-1/sessions"
	items := []map[string]any{}
	if query := r.URL.Query(); r.URL.Path == list {
		for _, s := range a.sessions {
			if query.Get("repo_names") == "acme/app" && (!query.Has("session_ids") || slices.Contains(query["session_ids"], fmt.Sprint(s["session_id"]))) {
				items = append(items, s)
			}
		}
	} else {
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, list+"/"), "/messages")
		items = append(items, a.messages[id]...)
	}
	at, _ := strconv.Atoi(r.URL.Query().Get("after"))
	page := map[string]any{"items": items[min(at, len(items)):min(at+1, len(items))], "has_next_page": at+1 < len(items)}
	if at+1 < len(items) {
		page["end_cursor"] = strconv.Itoa(at + 1)
	}
	_ = json.NewEncoder(w).Encode(page)
}

func TestPipeline_ImportFromTheCloud(t *testing.T) {
	t.Parallel()
	api := &cloudAPI{key: "cog_" + "PIPELINE", messages: map[string][]map[string]any{}}
	secret := "ghp_" + "aB3dE6gH9jK2mN5pQ8sT1vW4xY7zA0cD3fG6"
	const here, elsewhere = "https://git.example.invalid/acme/app/pull/1", "https://git.example.invalid/acme/other/pull/1"
	api.add("devin-done", "exit", here,
		said("e1", "user", "pat", "FIRST-PROMPT "+secret), said("e2", "devin", "", "FIRST-REPLY"),
		said("e3", "user", "sam", "SECOND-PROMPT"), said("e4", "devin", "", "SECOND-REPLY"))
	api.add("devin-elsewhere", "exit", elsewhere, said("e1", "user", "pat", "ELSEWHERE-PROMPT"))
	api.add("devin-running", "running", "", said("e1", "user", "pat", "RUNNING-PROMPT"))
	api.add("devin-hooked", "exit", "", said("e1", "user", "pat", "AGAIN-PROMPT"))
	server := httptest.NewServer(api)
	defer server.Close()

	// The API's address can only be replaced when the agent is linked.
	w := newWorld(t)
	bin := filepath.Join(w.root, "bin")
	build := exec.Command("go", "build", "-ldflags", "-X github.com/entireio/external-agents/agents/entire-agent-devin/internal/devin.cloudAPI="+server.URL,
		"-o", filepath.Join(bin, "entire-agent-devin"+exe), "./cmd/entire-agent-devin")
	build.Dir = agentDir
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	w.env = append(w.env, "PATH="+bin+string(os.PathListSeparator)+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"DEVIN_API_KEY="+api.key, "DEVIN_ORG_ID=org-1")
	w.git("remote", "add", "origin", "https://git.example.invalid/acme/app.git")

	hooked := w.session("hooked") // hooks may report the ID without the API's prefix
	must(t, hooked.Start("startup"))
	turn(t, hooked, "HOOKED-PROMPT", "h.txt", "HOOKED-REPLY")
	w.commit("captured")
	before := w.saved()

	list := w.entire("import", "devin", "--cloud")
	wantIn(t, "list", list, "sessions of acme/app", "devin-done", "Title of devin-done", "Nothing was imported")
	wantNotIn(t, "list", list, "devin-elsewhere", "devin-running")
	if slices.ContainsFunc(api.asked, func(s string) bool { return strings.HasSuffix(s, "/messages") }) {
		t.Errorf("listing read conversations: %v", api.asked)
	}
	command := []string{"import", "devin", "--cloud", "--session"}
	out, err := w.try(w.repo, filepath.Join(binDir, "entire"), append(command, "devin-done")...)
	if err == nil {
		t.Errorf("imported without a yes:\n%s", out)
	}
	wantIn(t, "question", out, "at least 2 different people", "git.example.invalid/acme/app.git", "--force")
	for _, id := range []string{"devin-elsewhere", "devin-running", "devin-hooked", "devin-unknown"} {
		if out, err := w.try(w.repo, filepath.Join(binDir, "entire"), append(command, id, "--force")...); err == nil {
			t.Errorf("imported %s:\n%s", id, out)
		}
	}
	if w.saved() != before {
		t.Error("something was saved before a session was agreed to")
	}

	wantIn(t, "import", w.entire(append(command, "devin-done", "--force")...), "Imported 2 turn(s) from 1 session(s)")
	after := w.saved()
	wantIn(t, "saved", after, "FIRST-PROMPT", "FIRST-REPLY", "SECOND-PROMPT", "SECOND-REPLY", "It is incomplete")
	wantNotIn(t, "saved", after, "ELSEWHERE-", "RUNNING-", "AGAIN-", secret, api.key)
	wantIn(t, "second import", w.entire(append(command, "devin-done", "--force")...), "Imported 0 turn(s)")
	api.messages["devin-done"] = append(api.messages["devin-done"], said("e5", "devin", "", "LATER-REPLY"))
	wantIn(t, "import after another reply", w.entire(append(command, "devin-done", "--force")...), "Imported 1 turn(s)")
	wantIn(t, "saved", w.saved(), "LATER-REPLY")

	for _, asked := range api.asked {
		if !strings.HasPrefix(asked, "GET ") {
			t.Errorf("the API was sent %s", asked)
		}
	}
	if left, err := w.try(w.root, "grep", "-rl", api.key, "."); err == nil {
		t.Errorf("the key is still in:\n%s", left)
	}
}
