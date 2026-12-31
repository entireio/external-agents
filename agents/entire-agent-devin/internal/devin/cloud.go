package devin

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/entireio/external-agents/agents/entire-agent-devin/internal/protocol"
)

// Everything here follows the documentation of Devin's API v3
// (https://docs.devin.ai/v3-openapi.json, read 2026-12-28). It has only run
// against a stand-in server.

// cloudAPI is fixed so that nothing in a repository or the environment can have
// the key sent elsewhere. Tests replace it here or when linking.
var cloudAPI = "https://api.devin.ai"

// cloudApp is the host in the URLs of sessions the API serves. Organizations with
// a domain of their own are not supported.
const cloudApp = "app.devin.ai"

const (
	cloudTimeout     = 9 * time.Minute // Entire allows ten
	cloudCallTimeout = time.Minute
	cloudTries       = 4
	cloudMaxWait     = 30 * time.Second
	cloudPageSize    = 200
	cloudMaxPages    = 200
	cloudMaxBytes    = 64 << 20 // of all answers for one listing or session
)

// cloudRetryWait is the first wait before asking again. It doubles each time.
var cloudRetryWait = time.Second

var (
	cloudKeyPattern = regexp.MustCompile(`^cog_[A-Za-z0-9_-]{1,500}$`)
	cloudOrgPattern = regexp.MustCompile(`^org-[A-Za-z0-9-]{1,100}$`)
	cloudIDPattern  = regexp.MustCompile(`^devin-[A-Za-z0-9][A-Za-z0-9-]{0,99}$`)
)

const cloudNotice = "This session was imported from Devin's cloud afterwards. It is incomplete: it has the conversation, but not the tool calls, changed files, model or token counts, which Devin's API does not give. What the session did in other repositories can't be seen."

// Reasons why a cloud session is left out of an import, for the user.
const (
	cloudNotHere     = "is not one that Devin lists for this repository"
	cloudOtherPR     = "has a pull request that is not in this repository"
	cloudStillActive = "is still running"
	cloudNoPrompt    = "has no message from a user"
)

type cloudSession struct {
	ID           string `json:"session_id"`
	URL          string `json:"url"`
	Status       string `json:"status"`
	Title        string `json:"title"`
	OrgID        string `json:"org_id"`
	UpdatedAt    int64  `json:"updated_at"`
	PullRequests []struct {
		URL string `json:"pr_url"`
	} `json:"pull_requests"`
}

type cloudMessage struct {
	EventID   string `json:"event_id"`
	Source    string `json:"source"`
	Message   string `json:"message"`
	CreatedAt int64  `json:"created_at"`
	Username  string `json:"username"`
	UserID    string `json:"user_id"`
}

// importCloudSessions is ImportSessions for sessions in Devin's cloud. Nothing in
// the API shows that a session stayed in one repository. So without names it
// writes nothing and lists the sessions that could be imported.
func importCloudSessions(req protocol.ImportSessionsRequest) (protocol.ImportSessionsResponse, error) {
	resp := protocol.ImportSessionsResponse{Sessions: []protocol.ImportedSession{}, LeftOut: []protocol.LeftOutSession{}}
	ctx, cancel := context.WithTimeout(context.Background(), cloudTimeout)
	defer cancel()
	api, err := newCloudClient(ctx) // before git runs, which must not get the key
	if err != nil {
		return resp, err
	}
	repo, err := originRepo()
	if err != nil {
		return resp, err
	}
	resp.Repository = repo.name // without the host, which Devin's API does not take
	leaveOut := func(id, reason string) {
		resp.LeftOut = append(resp.LeftOut, protocol.LeftOutSession{SessionID: id, Reason: reason})
	}

	if len(req.SessionIDs) == 0 {
		found, err := api.sessions(url.Values{"repo_names": {repo.name}, "updated_after": {strconv.FormatInt(req.Since.Unix(), 10)}})
		if err != nil {
			return resp, err
		}
		for _, s := range found {
			if reason := s.whyNot(repo); reason != "" {
				leaveOut(s.ID, reason)
				continue
			}
			resp.Available = append(resp.Available, protocol.AvailableSession{SessionID: s.ID, Title: s.Title, UpdatedAt: cloudTime(s.UpdatedAt)})
		}
		return resp, nil
	}

	people := map[string]bool{}
	for i, id := range req.SessionIDs {
		if slices.Contains(req.SessionIDs[:i], id) {
			continue // named twice
		}
		if !cloudIDPattern.MatchString(id) {
			leaveOut(id, "has an ID that is not devin- and letters, digits or dashes")
			continue
		}
		session, reason, err := api.importSession(id, repo, req.OutputDir, people)
		if err != nil {
			return resp, err
		}
		if reason != "" {
			leaveOut(id, reason)
			continue
		}
		resp.Sessions = append(resp.Sessions, session)
	}
	resp.People = len(people)
	return resp, nil
}

