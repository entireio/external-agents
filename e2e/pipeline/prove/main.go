// Command prove shows that the pipeline tests can fail. It breaks one thing at
// a time in a throwaway copy of the source and expects the named test to fail:
//
//	go run ./pipeline/prove                # break entire-agent-devin
//	go run ./pipeline/prove -cli <checkout> # also break the Entire CLI
//	go run ./pipeline/prove -old-cli <entire> # also try what only an older CLI needs
//
// A break whose text is no longer in the source is an error, not a pass: update
// it with the code it guards.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

type breakage struct {
	name     string
	inCLI    bool
	oldCLI   bool   // shows only with a CLI without fetch-transcript, such as 0.14.1
	file     string // relative to the agent directory or the CLI checkout
	old, new string
	also     [2]string // a second guard in the same file, broken as well
	test     string
}

const (
	transcriptGo = "internal/devin/transcript.go"
	formatGo     = "internal/devin/format.go"
	hooksGo      = "internal/devin/hooks.go"
	sqliteGo     = "internal/devin/sqlite.go"
	pathsGo      = "internal/devin/paths.go"
	syncGo       = "internal/devin/sync.go"
	cleanupGo    = "internal/devin/cleanup.go"
	eventsGo     = "internal/devin/hook_capture.go"
	fetchGo      = "internal/devin/fetch.go"
	importGo     = "internal/devin/import.go"
	agentGo      = "internal/devin/agent.go"
	cloudGo      = "internal/devin/cloud.go"
	leftoverGo   = "internal/devin/leftover.go"
)

