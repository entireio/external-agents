package devin

import (
	"os"
	"strings"
	"testing"
)

const testChatTag = `<received_chat_message from="Ada" git_username="ada" git_author_email="ada@example.com" source="cli" message_id="event-1" sent_at="Wednesday, 2026-12-30 17:31 HST (Pacific/Honolulu)">`

func TestPromptText(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ in, want string }{
		"plain":                 {"  fix it\n", "  fix it\n"},
		"wrapped":               {testChatTag + "fix it" + chatMessageClose, "fix it"},
		"space around":          {"\n" + testChatTag + "\nfix it\n" + chatMessageClose + "\n", "fix it"},
		"several lines":         {testChatTag + "one\n\ntwo && \"three\"" + chatMessageClose, "one\n\ntwo && \"three\""},
		"sent together":         {testChatTag + "one" + chatMessageClose + "\n" + testChatTag + "two" + chatMessageClose, "one\n\ntwo"},
		"angle bracket in name": {`<received_chat_message from="A > B">fix it` + chatMessageClose, "fix it"},
		"no attributes":         {"<received_chat_message>fix it" + chatMessageClose, "fix it"},
		"cut short":             {testChatTag + "fix it", "fix it"},
		"nothing in it":         {testChatTag + chatMessageClose, ""},
		"only mentioned":        {"what is " + testChatTag + "x" + chatMessageClose, "what is " + testChatTag + "x" + chatMessageClose},
		"another tag":           {"<received_chat_messages>x", "<received_chat_messages>x"},
		"tag quoted in it":      {testChatTag + "strip " + chatMessageClose + " please" + chatMessageClose, "strip " + chatMessageClose + " please"},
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