// importSession writes one session to dir and adds who wrote in it to people.
// reason is why it was left out.
func (c *cloudClient) importSession(id string, repo gitRepo, dir string, people map[string]bool) (session protocol.ImportedSession, reason string, err error) {
	for _, known := range []string{id, strings.TrimPrefix(id, "devin-")} { // hooks may report either
		ref, err := sessionRefForID(known)
		if err != nil {
			return session, "", err
		}
		if existing, _, err := knownRecords(ref); err != nil || len(existing) > 0 || hasEvents(ref) {
			return session, alreadyKnown, nil //nolint:nilerr // damaged or not, it is the hooks' record
		}
	}
	found, err := c.sessions(url.Values{"repo_names": {repo.name}, "session_ids": {id}})
	if err != nil {
		return session, "", err
	}
	at := slices.IndexFunc(found, func(s cloudSession) bool { return s.ID == id })
	if at < 0 {
		return session, cloudNotHere, nil
	}
	if reason := found[at].whyNot(repo); reason != "" {
		return session, reason, nil
	}
	messages, err := cloudList[cloudMessage](c, "/sessions/"+id+"/messages", url.Values{})
	if err != nil {
		return session, "", err
	}
	wrote := map[string]bool{}
	s := storedSession{}
	seen := map[string]cloudMessage{}
	for _, m := range messages {
		r := m.toRecord()
		if before, ok := seen[r.ID]; ok {
			if m != before {
				return session, "", errors.New("devin's API gave two different messages with the same ID")
			}
			continue
		}
		seen[r.ID] = m
		s.records = append(s.records, r)
		if r.Role == roleUser {
			wrote[cmp.Or(m.UserID, m.Username, "unknown")] = true
		}
	}
	records, turns, _ := s.importTurns(nil, true, notice("imported-cloud", cloudNotice))
	if len(turns) == 0 {
		return session, cloudNoPrompt, nil
	}
	// The last turn may have grown when the session is imported again. With its
	// last message in its ID, Entire does not take it for the one it has.
	for i := range turns {
		end := turns[i].LineEnd
		if i == len(turns)-1 {
			end-- // the notice
		}
		turns[i].ID += "/" + records[end-1].ID
	}
	path, reason, err := writeImport(dir, id, records)
	if err != nil || reason != "" {
		return session, reason, err
	}
	for person := range wrote {
		people[person] = true
	}
	return protocol.ImportedSession{SessionID: id, SessionFile: path, Turns: turns}, "", nil
}

// whyNot returns what speaks against importing the session, or "".
func (s cloudSession) whyNot(repo gitRepo) string {
	for _, pr := range s.PullRequests {
		if !repo.hasPullRequest(pr.URL) {
			return cloudOtherPR
		}
	}
	switch s.Status {
	case "exit", "error", "suspended":
		return ""
	}
	return cloudStillActive
}

func (m cloudMessage) toRecord() record {
	r := record{ID: m.EventID, Role: roleAssistant, Text: m.Message}
	if m.Source == "user" {
		r.Role, r.Text = roleUser, promptText(m.Message)
	}
	r.Timestamp = cloudTime(m.CreatedAt)
	if at, err := time.Parse(time.RFC3339Nano, r.Timestamp); err == nil {
		r.Created = at
	}
	if r.ID == "" {
		r.ID = "sha256-" + hashText(strings.Join([]string{m.Source, r.Timestamp, m.Message}, "\x00"))
	}
	return r
}

