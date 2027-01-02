package devin

import "testing"

// The tag is as it was captured in a cloud session, with another sender.
const testChatTag = `<received_chat_message from="Ada" git_username="ada" git_author_email="ada@example.com" source="cli" message_id="event-1" sent_at="Wednesday, 2026-12-30 17:31 HST (Pacific/Honolulu)">`

func TestPromptText(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ in, want string }{
		"plain":            {"  fix it\n", "  fix it\n"},
		"wrapped":          {testChatTag + "fix it" + chatTagClose, "fix it"},
		"several lines":    {testChatTag + "\none\n\ntwo > \"three\"\n" + chatTagClose + "\n", "one\n\ntwo > \"three\""},
		"cut short":        {testChatTag + "fix it", "fix it"},
		"nothing in it":    {testChatTag + chatTagClose, ""},
		"sent together":    {testChatTag + "one" + chatTagClose + "\n" + testChatTag + "two" + chatTagClose, "one\n\ntwo"},
		"bracket in name":  {`<received_chat_message from="A > B">fix it` + chatTagClose, "fix it"},
		"end in the text":  {testChatTag + "strip " + chatTagClose + " please" + chatTagClose, "strip " + chatTagClose + " please"},
		"html in the text": {testChatTag + `why is <a href="x">this</a> "odd" > that?` + chatTagClose, `why is <a href="x">this</a> "odd" > that?`},
		"field in text":    {testChatTag + "set git_username=\"bob\" > out" + chatTagClose, "set git_username=\"bob\" > out"},
		"across lines":     {"<received_chat_message\n from=\"Ada\nL\"\ngit_author_email=\"ada@example.com\">fix it" + chatTagClose, "fix it"},
		"only mentioned":   {"what is <received_chat_message from=", "what is <received_chat_message from="},
		"starts with name": {"<received_chat_message leaks into my log, fix it", "<received_chat_message leaks into my log, fix it"},
	} {
		if got := promptText(tc.in); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

// None of these forms was seen. Whatever Devin sends, the sender stays out.
func TestPromptText_HidesWhatMayNameTheSender(t *testing.T) {
	t.Parallel()
	const email = ` git_author_email="ada@example.com"`
	for name, in := range map[string]string{
		"cut in the tag":               testChatTag[:60],
		"text before the tag":          "attached: a.png\n" + testChatTag + "fix it" + chatTagClose,
		"text before, bracket in name": `note <received_chat_message from="A > B"` + email + `>fix it` + chatTagClose,
		"text before, without email":   `note <received_chat_message from="Ada" git_username="ada">fix it` + chatTagClose,
		"text before, field unset":     `note <received_chat_message verified git_username="ada">fix it` + chatTagClose,
		"values without quotes":        `<received_chat_message from=Ada email=ada@example.com>fix it`,
		"closed, without quotes":       `<received_chat_message from=Ada email=ada@example.com>fix it` + chatTagClose,
		"field without a value":        `<received_chat_message verified` + email + `>fix it`,
		"tag without an end":           `<received_chat_message` + email + "\nfix it" + chatTagClose,
		"quotes in the name":           `<received_chat_message from="Ada "Countess" L"` + email + `>fix it` + chatTagClose,
		"end of the tag in the name":   `<received_chat_message from="A">da"` + email + `>fix it` + chatTagClose,
		"the same, name last":          `<received_chat_message` + email + ` from="A "> da">fix it` + chatTagClose,
		"end of the tag in a username": `<received_chat_message git_username="a">da"` + email + `>fix it` + chatTagClose,
		"tag in a tag":                 testChatTag + testChatTag + "fix it" + chatTagClose,
		"first not closed":             testChatTag + "one\n" + testChatTag + "two" + chatTagClose,
		"text between two":             testChatTag + "one" + chatTagClose + "\nnote\n" + testChatTag + "two" + chatTagClose,
		"second without an end":        testChatTag + "one" + chatTagClose + "\n<received_chat_message" + email + "\ntwo",
		"second of another form":       testChatTag + "one" + chatTagClose + `<received_chat_message from="A "B" C"` + email + `>two` + chatTagClose,
	} {
		if got := promptText(in); got != unreadablePrompt {
			t.Errorf("%s: %q", name, got)
		}
	}
}
