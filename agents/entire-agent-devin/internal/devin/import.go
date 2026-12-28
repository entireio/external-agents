package devin

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/entireio/external-agents/agents/entire-agent-devin/internal/protocol"
)

// Reasons why a session is left out of an import, for the user.
const (
	otherFolder    = "belongs to another folder"
	goneFolder     = "has a folder that is gone, and nothing shows that it was in this repository"
	unknownFolder  = "has no folder that Devin recorded"
	noEditsHere    = "has no turn that edited files in this repository only"
	alreadyKnown   = "was already recorded by Entire's hooks"
	alreadyThere   = "was already attached"
	unusualID      = "has an ID that is not a plain name"
	couldNotBeRead = "could not be read"
)

// ImportSessions writes past sessions to files for Entire to import, and says
// which were left out.
//
// No hook tells where the messages of these sessions were written. Devin keeps
// one folder for a session, which can change, so without names it takes only
// sessions whose folder is this repository, and of those only the turns that
// edited a file here and none elsewhere. The other turns keep their lines, without
// content. A session asked for by name is written whole, unless belongsHere shows
// that it was used elsewhere too.
func (a *Agent) ImportSessions(req protocol.ImportSessionsRequest) (protocol.ImportSessionsResponse, error) {
	if req.Cloud {
		return importCloudSessions(req)
	}
	resp := protocol.ImportSessionsResponse{Sessions: []protocol.ImportedSession{}, LeftOut: []protocol.LeftOutSession{}}
	here := newRepository(protocol.RepoRoot())
	leaveOut := func(id, reason string) {
		resp.LeftOut = append(resp.LeftOut, protocol.LeftOutSession{SessionID: id, Reason: reason})
	}
	ids := req.SessionIDs
	if len(ids) == 0 {
		stored, err := storedSessions(req.Since)
		if err != nil {
			return resp, err
		}
		for _, s := range stored {
			switch {
			case s.directory == "":
				leaveOut(s.id, unknownFolder)
			case !here.has(s.directory):
				reason := otherFolder
				if _, gone := nearestFolder(s.directory); gone != "" {
					reason = goneFolder
				}
				leaveOut(s.id, reason)
			default:
				ids = append(ids, s.id)
			}
		}
	}
	for i, id := range ids {
		if slices.Contains(ids[:i], id) {
			continue // named twice
		}
		session, reason, err := importSession(id, len(req.SessionIDs) > 0, here, req.OutputDir)
		if err != nil {
			return resp, err
		}
		if reason != "" {
			leaveOut(id, reason)
			continue
		}
		resp.Sessions = append(resp.Sessions, session)
	}
	return resp, nil
}

// importSession writes one session to dir. reason is why it was left out.
func importSession(id string, named bool, here *repository, dir string) (session protocol.ImportedSession, reason string, err error) {
	if validateSessionID(id) != nil {
		return session, unusualID, nil //nolint:nilerr // the reason is the answer
	}
	ref, err := sessionRefForID(id)
	if err != nil {
		return session, "", err
	}
	existing, _, err := knownRecords(ref)
	switch fetched := isFetched(ref, existing); {
	case err != nil, !fetched && (len(existing) > 0 || hasEvents(ref)):
		return session, alreadyKnown, nil //nolint:nilerr // damaged or not, it is the hooks' record
	case fetched && knownToEntire(ref):
		return session, alreadyThere, nil
	}
	s, err := loadSession(id)
	switch {
	case errors.Is(err, errSessionNotFound):
		return session, "is not on this machine", nil
	case err != nil:
		return session, couldNotBeRead, nil //nolint:nilerr // one bad session does not stop the others
	}
	if named {
		if err := s.belongsHere(); err != nil {
			return session, err.Error(), nil //nolint:nilerr // the reason is the answer
		}
	}
	records, turns, leftOut := s.importTurns(here, named, notice("imported",
		"This session was imported afterwards. It edited no files in other folders, as far as Devin recorded, but anything else it did or read there is included."))
	if len(turns) == 0 {
		return session, noEditsHere, nil
	}
	path, reason, err := writeImport(dir, id, records)
	if err != nil || reason != "" {
		return session, reason, err
	}
	return protocol.ImportedSession{SessionID: id, SessionFile: path, Turns: turns, TurnsLeftOut: leftOut}, "", nil
}

// writeImport writes a session's transcript to a new file in dir.
func writeImport(dir, id string, records []record) (path, reason string, err error) {
	data, err := encodeRecords(records)
	if errors.Is(err, errTooLong) {
		return "", "is too long", nil
	}
	if err != nil {
		return "", "", err
	}
	path = filepath.Join(dir, id+transcriptExt)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", "", err
	}
	_, err = file.Write(data)
	return path, "", errors.Join(err, file.Close())
}

