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
const (
	chatMessageOpen  = `<received_chat_message(?:\s+[\w-]+="[^"]*")*\s*>`
	chatMessageClose = `</received_chat_message>`
)

var (
	chatMessageStart = regexp.MustCompile(`^\s*` + chatMessageOpen)
	chatMessageNext  = regexp.MustCompile(chatMessageClose + `\s*` + chatMessageOpen)
)

// promptText returns what the user wrote, without the tag of a cloud session.
// Messages sent together are separated by an empty line. A prompt that does not
// start with the tag is returned as it is, even if it mentions it.
func promptText(prompt string) string {
	start := chatMessageStart.FindStringIndex(prompt)
	if start == nil {
		return prompt
	}
	text := chatMessageNext.ReplaceAllLiteralString(prompt[start[1]:], "\n\n")
	return strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(text), chatMessageClose))
}
