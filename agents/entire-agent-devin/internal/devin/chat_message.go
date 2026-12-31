package devin

import (
	"regexp"
	"strings"
)

// Devin cloud wraps user text in <received_chat_message from="…" ...>.
// The wrapper carries sender details and must stay out of checkpoints.
const (
	chatMessageName  = "<received_chat_message"
	chatMessageClose = "</received_chat_message>"
)

// Values can be quoted (including literal >), bare, or absent.
var chatHeader = regexp.MustCompile(`^<received_chat_message(?:[ \t]+[^\s=<>"]+(?:="[^"]*"|=[^\s">]*)?)*[ \t]*>`)

func hasSender(tag string) bool {
	return strings.Contains(tag, "git_username=") || strings.Contains(tag, "git_author_email=")
}

// A display name can contain an unescaped "> followed by the rest of
// the name and a Git attribute. Never search an already complete sender
// header's body for attributes.
func openingTag(text string) string {
	attrs, ok := strings.CutPrefix(text, chatMessageName)
	if !ok || attrs == "" || !strings.ContainsRune(" >\t\r\n", rune(attrs[0])) {
		return ""
	}
	if tag := chatHeader.FindString(text); tag != "" {
		if !strings.HasPrefix(tag, chatMessageName+` from="`) || !strings.HasSuffix(tag, `">`) || strings.Count(tag, `"`) != 2 {
			return tag
		}
		tail, fields, quoted := strings.Cut(text[len(tag):], `"`)
		if !quoted || strings.ContainsAny(tail, "<>\n") || !strings.HasPrefix(fields, " git_") {
			return tag
		}
	}
	return brokenHeader(attrs)
}

// A broken header ends on its first line, or on the sender's line for
// multiline names. Bound recovery to this message.
func brokenHeader(attrs string) string {
	header, _, _ := strings.Cut(attrs, chatMessageName)
	header, _, _ = strings.Cut(header, chatMessageClose)
	start := 0
	for _, field := range []string{"git_author_email=", "git_username="} {
		if i := strings.Index(header, field); i >= 0 {
			start = i
			break
		}
	}
	line, _, _ := strings.Cut(header[start:], "\n")
	if end := strings.IndexByte(line, '>'); end >= 0 && (start > 0 || strings.HasSuffix(strings.TrimSpace(line[:end]), `"`)) {
		line = line[:end+1]
	}
	return chatMessageName + header[:start+len(line)]
}

// promptText unwraps batched messages. Preserve literal tags quoted
// inside a message and leave ordinary prompts byte-for-byte unchanged.
func promptText(prompt string) string {
	text := strings.TrimSpace(prompt)
	first := openingTag(text)
	if first == "" {
		return prompt
	}
	text = text[len(first):]
	var messages []string
	closeAt := strings.Index(text, chatMessageClose)
	for pos := 0; ; {
		offset := strings.Index(text[pos:], chatMessageName)
		if offset < 0 {
			break
		}
		i := pos + offset
		pos = i + len(chatMessageName)
		// Within a closed message the user can quote another tag.
		before := strings.TrimSpace(text[:i])
		if before != "" && closeAt >= i {
			continue
		}
		body, closed := strings.CutSuffix(before, chatMessageClose)
		tag := openingTag(text[i:])
		if tag == "" || (!closed && !hasSender(tag)) {
			continue
		}
		messages = append(messages, strings.TrimSpace(body))
		text, pos = text[i+len(tag):], 0
		closeAt = strings.Index(text, chatMessageClose)
	}
	body := strings.TrimSuffix(strings.TrimSpace(text), chatMessageClose)
	messages = append(messages, strings.TrimSpace(body))
	return strings.TrimSpace(strings.Join(messages, "\n\n"))
}
