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
// attributes cannot be read, as with quotes in a name, still counts: it ends at
// the first quote before a ">" on its line.
const (
	chatMessageAttr  = `\s+[^\s=>"]+(?:="[^"\n]*"|=[^\s">]*)?`
	chatMessageOpen  = `<received_chat_message(?:(?:` + chatMessageAttr + `)*\s*>|\s[^\n]*?"\s*>)`
	chatMessageClose = `</received_chat_message>`
)

var (
	// The first tag may even have no end. Its line then goes with it.
	chatMessageStart  = regexp.MustCompile(`^\s*(?:` + chatMessageOpen + `|<received_chat_message\s[^\n]*)`)
	chatMessageNext   = regexp.MustCompile(`\s*(?:` + chatMessageClose + `\s*)?` + chatMessageOpen + `\s*`)
	chatMessageSender = regexp.MustCompile(`\s(?:git_author_email|git_username)=`)
)

// promptText returns what the user wrote, without the tags of a cloud session.
// Messages sent together are separated by an empty line. A prompt that does not
// start with a tag is returned as it is, even if it mentions one.
func promptText(prompt string) string {
	start := chatMessageStart.FindStringIndex(prompt)
	if start == nil {
		return prompt
	}
	// A later tag starts another message if it follows the end of one or names a
	// sender. Any other is part of what the user wrote.
	text := chatMessageNext.ReplaceAllStringFunc(prompt[start[1]:], func(tag string) string {
		if strings.Contains(tag, chatMessageClose) || chatMessageSender.MatchString(tag) {
			return "\n\n"
		}
		return tag
	})
	return strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(text), chatMessageClose))
}
