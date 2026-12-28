package devin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/entireio/external-agents/agents/entire-agent-devin/internal/protocol"
)

const testKey = "cog_TESTKEY"

// cloudServer stands in for Devin's API, as its documentation describes it.
type cloudServer struct {
	sessions map[string]map[string]any // by ID, in the repository acme/app
	messages map[string][]map[string]any
	pageSize int
	handle   func(w http.ResponseWriter, r *http.Request) bool // true if it answered
	requests []*http.Request
}

func newCloud(t *testing.T) (*cloudServer, *capture) {
	t.Helper()
	dataDir(t)
	c := newRepo(t)
	git(t, c.repo, "remote", "add", "origin", "https://user:SECRET@github.com/acme/app.git")
	s := &cloudServer{sessions: map[string]map[string]any{}, messages: map[string][]map[string]any{}, pageSize: 100}
	server := httptest.NewServer(s)
	t.Cleanup(server.Close)
	api, wait := cloudAPI, cloudRetryWait
	t.Cleanup(func() { cloudAPI, cloudRetryWait = api, wait })
	cloudAPI, cloudRetryWait = server.URL, time.Millisecond
	t.Setenv("DEVIN_API_KEY", testKey)
	t.Setenv("DEVIN_ORG_ID", "org-1")
	return s, c
}

func (s *cloudServer) add(id string, prs []string, messages ...map[string]any) map[string]any {
	pulls := []map[string]any{}
	for _, pr := range prs {
		pulls = append(pulls, map[string]any{"pr_url": pr, "pr_state": "open"})
	}
	s.sessions[id] = map[string]any{
		"session_id": id, "url": "https://app.devin.ai/sessions/" + id, "status": "exit", "title": "T-" + id,
		"org_id": "org-1", "created_at": 1798333916, "updated_at": 1798333916, "tags": []string{}, "pull_requests": pulls,
	}
	s.messages[id] = messages
	return s.sessions[id]
}

func cloudMsg(id, source, text, person string) map[string]any {
	return map[string]any{"event_id": id, "source": source, "message": text, "created_at": 1798333916, "username": "NAME-" + person, "user_id": person, "origin": nil}
}

func (s *cloudServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.requests = append(s.requests, r)
	if s.handle != nil && s.handle(w, r) {
		return
	}
	if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer "+testKey {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	path, ok := strings.CutPrefix(r.URL.Path, "/v3/organizations/org-1/sessions")
	query := r.URL.Query()
	items := []any{}
	switch {
	case ok && path == "":
		if query.Get("repo_names") != "acme/app" {
			break
		}
		for _, id := range []string{"devin-a", "devin-b", "devin-c", "devin-d", "devin-e"} {
			if session := s.sessions[id]; session != nil && (!query.Has("session_ids") || query.Get("session_ids") == id) {
				items = append(items, session)
			}
		}
	case ok:
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/messages")
		for _, m := range s.messages[id] {
			items = append(items, m)
		}
	default:
		w.WriteHeader(http.StatusNotFound)
		return
	}
	start := 0
	_, _ = fmt.Sscan(query.Get("after"), &start)
	end := min(start+s.pageSize, len(items))
	_ = json.NewEncoder(w).Encode(map[string]any{"items": items[start:end], "has_next_page": end < len(items), "end_cursor": strconv.Itoa(end)})
}

func importCloud(t *testing.T, ids ...string) (protocol.ImportSessionsResponse, string, error) {
	t.Helper()
	dir := t.TempDir()
	if key, ok := os.LookupEnv("DEVIN_API_KEY"); ok {
		defer os.Setenv("DEVIN_API_KEY", key) //nolint:usetesting // the import removes it, and a test may import again
	}
	resp, err := New().ImportSessions(protocol.ImportSessionsRequest{Since: time.Unix(1798000000, 0), SessionIDs: ids, OutputDir: dir, Cloud: true})
	if err != nil && strings.Contains(err.Error(), testKey) {
		t.Errorf("the key is in an error: %v", err)
	}
	return resp, dir, err
}

