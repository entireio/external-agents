package devin

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"os"
	"strings"
	"testing"
)

const testChatTag = `<received_chat_message from="Ada" git_username="ada" git_author_email="ada@example.com" source="cli" message_id="event-1" sent_at="Wednesday, 2026-12-30 17:31 HST (Pacific/Honolulu)">`

func TestPromptText(t *testing.T) {
	t.Parallel()
	for _, plain := range []string{
		"<received_chat_message shows from=Ada in my logs, fix it",
		"<received_chat_message with from= leaks into logs; strip it when len > 0",
		"<received_chat_message has from=Ada in my logs, fix ->\nthen test",
		`<received_chat_message has from="Ada" in my logs when len > 0`,
		`<received_chat_message has from="Ada" in my logs, fix it`,
		"<received_chat_message from=\"Ada\" in my logs\nfix it",
		`<received_chat_message has from="Ada" and a " quote`,
		"<received_chat_message has no from= attribute\nfix the parser",
		"<received_chat_message has no from= attribute\nfix the parser" + chatMessageClose,
	} {
		if got := promptText(plain); got != plain {
			t.Errorf("changed %q to %q", plain, got)
		}
	}
	for name, tc := range map[string]struct{ in, want string }{
		"literal tag on new line":   {testChatTag + "why:\n<received_chat_message> is logged twice" + chatMessageClose, "why:\n<received_chat_message> is logged twice"},
		"inline sender":             {testChatTag + `please handle <received_chat_message from="x"> tags` + chatMessageClose, `please handle <received_chat_message from="x"> tags`},
		"literal pair":              {`<received_chat_message> is the tag. Why does </received_chat_message> show up?`, `<received_chat_message> is the tag. Why does </received_chat_message> show up?`},
		"reordered sender":          {`<received_chat_message git_username="jd" from="Jane "> Doe">fix` + chatMessageClose, "fix"},
		"reordered across lines":    {"<received_chat_message git_username=\"jd\"\nfrom=\"Jane\" git_author_email=\"j@x.com\">fix" + chatMessageClose, "fix"},
		"after email":               {"<received_chat_message git_author_email=\"a@b.com\"\nfrom=\"Jane Doe\">hi" + chatMessageClose, "hi"},
		"username after email":      {"<received_chat_message email=\"a@b.com\"\ngit_username=\"jd\">hi" + chatMessageClose, "hi"},
		"channel after email":       {"<received_chat_message email=\"a@b.com\"\nchannel=\"x\">hi" + chatMessageClose, "hi"},
		"wrapped unknown field":     {"<received_chat_message from=\"Ada\"\nchannel=\"dev\" git_author_email=\"ada@example.com\">fix it" + chatMessageClose, "fix it"},
		"wrapped attributes":        {"<received_chat_message from=\"Jane\"\ngit_author_email=\"j@x.com\">\nfix\n" + chatMessageClose, "fix"},
		"wrapped tag name":          {"<received_chat_message\n from=\"Jane\" git_author_email=\"j@x.com\">fix" + chatMessageClose, "fix"},
		"plain":                     {"  fix it\n", "  fix it\n"},
		"wrapped":                   {testChatTag + "fix it" + chatMessageClose, "fix it"},
		"space around":              {"\n" + testChatTag + "\nfix it\n" + chatMessageClose + "\n", "fix it"},
		"several lines":             {testChatTag + "one\n\ntwo && \"three\"" + chatMessageClose, "one\n\ntwo && \"three\""},
		"sent together":             {testChatTag + "one" + chatMessageClose + "\n" + testChatTag + "two" + chatMessageClose, "one\n\ntwo"},
		"angle bracket in name":     {`<received_chat_message from="A > B">fix it` + chatMessageClose, "fix it"},
		"no attributes":             {"<received_chat_message>fix it" + chatMessageClose, "fix it"},
		"cut short":                 {testChatTag + "fix it", "fix it"},
		"nothing in it":             {testChatTag + chatMessageClose, ""},
		"only mentioned":            {"what is " + testChatTag + "x" + chatMessageClose, "what is " + testChatTag + "x" + chatMessageClose},
		"plain tag at start":        {"<received_chat_message> shows up in logs, why?", "<received_chat_message> shows up in logs, why?"},
		"plain name at start":       {"<received_chat_message is leaking into my checkpoints, please fix it", "<received_chat_message is leaking into my checkpoints, please fix it"},
		"one close in batch":        {`<received_chat_message from="A" git_username="a">first` + "\n" + `<received_chat_message from="B" git_author_email="b@x">second` + chatMessageClose, "first\n\nsecond"},
		"another tag":               {"<received_chat_messages>x", "<received_chat_messages>x"},
		"text between two":          {testChatTag + "one" + chatMessageClose + "\nnote\n" + testChatTag + "two" + chatMessageClose, "one" + chatMessageClose + "\nnote\n\ntwo"},
		"tag quoted in it":          {testChatTag + "strip " + chatMessageClose + " please" + chatMessageClose, "strip " + chatMessageClose + " please"},
		"tag mentioned in it":       {testChatTag + `why is <received_chat_message from="x">hi</received_chat_message> in my log?` + chatMessageClose, `why is <received_chat_message from="x">hi</received_chat_message> in my log?`},
		"unquoted, then html":       {`<received_chat_message from="Ada" verified=true>add <a href="x">link</a>` + chatMessageClose, `add <a href="x">link</a>`},
		"attribute without a value": {`<received_chat_message from="Ada" verified>add <a href="x">link</a>` + chatMessageClose, `add <a href="x">link</a>`},
		"quotes in the name":        {`<received_chat_message from="Ada "Countess" L" git_author_email="ada@example.com">fix it` + chatMessageClose, "fix it"},
		"unusual attribute":         {`<received_chat_message git:email.address="ada@example.com">fix it` + chatMessageClose, "fix it"},
		"unquoted attribute":        {`<received_chat_message email=ada@example.com>fix it` + chatMessageClose, "fix it"},
		"tag without an end":        {"<received_chat_message email=\"ada@example.com\"\nfix it", "fix it"},
		"later unusual one":         {testChatTag + "one" + chatMessageClose + `<received_chat_message from="A "B" C" e="ada@example.com">two` + chatMessageClose, "one\n\ntwo"},
		"whole tag quoted":          {testChatTag + "how do I parse " + testChatTag + "hi" + chatMessageClose + " in Go?" + chatMessageClose, "how do I parse " + testChatTag + "hi" + chatMessageClose + " in Go?"},
		"start of a tag quoted":     {testChatTag + `why is <received_chat_message git_username="y"> in my log?` + chatMessageClose, `why is <received_chat_message git_username="y"> in my log?`},
		"tag in a tag":              {testChatTag + testChatTag + "fix it" + chatMessageClose, "fix it"},
		"later one without an end":  {testChatTag + "one" + chatMessageClose + "\n<received_chat_message from=\"Bob\" git_author_email=\"bob@example.com\"\ntwo", "one\n\ntwo"},
		"first one without an end":  {"<received_chat_message from=\"Ada\" git_author_email=\"ada@example.com\"\nfix it" + chatMessageClose, "fix it"},
		"quote and bracket in name": {`<received_chat_message from="Ada "x" > y" git_author_email="ada@example.com" id="1">fix it` + chatMessageClose, "fix it"},
		"brackets in name":          {`<received_chat_message from="a <"x"> b" git_author_email="ada@example.com">hi` + chatMessageClose, "hi"},
		"logs after bot":            {"<received_chat_message from=\"Bot\" source=\"slack\">Please fix this:\ngit log shows git_author_email=\"x@y.z\"\nthanks" + chatMessageClose, "Please fix this:\ngit log shows git_author_email=\"x@y.z\"\nthanks"},
		"quoted Git key":            {`<received_chat_message from="Ann">unset "git_author_email=" please` + chatMessageClose, `unset "git_author_email=" please`},
		"logs after name":           {testChatTag + "one" + chatMessageClose + `<received_chat_message from="Bot">set "a" git_username="bob" > out` + chatMessageClose, "one\n\n" + `set "a" git_username="bob" > out`},
		"sender in body":            {testChatTag + "set \"a\" git_username=\"bob\"\nthen run it" + chatMessageClose, "set \"a\" git_username=\"bob\"\nthen run it"},
		"sender in second body":     {testChatTag + "one" + chatMessageClose + testChatTag + `add "x" git_username="y" > out.txt` + chatMessageClose, "one\n\n" + `add "x" git_username="y" > out.txt`},
		"brackets after false end":  {`<received_chat_message from="a">b <c>" git_author_email="x@y.com">fix` + chatMessageClose, "fix"},
		"logs after nickname":       {`<received_chat_message from="Ada "x" L" git_username="ada">please fix git_author_email= handling` + chatMessageClose, "please fix git_author_email= handling"},
		"no Git after nickname":     {`<received_chat_message from="Ada "x" L" source="slack">why is git_username=bob ignored?` + chatMessageClose, "why is git_username=bob ignored?"},
		"false end in name":         {`<received_chat_message from="a">b" git_author_email="x@y.com">fix`, "fix"},
		"false end, username":       {`<received_chat_message from="a">b" git_username="alice">fix`, "fix"},
		"line break in name":        {"<received_chat_message from=\"Ada\nL\" git_author_email=\"ada@example.com\">fix it" + chatMessageClose, "fix it"},
		"later line break in name":  {testChatTag + "one" + chatMessageClose + "<received_chat_message from=\"Ada\nL\" git_author_email=\"ada@example.com\">two" + chatMessageClose, "one\n\ntwo"},
		"multiline cut short":       {testChatTag + "one" + chatMessageClose + "<received_chat_message from=\"Ada\nL\" git_author_email=\"ada@example.com\"\ntwo", "one\n\ntwo"},
		"line break, no email":      {"<received_chat_message from=\"Ada\nL\" git_username=\"ada\">fix it" + chatMessageClose, "fix it"},
		"both cut short":            {testChatTag + "one\n" + testChatTag + "two", "one\n\ntwo"},
		"html in the text":          {testChatTag + "add <a href=\"x\">y</a>" + chatMessageClose, "add <a href=\"x\">y</a>"},
	} {
		if got := promptText(tc.in); got != tc.want {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
}

// The sender's details must reach neither the prompt nor any file.
func TestHookCapture_CloudPromptWithoutItsSender(t *testing.T) {
	dataDir(t)
	c := newRepo(t)
	c.hook(HookNameSessionStart, "s1", "")
	wrapped := testChatTag + "add ten" + chatMessageClose
	payload := []byte(`{"session_id":"s1","prompt_id":"p1","prompt":` + quoteJSON(t, wrapped) + `}`)
	event, err := New().ParseHook(HookNameUserPromptSubmit, payload)
	if err != nil || event == nil {
		t.Fatalf("prompt: %+v, %v", event, err)
	}
	if event.Prompt != "add ten" {
		t.Errorf("Prompt = %q", event.Prompt)
	}
	events, err := os.ReadFile(sibling(event.SessionRef, eventsExt))
	if err != nil {
		t.Fatal(err)
	}
	c.send(HookNameStop, stopPayload("s1", "p1", "done"))
	if err := New().PrepareTranscript(event.SessionRef); err != nil {
		t.Fatal(err)
	}
	transcript := readString(t, event.SessionRef)
	if !strings.Contains(transcript, `"add ten"`) {
		t.Errorf("the prompt is not in the transcript:\n%s", transcript)
	}
	for name, text := range map[string]string{"events": string(events), "transcript": transcript} {
		if strings.Contains(text, "ada@example.com") || strings.Contains(text, "received_chat_message") {
			t.Errorf("the sender is in the %s:\n%s", name, text)
		}
	}
}

func quoteJSON(t *testing.T, s string) string {
	t.Helper()
	b, err := marshalJSON(s)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

// Devin's store and its API may keep a message as the hook reports it.
func TestToRecord_WithoutTheSender(t *testing.T) {
	t.Parallel()
	wrapped := testChatTag + "add ten" + chatMessageClose
	stored := func(role string) string {
		r, _ := messageNode{ChatMessage: `{"message_id":"m1","role":"` + role + `","content":` + quoteJSON(t, wrapped) + `,"metadata":{"is_user_input":true}}`}.toRecord()
		return r.Text
	}
	if got := stored(roleUser); got != "add ten" {
		t.Errorf("stored prompt = %q", got)
	}
	if got := stored(roleAssistant); got != wrapped {
		t.Errorf("stored reply = %q", got)
	}
}

// Without an ID a message is known by its content, which must stay what Devin
// stored: earlier versions derived the ID from that.
func TestToRecord_IDOfAWrappedMessage(t *testing.T) {
	t.Parallel()
	id := func(content string) string {
		r, _ := messageNode{ChatMessage: `{"role":"user","content":` + quoteJSON(t, content) + `,"metadata":{"created_at":"2026-12-30T00:00:00Z","is_user_input":true}}`}.toRecord()
		return r.ID
	}
	wrapped := testChatTag + "add ten" + chatMessageClose
	sum := sha256.Sum256([]byte(strings.Join([]string{roleUser, "2026-12-30T00:00:00Z", "", wrapped}, "\x00")))
	if got, want := id(wrapped), "sha256-"+hex.EncodeToString(sum[:8]); got != want {
		t.Errorf("ID = %s, want %s", got, want)
	}
}

// Exercise arbitrary body text and names, including brackets and newlines.
// Only the wrapper delimiters have structural meaning in a message body.
func FuzzCloudPrompt(f *testing.F) {
	f.Add("0", `git_username="">`)
	f.Add("0", `git_username="0">`)
	f.Add(" ", "git_username=\"\"\n")
	f.Add("A", "Unset \" git_username=\"bob\"\nthen push\n")
	f.Add("Ada", " Replace every \"\nin foo.py")
	f.Add("0", `0="">`)
	f.Add("Ada > B", "fix this\n\nthen test")
	f.Add("A\nB", `set git_username="test" >out`)
	f.Add("A < B", "<a href=\"x\">link</a>")
	f.Fuzz(func(t *testing.T, name, body string) {
		if !strings.HasPrefix(strings.TrimSpace(body), chatMessageName) && promptText(body) != body {
			t.Fatal("changed an unwrapped prompt")
		}
		if strings.Contains(body, chatMessageName) {
			return // batched messages are tested separately
		}
		// A final display name must not consume quoted instructions.
		for _, prefix := range []string{`<received_chat_message from="Ada">`, `<received_chat_message source="slack" from="Ada">`} {
			if got := promptText(prefix + body + chatMessageClose); got != strings.TrimSpace(body) {
				t.Fatalf("final name: got %q, want %q", got, body)
			}
		}
		// A missing header terminator must not expose the sender.
		broken := "<received_chat_message from=\"A\nB\" git_author_email=\"private@example.com\"\n"
		// An assignment followed by '>' may actually complete this tag.
		// Use the unmodified input to distinguish valid XML from recovery.
		input := broken + body + chatMessageClose
		want := body
		decoder := xml.NewDecoder(strings.NewReader(input))
		if _, err := decoder.Token(); err == nil {
			want = strings.TrimSuffix(input[decoder.InputOffset():], chatMessageClose)
		}
		if got := promptText(input); got != strings.TrimSpace(want) {
			t.Fatalf("wrapped or malformed header: got %q, want %q", got, want)
		}
		// Exercise raw nickname quotes as well as entity-escaped names.
		// Exclude tag delimiters from the nickname itself.
		if !strings.ContainsAny(name, "\"<>\r\n=") {
			tag := `<received_chat_message from="A "` + name + `" B" git_author_email="private@example.com">`
			if got := promptText(tag + body + chatMessageClose); got != strings.TrimSpace(body) {
				t.Fatalf("quoted nickname: got %q, want %q", got, body)
			}
		}
		name = strings.ReplaceAll(name, `"`, "&quot;")
		tag := `<received_chat_message from="` + name + `" git_author_email="private@example.com">`
		if got := promptText(tag + body + chatMessageClose); got != strings.TrimSpace(body) {
			t.Fatalf("got %q, want only body %q", got, body)
		}
	})
}
