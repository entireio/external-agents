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
// The format may change, and what goes in unescaped is unknown. So a tag that is
// not well formed still counts: it ends at the last quote before a ">", or else at
// a ">", on its line.
const (
	chatMessageOpen  = `<received_chat_message(?:(?:\s+[\w-]+="[^"]*")*\s*>|\s[^\n]*?"\s*>|\s[^>\n]*>)`
	chatMessageClose = `</received_chat_message>`
)

var (
	// The first tag may even have no end. Its line then goes with it.
	chatMessageStart = regexp.MustCompile(`^\s*(?:` + chatMessageOpen + `|<received_chat_message\s[^\n]*)`)
	chatMessageNext  = regexp.MustCompile(`\s*(?:` + chatMessageClose + `\s*)?` + chatMessageOpen + `\s*`)
)

// promptText returns what the user wrote, without the tags of a cloud session.
// Messages sent together are separated by an empty line. A prompt that does not
// start with a tag is returned as it is, even if it mentions one.
func promptText(prompt string) string {
	start := chatMessageStart.FindStringIndex(prompt)
	if start == nil {
		return prompt
	}
	text := chatMessageNext.ReplaceAllLiteralString(prompt[start[1]:], "\n\n")
	return strings.TrimSpace(strings.ReplaceAll(text, chatMessageClose, ""))
}