func TestImportCloud_WithoutNamesOnlyLists(t *testing.T) {
	s, _ := newCloud(t)
	s.add("devin-a", nil, cloudMsg("1", "user", "ask", "p"))
	s.add("devin-b", []string{"https://github.com/acme/other/pull/1"})
	s.add("devin-c", nil)["status"] = "running"
	resp, dir, err := importCloud(t)
	if err != nil {
		t.Fatal(err)
	}
	want := protocol.ImportSessionsResponse{
		Repository: "acme/app",
		Sessions:   []protocol.ImportedSession{},
		LeftOut:    []protocol.LeftOutSession{{SessionID: "devin-b", Reason: cloudOtherPR}, {SessionID: "devin-c", Reason: cloudStillActive}},
		Available:  []protocol.AvailableSession{{SessionID: "devin-a", Title: "T-devin-a", UpdatedAt: "2026-12-27T01:11:56Z"}},
	}
	if !reflect.DeepEqual(resp, want) {
		t.Errorf("resp = %+v", resp)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 || len(s.requests) != 1 {
		t.Errorf("wrote %v after %d requests", entries, len(s.requests))
	}
	if got := s.requests[0].URL.Query().Get("updated_after"); got != "1798000000" {
		t.Errorf("updated_after = %q", got)
	}
}

func TestImportCloud_ByName(t *testing.T) {
	s, c := newCloud(t)
	s.pageSize = 2
	s.add("devin-a", []string{"https://github.com/Acme/app/pull/7"},
		cloudMsg("0", "devin", "HELLO", ""), cloudMsg("1", "user", "ONE", "p1"), cloudMsg("2", "devin", "R1", ""),
		cloudMsg("2", "devin", "R1", ""), cloudMsg("3", "user", "TWO", "p2"), cloudMsg("", "devin", "R2", ""))
	s.add("devin-b", nil, cloudMsg("1", "user", "ONE", "p1"))
	s.add("devin-c", []string{"https://github.com/acme/app/pull/7", "https://github.com/acme/app-two/pull/7"}, cloudMsg("1", "user", "AWAY", "p9"))
	s.add("devin-d", nil, cloudMsg("1", "devin", "ALONE", ""))
	s.add("devin-e", nil, cloudMsg("1", "user", "HOOKED", "p8"))
	c.hook(HookNameUserPromptSubmit, "e", "HOOKED")

	resp, dir, err := importCloud(t, "devin-a", "devin-a", "devin-b", "devin-c", "devin-d", "devin-e", "devin-x", "../devin-a", "a", "devin-a/../b")
	if err != nil {
		t.Fatal(err)
	}
	unusual := "has an ID that is not devin- and letters, digits or dashes"
	if want := map[string]string{"devin-c": cloudOtherPR, "devin-d": cloudNoPrompt, "devin-e": alreadyKnown, "devin-x": cloudNotHere,
		"../devin-a": unusual, "a": unusual, "devin-a/../b": unusual}; !reflect.DeepEqual(reasons(resp), want) {
		t.Errorf("left out %v, want %v", reasons(resp), want)
	}
	if len(resp.Sessions) != 2 || resp.People != 2 {
		t.Fatalf("resp = %+v", resp)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Errorf("files: %v", entries)
	}
	got := resp.Sessions[0]
	data := readString(t, got.SessionFile)
	wantText(t, data, []string{"HELLO", "ONE", "R1", "TWO", "R2", "[Entire] This session was imported from Devin's cloud", "incomplete"}, []string{"NAME-", "p1", "p2", "T-devin-a"})
	if strings.Count(data, "R1") != 1 {
		t.Errorf("a message was saved twice:\n%s", data)
	}
	if len(got.Turns) != 2 || got.Turns[0].ID != "1/2" || got.Turns[0].LineStart != 1 || got.Turns[0].LineEnd != 3 || got.Turns[1].Prompt != "TWO" ||
		got.Turns[1].LineEnd != strings.Count(data, "\n") || got.Turns[0].CreatedAt != "2026-12-27T01:11:56Z" {
		t.Errorf("turns = %+v", got.Turns)
	}
	if left := c.copies("R1"); len(left) != 0 {
		t.Errorf("raw content in the repository: %v", left)
	}
}

// A turn keeps its ID until it grows. Then it has to be imported again.
func TestImportCloud_LastTurnGrew(t *testing.T) {
	s, _ := newCloud(t)
	turnIDs := func(messages ...map[string]any) (ids []string) {
		s.add("devin-a", nil, messages...)
		resp, _, err := importCloud(t, "devin-a")
		if err != nil || len(resp.Sessions) != 1 {
			t.Fatalf("resp = %+v, %v", resp, err)
		}
		for _, turn := range resp.Sessions[0].Turns {
			ids = append(ids, turn.ID)
		}
		return ids
	}
	one, reply, more, two := cloudMsg("1", "user", "ONE", "p"), cloudMsg("2", "devin", "R", ""), cloudMsg("3", "devin", "MORE", ""), cloudMsg("4", "user", "TWO", "p")
	for _, tc := range []struct {
		messages []map[string]any
		want     []string
	}{
		{[]map[string]any{one}, []string{"1/1"}},
		{[]map[string]any{one, reply}, []string{"1/2"}},
		{[]map[string]any{one, reply, two}, []string{"1/2", "4/4"}},
		{[]map[string]any{one, reply, more, two}, []string{"1/3", "4/4"}},
	} {
		if got := turnIDs(tc.messages...); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("turns = %v, want %v", got, tc.want)
		}
	}
}