// cloudTime formats a time from the API. Its unit is not documented, so a number
// too large for seconds is taken for milliseconds.
func cloudTime(at int64) string {
	switch {
	case at <= 0:
		return ""
	case at > 1e11:
		return time.UnixMilli(at).UTC().Format(time.RFC3339Nano)
	}
	return time.Unix(at, 0).UTC().Format(time.RFC3339Nano)
}

// gitRepo is a repository on a Git host.
type gitRepo struct{ host, name string }

// originRepo returns what the remote "origin" names. Its URL may hold a password,
// so no error shows it.
func originRepo() (gitRepo, error) {
	cmd := exec.Command("git", "remote", "get-url", "origin")
	cmd.Dir = protocol.RepoRoot()
	cmd.Env = envWithoutGitDir()
	out, err := cmd.Output()
	if err != nil {
		return gitRepo{}, errors.New(`cloud sessions are found by the repository's remote "origin", and there is none`)
	}
	repo, ok := parseRemote(strings.TrimRight(string(out), "\r\n"))
	if !ok {
		return gitRepo{}, errors.New(`cloud sessions are found by the repository's remote "origin", and its URL does not name an owner and a repository on a Git host`)
	}
	return repo, nil
}

var (
	scpRemote = regexp.MustCompile(`^(?:[^/@:]+@)?([^/@:]+):([^/].*)$`)
	repoPath  = regexp.MustCompile(`^[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+)+$`)
	pullPath  = regexp.MustCompile(`^/(.+?)/(?:pull|pulls|pull-requests|merge_requests|-/merge_requests)/[0-9]+/?$`)
)

