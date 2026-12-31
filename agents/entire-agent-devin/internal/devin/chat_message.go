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

// The cloud header consists of an optional display name followed by
// attributes. Values may be quoted (including >), bare, or absent.
const attributes = `(?:[ \t]+[^\s=<>"]+(?:="[^"\n]*"|=[^\s">]*)?)*`

var (
	headerEnd = regexp.MustCompile(`^` + attributes + `[ \t]*(?:>|\r?\n|$)`)
	// A name can contain unescaped quotes and newlines. Its last quote
	// is the one followed by attributes and a terminator, or a line end
	// when the header was truncated.
	nameEnd = regexp.MustCompile(`"` + attributes + `[ \t]*(?:>|\r?\n|$)`)
)

func hasSender(tag string) bool {
	return strings.Contains(tag, "git_username=") || strings.Contains(tag, "git_author_email=")
}

func openingTag(text string) string {
	attrs, ok := strings.CutPrefix(text, chatMessageName)
	if !ok || attrs == "" || !strings.ContainsRune(" >\t\r\n", rune(attrs[0])) {
		return ""
	}
	if name, ok := strings.CutPrefix(attrs, ` from="`); ok {
		if end := nameEnd.FindStringIndex(name); end != nil {
			tail := name[end[1]:]
			if strings.TrimSpace(name[end[0]+1:end[1]]) == ">" {
				tail = afterFalseEnd(tail)
			}
			return text[:len(text)-len(tail)]
		}
	}
	if tag := headerEnd.FindString(attrs); tag != "" {
		return text[:len(chatMessageName)+len(tag)]
	}
	line, _, _ := strings.Cut(text, "\n")
	return line
}

// A literal "> in an unescaped display name can look like a complete
// header. Only extend it when the next quote introduces sender attributes.
func afterFalseEnd(body string) string {
	tail, fields, ok := strings.Cut(body, `"`)
	if !ok || strings.Contains(tail, chatMessageName) || strings.Contains(tail, chatMessageClose) {
		return body
	}
	if !strings.HasPrefix(fields, ` git_username="`) && !strings.HasPrefix(fields, ` git_author_email="`) {
		return body
	}
	return strings.TrimPrefix(fields, headerEnd.FindString(fields))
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