func TestImportCloud_KnownWithoutEvents(t *testing.T) {
	s, _ := newCloud(t)
	s.add("devin-a", nil, cloudMsg("1", "user", "ONE", "p"))
	ref, err := sessionRefForID("a")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, ref, `{"id":"1","role":"user","text":"ONE"}`+"\n")
	if resp, _, err := importCloud(t, "devin-a"); err != nil || reasons(resp)["devin-a"] != alreadyKnown {
		t.Errorf("resp = %+v, %v", resp, err)
	}
}

// A Git hook sets GIT_DIR, perhaps to another repository.
func TestImportCloud_IgnoresGitDir(t *testing.T) {
	newCloud(t)
	other := t.TempDir()
	git(t, other, "init", "-q")
	git(t, other, "remote", "add", "origin", "https://github.com/acme/other.git")
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	if resp, _, err := importCloud(t); err != nil || resp.Repository != "acme/app" {
		t.Errorf("resp = %+v, %v", resp, err)
	}
}

// Messages without a user count as one person, not as one each.
func TestImportCloud_UnnamedPeople(t *testing.T) {
	s, _ := newCloud(t)
	one, two := cloudMsg("1", "user", "ONE", ""), cloudMsg("2", "user", "TWO", "")
	one["username"], two["username"] = "", nil
	s.add("devin-a", nil, one, two)
	if resp, _, err := importCloud(t, "devin-a"); err != nil || resp.People != 1 {
		t.Errorf("resp = %+v, %v", resp, err)
	}
}

// Git may run other programs, so it must not get the key.
func TestImportCloud_GitHasNoKey(t *testing.T) {
	s, _ := newCloud(t)
	s.add("devin-a", nil, cloudMsg("1", "user", "ONE", "p"))
	real, err := exec.LookPath("git")
	if err != nil || runtime.GOOS == "windows" {
		t.Skip("needs git and sh")
	}
	bin, seen := t.TempDir(), filepath.Join(t.TempDir(), "seen")
	script := "#!/bin/sh\necho \"key=$DEVIN_API_KEY\" >>'" + seen + "'\nexec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if _, _, err := importCloud(t, "devin-a"); err != nil {
		t.Fatal(err)
	}
	if got := readString(t, seen); !strings.Contains(got, "key=\n") || strings.Contains(got, testKey) {
		t.Errorf("git had %q", got)
	}
}