func parseRemote(remote string) (gitRepo, bool) {
	var host, path string
	if u, err := url.Parse(remote); err == nil && slices.Contains([]string{"https", "http", "ssh", "git"}, u.Scheme) {
		host, path = u.Hostname(), u.Path
	} else if m := scpRemote.FindStringSubmatch(remote); m != nil {
		host, path = m[1], m[2]
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	ok := strings.Contains(host, ".") && repoPath.MatchString(path) && !strings.Contains("/"+path+"/", "/../")
	return gitRepo{host: host, name: path}, ok
}

// hasPullRequest reports whether the pull request at address is in the
// repository. Hosts ignore case in names.
func (r gitRepo) hasPullRequest(address string) bool {
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "https" || u.RawPath != "" || !strings.EqualFold(u.Host, r.host) {
		return false
	}
	m := pullPath.FindStringSubmatch(u.Path)
	return m != nil && strings.EqualFold(m[1], r.name)
}

// cloudClient reads one organization's sessions. It only sends GET requests.
type cloudClient struct {
	ctx       context.Context //nolint:containedctx // lives for one command
	http      *http.Client
	key, base string
}

// newCloudClient takes the key out of the environment.
func newCloudClient(ctx context.Context) (*cloudClient, error) {
	key, org := os.Getenv("DEVIN_API_KEY"), os.Getenv("DEVIN_ORG_ID")
	if err := os.Unsetenv("DEVIN_API_KEY"); err != nil {
		return nil, fmt.Errorf("remove DEVIN_API_KEY from the environment: %w", err)
	}
	switch {
	case key == "" || org == "":
		return nil, errors.New("set DEVIN_API_KEY to the key of a Devin service user that may only view sessions (ViewOrgSessions), and DEVIN_ORG_ID to its organization")
	case !cloudKeyPattern.MatchString(key):
		return nil, errors.New("DEVIN_API_KEY is not a key for Devin's API v3, which starts with cog_")
	case !cloudOrgPattern.MatchString(org):
		return nil, errors.New("DEVIN_ORG_ID is not a Devin organization ID, which starts with org-")
	}
	return &cloudClient{
		ctx: ctx, key: key, base: cloudAPI + "/v3/organizations/" + org,
		http: &http.Client{
			Timeout: cloudCallTimeout,
			// The key must not go to another host.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func (c *cloudClient) sessions(query url.Values) ([]cloudSession, error) {
	found, err := cloudList[cloudSession](c, "/sessions", query)
	if err != nil {
		return nil, err
	}
	for i, s := range found {
		if u, err := url.Parse(s.URL); err != nil || u.Host != cloudApp {
			return nil, errors.New("this Devin organization has a domain of its own, which is not supported")
		}
		if !strings.HasPrefix(s.ID, "devin-") {
			found[i].ID = "devin-" + s.ID
		}
		if !cloudIDPattern.MatchString(found[i].ID) {
			return nil, errors.New("devin's API gave a session ID in a form that is not documented")
		}
	}
	return found, nil
}

// cloudList returns all pages of a list, or an error: part of a session must not
// pass for the whole.
func cloudList[T any](c *cloudClient, path string, query url.Values) ([]T, error) {
	var all []T
	query.Set("first", strconv.Itoa(cloudPageSize))
	left := int64(cloudMaxBytes)
	for range cloudMaxPages {
		data, err := c.get(path+"?"+query.Encode(), left)
		if err != nil {
			return nil, err
		}
		left -= int64(len(data))
		var page struct {
			Items       *[]T   `json:"items"`
			EndCursor   string `json:"end_cursor"`
			HasNextPage bool   `json:"has_next_page"`
		}
		if err := json.Unmarshal(data, &page); err != nil || page.Items == nil {
			return nil, errors.New("devin's API gave an answer in a form that is not documented")
		}
		all = append(all, *page.Items...)
		if !page.HasNextPage {
			return all, nil
		}
		if page.EndCursor == "" || page.EndCursor == query.Get("after") {
			return nil, errors.New("devin's API says that there is more, but not where")
		}
		query.Set("after", page.EndCursor)
	}
	return nil, errCloudTooMuch
}

var errCloudTooMuch = errors.New("devin's API gave more than can be imported at once")

// get returns the body of an answer. No error shows the server's own text, which
// could hold anything.
func (c *cloudClient) get(path string, limit int64) ([]byte, error) {
	wait := cloudRetryWait
	for try := 1; ; try++ {
		data, status, after, err := c.try(path, limit)
		again := err != nil && !errors.Is(err, errCloudTooMuch) || status == http.StatusTooManyRequests || status >= 500
		if !again || try == cloudTries {
			switch {
			case err != nil:
				return nil, err
			case status == http.StatusOK:
				return data, nil
			case status == http.StatusUnauthorized:
				return nil, errors.New("devin's API refused DEVIN_API_KEY (401). Keys of an organization with a domain of its own are not supported")
			case status == http.StatusForbidden:
				return nil, errors.New("devin's API refused access (403): the service user needs ViewOrgSessions in the organization DEVIN_ORG_ID")
			case status == http.StatusTooManyRequests:
				return nil, errors.New("devin's API has had too many requests (429), try again later")
			}
			return nil, fmt.Errorf("devin's API answered with status %d", status)
		}
		select {
		case <-c.ctx.Done():
		case <-time.After(min(max(wait, after), cloudMaxWait)):
		}
		wait *= 2
	}
}

func (c *cloudClient) try(path string, limit int64) (data []byte, status int, retryAfter time.Duration, err error) {
	req, err := http.NewRequestWithContext(c.ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return nil, 0, 0, errors.New("devin's API could not be asked")
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("devin's API could not be reached: %w", errors.Unwrap(err))
	}
	defer resp.Body.Close()
	if seconds, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && seconds > 0 {
		retryAfter = time.Duration(min(seconds, 3600)) * time.Second
	}
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, retryAfter, nil
	}
	data, err = io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, 0, 0, errors.New("devin's API broke off its answer")
	}
	if int64(len(data)) > limit {
		return nil, 0, 0, errCloudTooMuch
	}
	return data, resp.StatusCode, 0, nil
}
