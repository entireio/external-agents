package devin

import (
	"regexp"
	"strings"
)

// A cloud session's prompt arrives wrapped in a tag that describes who sent it
// (seen live 2026-12-30, not documented):
//
//	<received_chat_message from="…" git_username="…" git_author_email="…" …>text</received_chat_message>
//
// Only the text is the prompt. The rest would put the sender's name and email
// address into checkpoints.
//
// The format may change, and what goes in unescaped is unknown. So a tag whose
// attributes cannot be read, as with quotes in a name, still counts. It ends
// after the email address or username, or at the first quote before a ">" on its
// line, or else with its line.
const (
	chatMessageName  = `<received_chat_message`
	chatMessageAttr  = `\s+[^\s=<>"]+(?:="[^"\n]*"|=[^\s">]*)?`
	chatMessageClose = `</received_chat_message>`
)

var (
	// A name can contain a false end (a quote followed by >). Prefer
	// the sender fields that follow it, without crossing into a quoted tag.
	chatMessageOpen = regexp.MustCompile(`^\s*` + chatMessageName +
		`(?:\s[^<\n]*?"[ \t]*>[^<\n]*?"\s+git_(?:author_email|username)="[^"\n]*"[^\n<>]*(?:>|\n|$)` +
		`|(?:` + chatMessageAttr + `)*\s*>` +
		`|\s[^<]*?\sgit_author_email="[^"\n]*"[^\n<>]*(?:>|\n|$)` +
		`|\s[^<]*?\sgit_username="[^"\n]*"[^\n<>]*(?:>|\n|$)` +
		`|\s[^\n]*?"\s*>` +
		`|\s[^\n]*)`)
	chatMessageSender = regexp.MustCompile(`\s(?:git_author_email|git_username)=`)
)

// promptText returns what the user wrote, without the tags of a cloud session.
// Messages sent together are separated by an empty line. A prompt that does not
// start with a tag is returned as it is, even if it mentions one.
func promptText(prompt string) string {
	tag := chatMessageOpen.FindString(prompt)
	if tag == "" {
		return prompt
	}
	var messages []string
	text := prompt[len(tag):]
	for from := 0; ; {
		next := strings.Index(text[from:], chatMessageName)
		if next < 0 {
			break
		}
		next += from
		from = next + len(chatMessageName)
		tag := chatMessageOpen.FindString(text[next:])
		// A tag starts another message if it follows the end of one, or comes
		// later than that and names a sender. Any other is part of what the user
		// wrote, except right at the start or if no message has an end.
		before := strings.TrimSpace(text[:next])
		message, ended := strings.CutSuffix(before, chatMessageClose)
		sender := chatMessageSender.MatchString(tag)
		if tag == "" || !ended && (!sender || before != "" && !strings.Contains(before, chatMessageClose) && strings.Contains(text, chatMessageClose)) {
			continue
		}
		messages = append(messages, strings.TrimSpace(message))
		text, from = text[next+len(tag):], 0
	}
	messages = append(messages, strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(text), chatMessageClose)))
	return strings.TrimSpace(strings.Join(messages, "\n\n"))
}