var breakages = []breakage{
	{name: "replies are written without their text", file: formatGo,
		old: `contentBlock{Type: "text", Text: r.Text}`, new: `contentBlock{Type: "text"}`,
		test: "KnownSentenceReachesTheCheckpoint"},
	{name: "tool output is dropped", file: formatGo,
		old: `&toolResult{Output: records[answer].Text, Status: "success"}`, new: `&toolResult{Status: "success"}`,
		test: "LargeAndBinaryOutput"},
	{name: "Devin's system prompt is captured", file: sqliteGo,
		old: "\tdefault:\n\t\treturn record{}, false", new: "\tdefault:\n\t\tr.Role = roleUser",
		test: "KnownSentenceReachesTheCheckpoint"},
	{name: "tokens of earlier checkpoints are counted again", file: transcriptGo,
		old: "recordsFrom(decodeRecords(data), offset)", new: "recordsFrom(decodeRecords(data), offset*0)",
		test: "SecondCheckpointHoldsOnlyItsOwnTurn"},
	{name: "messages are keyed by node ID", file: sqliteGo,
		old: "ID:        msg.MessageID,", new: "ID:        fmt.Sprint(n.NodeID),",
		test: "ResumeKeepsLinesAndScope"},
	{name: "compacted messages are forgotten", file: syncGo,
		old: "merged := append(mergeRecords(existing, current, s.stored),", new: "merged := append(mergeRecords(existing[:0], current, s.stored),",
		test: "CompactionKeepsEarlierMessages"},
	{name: "the model is not reported", file: sqliteGo,
		old: "\treturn s.model\n}\n\nfunc loadFromStore", new: "\treturn \"\"\n}\n\nfunc loadFromStore",
		also: [2]string{"return s.records[i].Model", "return \"\""},
		test: "SecondCheckpointHoldsOnlyItsOwnTurn"},
	{name: "Desktop's store is not read", file: sqliteGo,
		old: `[]string{"cli-next", "cli", "cli-federal"}`, new: `[]string{"cli", "cli-federal"}`,
		test: "TwoSessionsKeepTheirOwnContent"},
	{name: "all sessions share one transcript", file: pathsGo,
		old: "\tsafe := sessionIDPathSanitizer", new: "\tsessionID = \"amber-kite\"\n\tsafe := sessionIDPathSanitizer",
		test: "TwoSessionsKeepTheirOwnContent"},
	{name: "session IDs go into paths as they are", file: pathsGo,
		old: "\tsafe := sessionIDPathSanitizer.ReplaceAllString(sessionID, \"_\")", new: "\tsafe := sessionID",
		also: [2]string{"strings.ContainsRune(`/\\:*?[<>|\"`, r)", "false"},
		test: "ForgedSessionIDStaysInside"},
	{name: "text is cut to ASCII", file: sqliteGo,
		old: "if json.Unmarshal(raw, &text) == nil {\n\t\treturn text", new: "if json.Unmarshal(raw, &text) == nil {\n\t\treturn strings.Map(func(r rune) rune {\n\t\t\tif r > 127 {\n\t\t\t\treturn '?'\n\t\t\t}\n\t\t\treturn r\n\t\t}, text)",
		test: "UnicodeSurvives"},
	{name: "only the last messages are kept", file: syncGo,
		old: "if err := writeRecords(sessionRef, merged); err != nil {", new: "if err := writeRecords(sessionRef, merged[max(0, len(merged)-50):]); err != nil {",
		test: "LongSession"},
	{name: "a missing CLI is an error", file: hooksGo,
		old: "if command -v entire >/dev/null 2>&1; then { entire hooks devin %s || true; } >/dev/null 2>&1; fi", new: "entire hooks devin %s",
		test: "MissingCLIDoesNotBreakDevin"},
	{name: "a failing CLI fails the hook", file: hooksGo,
		old: "{ entire hooks devin %s || true; } >/dev/null 2>&1; fi", new: "entire hooks devin %s; fi",
		test: "CLIThatRejectsDevinDoesNotBlockIt"},
	{name: "capture needs a writable home", file: pathsGo,
		old: "func prepareSessionDir(sessionRef string) error {", new: "func prepareSessionDir(sessionRef string) error {\n\tif err := os.MkdirAll(os.Getenv(\"HOME\"), 0o700); err != nil {\n\t\treturn err\n\t}",
		test: "UnwritableHomeStillCaptures"},
	{name: "capture needs Brain", file: pathsGo,
		old: "func prepareSessionDir(sessionRef string) error {", new: "func prepareSessionDir(sessionRef string) error {\n\tif _, err := os.Stat(filepath.Join(filepath.Dir(os.Args[0]), \"entire-brain\")); err != nil {\n\t\treturn err\n\t}",
		test: "WithoutBrainOrGraph"},
	{name: "uninstall removes the user's hooks", file: hooksGo,
		old: "if len(others) == 0 {\n\t\t\tdelete(hooks, h.event)", new: "if len(others) >= 0 {\n\t\t\tdelete(hooks, h.event)",
		test: "UserHooksSurviveInstallAndUninstall"},
	{name: "a crash of entire shows in the hook's output", file: hooksGo,
		old: "then { entire hooks devin %s || true; } >/dev/null 2>&1; fi", new: "then entire hooks devin %s >/dev/null 2>&1 || true; fi",
		test: "CrashingCLIStaysSilent"},
	{name: "uninstall removes the only record of a turn", file: cleanupGo,
		old: "saved = hooksInCheckpoint(sessionRef, records)", new: "saved = true",
		also: [2]string{"if readTurn(sessionRef) == nil && !slices", "if true || !slices"},
		test: "WrongOrderRemovalCanBeRepaired"},
	{name: "one checkpoint vouches for the whole session", oldCLI: true, file: cleanupGo,
		old: "return state.CheckpointTranscriptSize == transcript.Size() ||", new: "return state.CheckpointTranscriptSize > 0 ||",
		also: [2]string{"if readTurn(sessionRef) == nil && !slices", "if true || !slices"},
		test: "WrongOrderRemovalCanBeRepaired"},
	{name: "uninstall takes a session in Devin's store for saved", file: cleanupGo,
		old: "saved = restored || inCheckpoint(", new: "stored, _ := sessionIsStored(sessionIDFromRef(sessionRef))\n\t\tsaved = stored || restored || inCheckpoint(",
		also: [2]string{"if readTurn(sessionRef) == nil && !slices", "if true || !slices"},
		test: "RemovalNamesAnEndedSessionThatIsNotSaved"},
	{name: "a session whose ID is changed for the file name is not found", file: sqliteGo,
		old: "\t\tsessionID, head, err = findSessionByFileStem(tx, sessionID)", new: "\t\treturn nil, errSessionNotFound",
		test: "SessionIDThatIsNoFileName"},
	{name: "only plain session IDs are accepted", file: pathsGo,
		old: "if len(id) > 200 ||", new: "if len(id) > 200 || strings.ContainsAny(id, \" +\") ||",
		test: "SessionIDThatIsNoFileName"},
	{name: "a reused call ID gets the last answer only", file: transcriptGo,
		old: "\t\t\tdelete(latest, r.ToolCallID)\n", new: "\t\t\tfor k := range answers {\n\t\t\t\tif k != pos {\n\t\t\t\t\tdelete(answers, k)\n\t\t\t\t}\n\t\t\t}\n",
		test: "ReusedCallIDs"},
	{name: "uninstall does nothing", file: hooksGo,
		old: "if len(installed) == 0 {\n\t\t\tcontinue", new: "if len(installed) >= 0 {\n\t\t\tcontinue",
		test: "UninstallLeavesNoHooks"},
	{name: "a turn is only read when it stops", file: transcriptGo,
		old: "func (a *Agent) PrepareTranscript(sessionRef string) error {", new: "func (a *Agent) PrepareTranscript(sessionRef string) error {\n\tif true {\n\t\treturn nil\n\t}",
		test: "CommitAfterInterruptedTurn"},
	{name: "messages of the running turn are withheld", file: syncGo,
		old: "n := 0\n\tfor i, r := range fresh {", new: "n := 0\n\tfor i, r := range fresh[:0] {",
		test: "CommitAfterInterruptedTurn"},
	{name: "a store that can't be read is not mentioned", file: transcriptGo,
		old: "return errors.Join(err, noteMissingTurn(sessionRef, t.Started, err))", new: "return err",
		test: "UnreadableStoreIsNotShownAsCaptured"},
	{name: "any CLI is accepted", file: hooksGo,
		old: "if slices.Compare(v[:], minCLIVersion[:]) < 0 {", new: "if false {",
		test: "CLITooOldIsRefused"},
	{name: "the raw transcript stays after the session", file: cleanupGo,
		old: "savedByEntire(sessionRef, info) {\n\t\t_ = removeTranscript(sessionRef)", new: "savedByEntire(sessionRef, info) {",
		test: "NoUnredactedCopyIsLeftBehind"},
	{name: "a second report of the end brings the raw transcript back", file: cleanupGo,
		old: "!stored.ModTime().Before(transcript.ModTime()) || inIndex(sessionRef, records)", new: "!stored.ModTime().Before(transcript.ModTime())",
		test: "NoUnredactedCopyIsLeftBehind"},
	{name: "removal forgets an ended session with uncommitted work", file: cleanupGo,
		old: "if readTurn(sessionRef) == nil && !slices", new: "if true || !slices",
		test: "RemovalNamesAnEndedSessionThatIsNotSaved"},
	{name: "removal keeps no transcript for attach", oldCLI: true, file: cleanupGo,
		old: "return atomicWriteFile(sessionRef, data, 0o600)\n}\n\nfunc removeIfSaved", new: "_ = data\n\treturn nil\n}\n\nfunc removeIfSaved",
		test: "RemovalNamesAnEndedSessionThatIsNotSaved"},
	{name: "every ended session stops removal", file: cleanupGo,
		old: "if path := uncommittedCopy(ref); path != \"\" {", new: "if path := uncommittedCopy(ref); path != \"\" || ext == indexExt {",
		test: "RemovalNamesAnEndedSessionThatIsNotSaved"},
	{name: "work from before Entire was enabled is saved", file: syncGo,
		old: "merged = slices.Concat(merged, withhold(others), fresh[tail:])", new: "merged = slices.Concat(merged, others, fresh[tail:])",
		test: "EnabledInTheMiddleOfASession"},
	{name: "a compaction summary's link is not followed", file: sqliteGo,
		old: "sources[n.messageID()] = *metadata.SummarizedFrom", new: "",
		test: "CompactionInsideATurn"},
	{name: "a turn cut by compaction is not mentioned", file: syncGo,
		old: "if s.cutAt == \"\" {\n\t\treturn false", new: "if true {\n\t\treturn false",
		test: "CompactionInsideATurn"},
	{name: "a subagent is not mentioned", file: sqliteGo,
		old: "s.records = noteSubagents(s.records, times, subagents)", new: "",
		also: [2]string{"subagents := loadSubagents(tx, sessionID, nodes)", "_ = loadSubagents(tx, sessionID, nodes)"},
		test: "SubagentThatEdits"},
	{name: "a resumed session loses what was compacted", file: syncGo,
		old: "if update, ok := stored()[r.ID]; ok {", new: "if update, ok := latest[r.ID]; ok {",
		test: "ResumeAfterCompaction"},
	{name: "closing Devin after an interrupted turn reports no end of the turn", file: hooksGo,
		old: "event.Type, event.Model = eventTurnEnd, latestModel(raw.SessionID)", new: "event.Model = latestModel(raw.SessionID)",
		test: "CommitAfterInterruptedAndClosedSession"},
	{name: "a second copy of the hook ends the session after an interrupted turn", file: hooksGo,
		old: "err == nil && !olderThan(info.ModTime(), time.Minute)", new: "err == nil && info == nil",
		test: "CommitAfterInterruptedAndClosedSession"},
	{name: "the raw transcript goes before Entire has it", file: cleanupGo,
		old: "info.Mode().IsRegular() && savedByEntire(sessionRef, info) {", new: "info.Mode().IsRegular() {",
		test: "CommitAfterInterruptedAndClosedSession"},
	{name: "a turn reported twice counts twice", file: hooksGo,
		old: "ended = !endedBefore || !unchanged || unreported", new: "ended = !endedBefore || !unchanged || unreported || true",
		test: "PluginHooks"},
	{name: "without a store nothing says what is missing", file: eventsGo,
		old: "marked[e.PromptID] = true", new: "marked[e.PromptID] = true\n\t\t\t\tif true {\n\t\t\t\t\treturn\n\t\t\t\t}",
		test: "WithoutALocalStore"},
	{name: "tool calls are not noted", file: hooksGo,
		old: "return event, noteEvent(ref, eventTool, raw, input)", new: "return event, nil",
		test: "CloudCommitMidTurn"},
	{name: "repeated tool calls are all kept", file: eventsGo,
		old: "if repeated && e.Time.Sub(seen).Abs() < repeatWindow {", new: "if repeated && e.Time.Sub(seen).Abs() < 0*repeatWindow {",
		test: "TwoCopiesOfEveryHook"},
	{name: "hook events stay after the turn", file: eventsGo,
		old: "return nil\n\t}\n\treturn removeIfPresent(sibling(sessionRef, eventsExt))", new: "return nil\n\t}\n\treturn nil",
		test: "WithoutALocalStore"},
	{name: "a cloud session goes before a checkpoint has it", file: cleanupGo,
		old: "if onlyFromHooks(sessionRef, records) {\n\t\treturn hooksInCheckpoint", new: "if false && onlyFromHooks(sessionRef, records) {\n\t\treturn hooksInCheckpoint",
		test: "CloudCommitAfterResume"},
	{name: "a session of another repository is attached", file: fetchGo,
		old: `if s.directory != "" && !here.has(s.directory) {`, new: `if false {`,
		test: "AttachRefusesWorkOfAnotherRepository"},
	{name: "a session that edited another repository is attached", file: fetchGo,
		old: "if dir := s.folderOf(path); !here.has(dir) {", new: "if dir := s.folderOf(path); false {",
		test: "AttachRefusesWorkOfAnotherRepository"},
	{name: "attaching again adds nothing", file: fetchGo,
		old: "s.stored), s.notIn(existing)...)", new: "s.stored), s.notIn(existing)[:0]...)",
		test: "AttachAgainAddsWhatIsNew"},
	{name: "turns left out of an import keep their text", file: importGo,
		old: "withhold(part)...", new: "part...",
		test: "ImportTakesOnlyWorkDoneHere"},
	{name: "turns that edited files elsewhere are imported", file: importGo,
		old: "return len(edited) > 0 && !slices.ContainsFunc(append(edited, namedFiles(turn, true)...), elsewhere)", new: `return len(edited) > 0 || elsewhere("")`,
		test: "ImportTakesOnlyWorkDoneHere"},
	{name: "sessions of another repository are imported", file: importGo,
		old: "case !here.has(s.directory):", new: "case false:",
		test: "ImportTakesOnlyWorkDoneHere"},
	{name: "a session named for import is not checked", file: importGo,
		old: "\tif named {\n", new: "\tif false {\n",
		test: "ImportTakesOnlyWorkDoneHere"},
	{name: "sessions that hooks recorded are imported again", file: importGo,
		old: "case err != nil, !fetched && (len(existing) > 0 || hasEvents(ref)):", new: "case err != nil:",
		test: "ImportTakesOnlyWorkDoneHere"},
	{name: "a cloud session with a pull request elsewhere is imported", file: cloudGo,
		old: "if !repo.hasPullRequest(pr.URL) {", new: "if false && !repo.hasPullRequest(pr.URL) {",
		test: "ImportFromTheCloud"},
	{name: "a running cloud session is imported", file: cloudGo,
		old: `case "exit",`, new: `case "running", "exit",`,
		test: "ImportFromTheCloud"},
	{name: "a cloud session that hooks recorded is imported again", file: cloudGo,
		old: `[]string{id, strings.TrimPrefix(id, "devin-")}`, new: "[]string{id}",
		test: "ImportFromTheCloud"},
	{name: "the first page of a cloud session passes for all of it", file: cloudGo,
		old: "if !page.HasNextPage {", new: "if true || !page.HasNextPage {",
		test: "ImportFromTheCloud"},
	{name: "a cloud import does not say that it is incomplete", file: cloudGo,
		old: `notice("imported-cloud", cloudNotice)`, new: `notice("imported-cloud", "")`,
		test: "ImportFromTheCloud"},
	{name: "a cloud import does not say which repository it asked for", file: cloudGo,
		old: "resp.Repository = repo.name", new: "_ = repo.name",
		test: "ImportFromTheCloud"},
	{name: "a reply that came after a cloud import is never saved", file: cloudGo,
		old: `turns[i].ID += "/" + records[end-1].ID`, new: "_ = records[end-1].ID",
		test: "ImportFromTheCloud"},
	{name: "the command that continues a session is another one", file: agentGo,
		old: `"devin -r "`, new: `"devin -c "`,
		test: "CommandsOnASession"},
	{name: "a turn whose prompt hook was killed is not started later", file: hooksGo,
		old: "event := lateTurnStart(ref, raw, locked)", new: "var event *protocol.EventJSON",
		test: "FaultsLoseNoTurn$/UserPromptSubmit:_killed_.*/plugin/esc"},
	{name: "a stop that Entire never noted is not reported again", file: syncGo,
		old: `return t.Reporter != "" && isDead(t.Reporter)`, new: `return false && isDead(t.Reporter)`,
		test: `FaultsLoseNoTurn$/Stop:_killed_after.*/both/exit`},
	{name: "a second Stop does not end the turn", file: hooksGo,
		old: `ended = !endedBefore || !unchanged || unreported`, new: `ended = !endedBefore || !unchanged || unreported && false`,
		test: `SecondStopEndsTheTurn`},
	{name: "a turn closed without the store is given up", file: hooksGo,
		old: `synced := syncBeforeTurn(ref, "") == nil || !closeUnsynced(ref)`, new: `synced := syncBeforeTurn(ref, "") == nil || true`,
		test: `FaultsLoseNoTurn$/SessionEnd:_store_missing.*/both/esc`},
	{name: "a killed turn is removed without a word", file: cleanupGo,
		old: `if t := readTurn(sessionRef); t == nil || !t.Open || olderThan(`, new: `if t := readTurn(sessionRef); true || t == nil || !t.Open || olderThan(`,
		test: `GuideRemovesPluginOnlyRepository$/.*_committed`},
	{name: "the reply of an earlier turn ends this one", file: syncGo,
		old: `case t != nil && r.ID != "" && (r.ID == t.PromptMessage`, new: `case false && r.ID != "" && (r.ID == t.PromptMessage`,
		also: [2]string{"if !onFile[r.ID] {\n\t\t\t\treturn next", "if true || !onFile[r.ID] {\n\t\t\t\treturn next"},
		test: "LateReplyWithTheWordsOfAnEarlierOne"},
	{name: "a stalled hook removes the lock of the next", file: "internal/devin/lock.go",
		old: `err == nil && string(data) == owner {`, new: `err == nil && string(data) != "" {`,
		test: `StalledHookLeavesTheLockOfTheNext`},
	{name: "the older copy of a session decides where it belongs", file: importGo,
		old: `entry.updated > entries[i].updated`, new: `entry.updated < entries[i].updated`,
		test: `ImportOfASessionInTwoStores`},
	{name: "removal waits for generated files", file: leftoverGo,
		old: `func onlyLeftovers(changed []changes, records []record) bool {`, new: "func onlyLeftovers(changed []changes, records []record) bool {\n\tif len(changed) > 0 {\n\t\treturn false\n\t}",
		test: `GeneratedFileDoesNotBlockRemoval$/generated`},
	{name: "removal ignores a file that Devin made", file: leftoverGo,
		old: "subagent || namesFile(records, file)", new: "subagent || false && namesFile(records, file)",
		test: "GeneratedFileDoesNotBlockRemoval$/named.*"},
	{name: "removal forgets the other worktrees", file: cleanupGo,
		old: `if len(other.FilesTouched) == 0 {`, new: `if len(other.FilesTouched) >= 0 {`,
		test: `RemovalCountsLinkedWorktrees`},
	{name: "a session moves to another repository", inCLI: true, file: "cmd/entire/cli/session_adopt.go",
		old: "if err != nil || !external.IsExternal(ag) {", new: "if err != nil || !external.IsExternal(ag) || true {",
		test: "AdoptedSessionIsInTheNextCommit"},
	{name: "redaction is off", inCLI: true, file: "redact/redact.go",
		old: "func JSONLBytes(b []byte) (RedactedBytes, error) {", new: "func JSONLBytes(b []byte) (RedactedBytes, error) {\n\tif true {\n\t\treturn AlreadyRedacted(b), nil\n\t}",
		test: "SecretsAreRedacted"},
	{name: "a large hook payload is dropped", inCLI: true, file: "cmd/entire/cli/agent/external/external.go",
		old: `const maxParseHookBytes = 64 *`, new: `const maxParseHookBytes = 10 *`,
		test: `HugeHookPayloadLeavesATrace`},
	{name: "a second import forgets turns", inCLI: true, file: "cmd/entire/cli/agentimport/agentimport.go",
		old: `return added, len(missing) > 0`, new: `return added, false`,
		test: `RepeatedImportChangesNothing`},
	{name: "a declined attach leaves its transcript", inCLI: true, file: "cmd/entire/cli/attach.go",
		old: `if *agreed || f.Fetched == nil {`, new: `if *agreed || true || f.Fetched == nil {`,
		test: `AttachDeclinedLeavesNoContent`},
	{name: "removal skips sessions that only the plugin recorded", inCLI: true, file: "cmd/entire/cli/config.go",
		old: "if !external.IsExternal(ag) {\n\t\treturn false\n\t}\n\trepoRoot, err := paths.WorktreeRoot(ctx)", new: "if true || !external.IsExternal(ag) {\n\t\treturn false\n\t}\n\trepoRoot, err := paths.WorktreeRoot(ctx)",
		test: `RemovalNamesAnEndedSessionThatIsNotSaved`},
	{name: "a cloud prompt keeps its sender", file: hooksGo,
		old: `raw.Prompt = promptText(raw.Prompt)`, new: `_ = promptText`,
		test: `CloudHooksRunAboveTheRepository$/only_repository`},
	{name: "a cloud hook stays above the repository", inCLI: true, file: "cmd/entire/cli/hook_repo_below.go",
		old: `if found != "" && moveTo(found) {`, new: `if false && moveTo(found) {`,
		test: `CloudHooksRunAboveTheRepository$/beside_one_without_Entire`},
	{name: "a cloud hook picks one of two repositories", inCLI: true, file: "cmd/entire/cli/hook_repo_below.go",
		old: "\t\tif found != \"\" {\n\t\t\tfound = \"\"", new: "\t\tif found != \"\" {\n\t\t\tfound = dir",
		test: `CloudHooksRunAboveTheRepository$/beside_another_with_Entire`},
	{name: "a hook above the repository moves outside the cloud too", inCLI: true, file: "cmd/entire/cli/hook_repo_below.go",
		old: `if !isDevinCloudHook(cmd) {`, new: `if isDevinCloudHook(cmd); false {`,
		test: `CloudHooksRunAboveTheRepository$/session_on.*`},
	{name: "an amended commit loses the prompt", inCLI: true, file: "cmd/entire/cli/strategy/manual_commit_condensation.go",
		old: "if len(sessionData.Prompts) == 0 {\n\t\tsessionData.Prompts = storedSessionPrompts", new: "if false {\n\t\tsessionData.Prompts = storedSessionPrompts",
		test: `AmendInTheSameTurn`},
}