// Part of a session must not pass for all of it.
func TestImportCloud_FailsAsAWhole(t *testing.T) {
	elsewhere := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("followed a redirect, with authorization %q", r.Header.Get("Authorization"))
	}))
	defer elsewhere.Close()
	status := func(code int) func(http.ResponseWriter, *http.Request) bool {
		return func(w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(code)
			_, _ = w.Write([]byte("SERVER-TEXT"))
			return true
		}
	}
	body := func(text string) func(http.ResponseWriter, *http.Request) bool {
		return func(w http.ResponseWriter, _ *http.Request) bool { _, _ = w.Write([]byte(text)); return true }
	}
	for name, tc := range map[string]struct {
		handle func(http.ResponseWriter, *http.Request) bool
		want   string
		tries  int
	}{
		"key":         {status(401), "refused DEVIN_API_KEY", 1},
		"permission":  {status(403), "ViewOrgSessions", 1},
		"not found":   {status(404), "status 404", 1},
		"busy":        {status(429), "too many requests", cloudTries},
		"down":        {status(503), "status 503", cloudTries},
		"not JSON":    {body("SERVER-TEXT"), "not documented", 1},
		"other shape": {body(`{"error":"SERVER-TEXT"}`), "not documented", 1},
		"no cursor":   {body(`{"items":[],"has_next_page":true}`), "not where", 1},
		"same cursor": {body(`{"items":[],"has_next_page":true,"end_cursor":"x"}`), "not where", 2},
		"cut off": {func(w http.ResponseWriter, _ *http.Request) bool {
			w.Header().Set("Content-Length", "100")
			_, _ = w.Write([]byte(`{"items":[`))
			return true
		}, "broke off", cloudTries},
		"redirect": {func(w http.ResponseWriter, r *http.Request) bool {
			http.Redirect(w, r, elsewhere.URL, http.StatusFound)
			return true
		}, "status 302", 1},
		"own domain": {body(`{"items":[{"session_id":"devin-a","url":"https://acme.devin.example/sessions/a","status":"exit"}]}`), "domain of its own", 1},
		"odd ID":     {body(`{"items":[{"session_id":"../a","url":"https://app.devin.ai/sessions/a","status":"exit"}]}`), "not documented", 1},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := newCloud(t)
			s.handle = tc.handle
			resp, _, err := importCloud(t, "devin-a")
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "SERVER-TEXT") {
				t.Errorf("err = %v, want %q; resp = %+v", err, tc.want, resp)
			}
			if len(s.requests) != tc.tries {
				t.Errorf("%d requests, want %d", len(s.requests), tc.tries)
			}
		})
	}

	t.Run("second page", func(t *testing.T) {
		s, _ := newCloud(t)
		s.pageSize = 1
		s.add("devin-a", nil, cloudMsg("1", "user", "ONE", "p"), cloudMsg("2", "devin", "R", ""))
		s.handle = func(w http.ResponseWriter, r *http.Request) bool {
			return strings.HasSuffix(r.URL.Path, "/messages") && r.URL.Query().Has("after") && status(500)(w, r)
		}
		if _, dir, err := importCloud(t, "devin-a"); err == nil {
			t.Error("part of a session was imported")
		} else if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Errorf("wrote %v", entries)
		}
	})
	t.Run("one ID for two messages", func(t *testing.T) {
		s, _ := newCloud(t)
		s.add("devin-a", nil, cloudMsg("1", "user", "ONE", "p"), cloudMsg("2", "devin", "R", ""), cloudMsg("2", "devin", "OTHER", ""))
		if _, dir, err := importCloud(t, "devin-a"); err == nil || !strings.Contains(err.Error(), "same ID") {
			t.Errorf("err = %v", err)
		} else if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Errorf("wrote %v", entries)
		}
	})
	t.Run("filter ignored", func(t *testing.T) {
		s, _ := newCloud(t)
		s.handle = body(`{"items":[{"session_id":"devin-b","url":"https://app.devin.ai/sessions/b","status":"exit"}]}`)
		if resp, _, err := importCloud(t, "devin-a"); err != nil || reasons(resp)["devin-a"] != cloudNotHere {
			t.Errorf("resp = %+v, %v", resp, err)
		}
	})
	t.Run("not reachable", func(t *testing.T) {
		newCloud(t)
		cloudAPI = "http://127.0.0.1:1"
		if _, _, err := importCloud(t, "devin-a"); err == nil || !strings.Contains(err.Error(), "could not be reached") || strings.Contains(err.Error(), "org-1") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("busy once", func(t *testing.T) {
		s, _ := newCloud(t)
		s.add("devin-a", nil, cloudMsg("1", "user", "ONE", "p"))
		var asked time.Time
		s.handle = func(w http.ResponseWriter, r *http.Request) bool {
			if len(s.requests) == 1 {
				asked = time.Now()
				w.Header().Set("Retry-After", "1")
				return status(429)(w, r)
			}
			if time.Since(asked) < time.Second {
				t.Error("asked again before the server said")
			}
			return false
		}
		if resp, _, err := importCloud(t, "devin-a"); err != nil || len(resp.Sessions) != 1 {
			t.Errorf("resp = %+v, %v", resp, err)
		}
	})
}

func TestImportCloud_TooMuch(t *testing.T) {
	s, _ := newCloud(t)
	page := `{"items":[{"event_id":"x","message":"` + strings.Repeat("a", cloudMaxBytes/4) + `"}],"has_next_page":true,"end_cursor":"%d"}`
	s.add("devin-a", nil)
	s.handle = func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/messages") {
			_, _ = fmt.Fprintf(w, page, len(s.requests))
			return true
		}
		return false
	}
	if _, _, err := importCloud(t, "devin-a"); err == nil || !strings.Contains(err.Error(), "more than can be imported") {
		t.Errorf("err = %v", err)
	}
	if len(s.requests) != 5 {
		t.Errorf("%d requests", len(s.requests))
	}
}

