package devin

import (
	"regexp"
	"strings"
)

// Devin's cloud wraps each prompt in a tag with the sender's name, username and
// email address, which must not end up in a checkpoint:
//
//	<received_chat_message from="…" git_author_email="…" …>the prompt</received_chat_message>
const (
	chatTagName  = "<received_chat_message"
	chatTagClose = "</received_chat_message>"
)

var (
	// chatTag captures the name of the tag's last field.
	chatTag = regexp.MustCompile(`^<received_chat_message(?:\s+([^\s"=<>]+)="[^"]*")+\s*>`)
	// restOfTag is what follows if a value with a quote and a bracket in it ended the
	// tag too early.
	restOfTag = regexp.MustCompile(`^[^"<>]*"(?:\s+[^\s"=<>]+="[^"]*")*\s*>`)
	// tagLater is a tag with a field that does not begin the prompt.
	tagLater = regexp.MustCompile(`<received_chat_message\s[^>]*(?:="|email=)`)
	// betweenChats is between messages that were sent together.
	betweenChats = regexp.MustCompile(`</received_chat_message>\s*<received_chat_message\s`)
)

// unreadablePrompt replaces a prompt if there is no telling where the details of its
// sender end: a lost prompt is better than a published address.
const unreadablePrompt = "[Entire] This prompt is not shown: the details of its sender could not be removed from it."

// promptText returns what the user wrote.
func promptText(prompt string) string {
	text := strings.TrimSpace(prompt)
	if !strings.HasPrefix(text, chatTagName) || !strings.Contains(text, "=") {
		if tagLater.MatchString(text) {
			return unreadablePrompt
		}
		return prompt
	}
	var messages []string
	for text != "" {
		next := len(text)
		if at := betweenChats.FindStringIndex(text); at != nil {
			next = at[0] + strings.Index(text[at[0]:], chatTagName)
		}
		message, ok := chatText(text[:next])
		if !ok {
			return unreadablePrompt
		}
		messages = append(messages, message)
		text = text[next:]
	}
	return strings.TrimSpace(strings.Join(messages, "\n\n"))
}

// chatText takes one message out of its tag. ok is false if the tag has another form,
// or if what follows it may still be part of a tag.
func chatText(message string) (text string, ok bool) {
	tag := chatTag.FindStringSubmatch(message)
	if tag == nil {
		return "", false
	}
	text = strings.TrimSuffix(strings.TrimSpace(message[len(tag[0]):]), chatTagClose)
	// Names are free text, so a later end of the tag counts anywhere after one.
	tooEarly := restOfTag.MatchString(text) || tag[1] == "from" && strings.Contains(text, `">`)
	return strings.TrimSpace(text), !tooEarly && !strings.Contains(text, chatTagName)
}