func main() {
	cli := flag.String("cli", "", "entireio/cli checkout; enables the breakages in the CLI")
	old := flag.String("old-cli", "", "Entire CLI 0.14.1; enables the breakages that need it")
	only := flag.String("only", "", "run only breakages whose name contains this")
	flag.Parse()
	if err := run(*cli, *old, *only); err != nil {
		fmt.Fprintln(os.Stderr, "prove:", err)
		os.Exit(1)
	}
}

func run(cli, oldCLI, only string) error {
	agentDir, err := filepath.Abs(filepath.Join("..", "agents", "entire-agent-devin"))
	if err != nil {
		return err
	}
	if _, err := os.Stat(agentDir); err != nil {
		return fmt.Errorf("run this from the e2e directory: %w", err)
	}
	if os.Getenv("E2E_ENTIRE_BIN") == "" {
		if _, err := exec.LookPath("entire"); err != nil {
			return errors.New("the real Entire CLI is required: put entire on PATH or set E2E_ENTIRE_BIN")
		}
	}
	ran, bad := 0, 0
	for _, b := range breakages {
		if !strings.Contains(b.name, only) {
			continue
		}
		src := agentDir
		if b.inCLI {
			if cli == "" {
				fmt.Printf("SKIPPED  %s (needs -cli)\n", b.name)
				continue
			}
			src = cli
		}
		if b.oldCLI && oldCLI == "" {
			fmt.Printf("SKIPPED  %s (needs -old-cli)\n", b.name)
			continue
		}
		ran++
		reason, err := prove(b, src, oldCLI)
		if err != nil {
			bad++
			fmt.Printf("NOT PROVEN  %s -> %s: %v\n", b.name, b.test, err)
			continue
		}
		fmt.Printf("fails as it should  %s -> %s\n    %s\n", b.name, b.test, reason)
	}
	if ran == 0 {
		return errors.New("nothing ran")
	}
	if bad > 0 {
		return fmt.Errorf("%d of %d breakages not caught", bad, ran)
	}
	fmt.Printf("%d breakages, all caught\n", ran)
	return nil
}