func TestImportCloud_Settings(t *testing.T) {
	s, c := newCloud(t)
	for name, tc := range map[string]struct{ key, org, want string }{
		"no key":        {"", "org-1", "set DEVIN_API_KEY"},
		"no org":        {testKey, "", "DEVIN_ORG_ID"},
		"older key":     {"apk_1", "org-1", "starts with cog_"},
		"line break":    {testKey + "\r\nX: y", "org-1", "starts with cog_"},
		"org is a path": {testKey, "org-1/../org-2", "starts with org-"},
	} {
		t.Setenv("DEVIN_API_KEY", tc.key)
		t.Setenv("DEVIN_ORG_ID", tc.org)
		if _, _, err := importCloud(t); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	t.Setenv("DEVIN_API_KEY", testKey)
	t.Setenv("DEVIN_ORG_ID", "org-1")
	for _, remote := range []string{"", "/srv/app.git", "entire://et/acme/app", "https://user:SECRET@github.com/app"} {
		git(t, c.repo, "remote", "remove", "origin")
		if remote != "" {
			git(t, c.repo, "remote", "add", "origin", remote)
		} else {
			git(t, c.repo, "remote", "add", "origin", "x")
			git(t, c.repo, "remote", "remove", "origin")
			git(t, c.repo, "remote", "add", "other", "https://github.com/acme/app")
		}
		if _, _, err := importCloud(t); err == nil || !strings.Contains(err.Error(), `"origin"`) || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("remote %q: err = %v", remote, err)
		}
		if remote == "" {
			git(t, c.repo, "remote", "rename", "other", "origin")
		}
	}
	if len(s.requests) != 0 {
		t.Errorf("asked the server %d times", len(s.requests))
	}
}

func TestGitRepo(t *testing.T) {
	for remote, want := range map[string]gitRepo{
		"https://github.com/acme/app.git":           {"github.com", "acme/app"},
		"https://u:p@github.com/acme/app/":          {"github.com", "acme/app"},
		"git@github.com:acme/app.git":               {"github.com", "acme/app"},
		"ssh://git@gitlab.example.com:22/a/b/c.git": {"gitlab.example.com", "a/b/c"},
		"/srv/acme/app":                             {},
		"C:/acme/app":                               {},
		"file:///srv/acme/app":                      {},
		"entire://et.example.com/acme/app":          {},
		"https://github.com/acme/../app":            {},
	} {
		if got, ok := parseRemote(remote); ok != (want != gitRepo{}) || ok && got != want {
			t.Errorf("parseRemote(%q) = %+v, %t", remote, got, ok)
		}
	}
	repo := gitRepo{"github.com", "acme/app"}
	for address, want := range map[string]bool{
		"https://github.com/acme/app/pull/1":                    true,
		"https://GitHub.com/Acme/App/pull/1":                    true,
		"https://github.com/acme/app-two/pull/1":                false,
		"https://github.com/acme/app/two/pull/1":                false,
		"https://github.com/x/acme/app/pull/1":                  false,
		"https://github.com.example.com/acme/app/pull/1":        false,
		"https://gitlab.com/acme/app/pull/1":                    false,
		"https://github.com/other/x/pull/1/acme/app/pull/1":     false,
		"https://github.com/acme/app/pull/1?x=/acme/app/pull/2": true,
		"https://github.com/acme%2Fapp/pull/1":                  false,
		"http://github.com/acme/app/pull/1":                     false,
		"https://github.com/acme/app":                           false,
		"":                                                      false,
	} {
		if got := repo.hasPullRequest(address); got != want {
			t.Errorf("hasPullRequest(%q) = %t", address, got)
		}
	}
	if group := (gitRepo{"gitlab.com", "a/b/c"}); !group.hasPullRequest("https://gitlab.com/a/b/c/-/merge_requests/4") {
		t.Error("a merge request in a subgroup is not recognized")
	}
}

func TestCloudTime(t *testing.T) {
	for at, want := range map[int64]string{0: "", 1798333916: "2026-12-27T01:11:56Z", 1798333916678: "2026-12-27T01:11:56.678Z"} {
		if got := cloudTime(at); got != want {
			t.Errorf("cloudTime(%d) = %q, want %q", at, got, want)
		}
	}
}

// Without the word "cloud" nothing goes over the network.
func TestImportCloud_OnlyWhenAsked(t *testing.T) {
	s, _ := newCloud(t)
	s.add("devin-a", nil, cloudMsg("1", "user", "ONE", "p"))
	importAll(t)
	importAll(t, "devin-a")
	if len(s.requests) != 0 {
		t.Errorf("asked the server %d times", len(s.requests))
	}
}