// importTurns returns the lines to import and the turns in them. A turn goes from
// one prompt the user typed to the next. A whole session ends with the notice last.
func (s *storedSession) importTurns(here *repository, whole bool, last record) (records []record, turns []protocol.ImportedTurn, leftOut int) {
	isPrompt := func(r record) bool { return r.Role == roleUser && !r.Synthetic }
	for rest := s.records; len(rest) > 0; {
		n := 1 + slices.IndexFunc(rest[1:], isPrompt)
		if n == 0 {
			n = len(rest)
		}
		part := rest[:n]
		rest = rest[n:]
		start := len(records)
		if !whole && !s.editsOnly(here, part) {
			if isPrompt(part[0]) {
				leftOut++
			}
			records = append(records, withhold(part)...)
			continue
		}
		records = append(records, part...)
		if !isPrompt(part[0]) {
			continue // what came before the first prompt
		}
		if whole && len(rest) == 0 {
			records = append(records, last)
		}
		turns = append(turns, protocol.ImportedTurn{
			ID: part[0].ID, LineStart: start, LineEnd: len(records),
			Prompt: part[0].Text, Model: lastModel(part), CreatedAt: part[0].writtenAt(), TokenUsage: usage(part),
		})
	}
	return records, turns, leftOut
}

// editsOnly reports whether a turn edited files here and did not try to anywhere
// else.
func (s *storedSession) editsOnly(here *repository, turn []record) bool {
	edited := modifiedFiles(turn)
	elsewhere := func(path string) bool { return !here.has(s.folderOf(path)) }
	return len(edited) > 0 && !slices.ContainsFunc(append(edited, namedFiles(turn, true)...), elsewhere)
}

// folderOf returns the folder of a file the session edited, where links lead. A
// relative path is relative to a folder that may have changed. The one that is
// known is all there is to go by, and without it the answer is "".
func (s *storedSession) folderOf(path string) string {
	if !filepath.IsAbs(path) {
		if s.directory == "" {
			return ""
		}
		path = s.directory + string(filepath.Separator) + path
	}
	if file, err := filepath.EvalSymlinks(path); err == nil {
		return filepath.Dir(file)
	}
	// Not cleaned first: ".." after a link is not the folder the link is in.
	if dir, err := filepath.EvalSymlinks(path[:strings.LastIndexAny(path, `/`+string(filepath.Separator))+1]); err == nil {
		return dir
	}
	return filepath.Dir(path)
}

func lastModel(records []record) string {
	for _, r := range slices.Backward(records) {
		if r.Model != "" {
			return r.Model
		}
	}
	return ""
}

// writtenAt is when Devin says it wrote the message, or else when it stored it. It
// is "" if that is no date that fits in JSON, which would cost the whole import.
func (r record) writtenAt() string {
	at := r.Created
	if at.IsZero() {
		at, _ = time.Parse(time.RFC3339Nano, r.Timestamp)
	}
	if _, err := at.UTC().MarshalText(); err != nil || at.IsZero() {
		return ""
	}
	return at.UTC().Format(time.RFC3339Nano)
}

type sessionEntry struct {
	id, directory string
}

// storedSessions lists the sessions used since then, in every store.
func storedSessions(since time.Time) ([]sessionEntry, error) {
	dataDirs, err := devinDataDirs()
	if err != nil {
		return nil, err
	}
	var entries []sessionEntry
	seen := map[string]bool{}
	for _, path := range sessionsDBCandidates(dataDirs) {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			continue
		}
		found, err := sessionsIn(path, since)
		if err != nil {
			return nil, fmt.Errorf("list devin sessions in %s: %w", path, err)
		}
		for _, entry := range found {
			if !seen[entry.id] {
				seen[entry.id] = true
				entries = append(entries, entry)
			}
		}
	}
	slices.SortFunc(entries, func(a, b sessionEntry) int { return strings.Compare(a.id, b.id) })
	return entries, nil
}

func sessionsIn(path string, since time.Time) ([]sessionEntry, error) {
	db, err := openSessionsDBReadOnly(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.Query(`
		SELECT s.id, COALESCE(s.working_directory, '') FROM sessions s
		WHERE (SELECT MAX(n.created_at) FROM message_nodes n WHERE n.session_id = s.id) >= ?`, since.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []sessionEntry
	for rows.Next() {
		var entry sessionEntry
		if err := rows.Scan(&entry.id, &entry.directory); err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}