// prove returns the first message of the failing test.
func prove(b breakage, src, oldCLI string) (string, error) {
	tmp, err := os.MkdirTemp("", "entire-prove-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	if err := os.CopyFS(filepath.Join(tmp, "src"), os.DirFS(src)); err != nil {
		return "", err
	}
	path := filepath.Join(tmp, "src", filepath.FromSlash(b.file))
	code, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	broken := string(code)
	for _, edit := range [][2]string{{b.old, b.new}, b.also} {
		if edit[0] == "" {
			continue
		}
		if n := strings.Count(broken, edit[0]); n != 1 {
			return "", fmt.Errorf("the text to break is in %s %d times, want once", b.file, n)
		}
		broken = strings.Replace(broken, edit[0], edit[1], 1)
	}
	if err := os.WriteFile(path, []byte(broken), 0o600); err != nil {
		return "", err
	}

	env := append(os.Environ(), "E2E_DEVIN_AGENT_DIR="+filepath.Join(tmp, "src"))
	if b.oldCLI {
		env = append(env, "E2E_ENTIRE_BIN="+oldCLI)
	}
	pkg := "./cmd/entire-agent-devin"
	bin := filepath.Join(tmp, "entire")
	if b.inCLI {
		env = append(os.Environ(), "E2E_ENTIRE_BIN="+bin)
		pkg = "./cmd/entire"
	}
	build := exec.Command("go", "build", "-o", bin, pkg)
	build.Dir = filepath.Join(tmp, "src")
	if out, err := build.CombinedOutput(); err != nil {
		return "", fmt.Errorf("the broken copy does not build: %w\n%s", err, out)
	}

	test := exec.Command("go", "test", "-tags=e2e", "-count=1", "-run", "^TestPipeline_"+b.test+"$", "./pipeline")
	test.Env = env
	out, err := test.CombinedOutput()
	if err == nil && strings.Contains(string(out), "[no tests to run]") {
		return "", errors.New("no test has this name")
	}
	if err == nil {
		return "", errors.New("the test still passes")
	}
	// Only an assertion counts. A crash or a build error proves nothing.
	for _, line := range strings.Split(string(out), "\n") {
		if strings.Contains(line, "_test.go:") {
			return strings.TrimSpace(line), nil
		}
	}
	return "", fmt.Errorf("the test failed without an assertion:\n%s", out)
}
