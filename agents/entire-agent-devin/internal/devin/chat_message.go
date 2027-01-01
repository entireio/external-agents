package devin

import "strings"

// Devin cloud wraps a prompt in a tag containing the sender's identity.
// Only unwrap a matching pair or a header with sender information.
const (
	chatMessageName  = "<received_chat_message"
	chatMessageClose = "</received_chat_message>"
)

// Display names may contain literal >, newlines and unescaped quotes.
// A quote ends the name at the start of another field or the end of the
// header. A Git field following a false "> still belongs to the sender.
func afterName(name string) string {
	for {
		_, rest, ok := strings.Cut(name, `"`)
		if !ok {
			return name
		}
		name = rest
		next := strings.TrimLeft(rest, " \t")
		if strings.HasPrefix(next, ">") {
			_, fields, quoted := strings.Cut(next, `"`)
			if quoted && (strings.HasPrefix(fields, ` git_username="`) || strings.HasPrefix(fields, ` git_author_email="`)) {
				return fields
			}
			return next
		}
		if strings.HasPrefix(next, "\n") || strings.HasPrefix(next, "\r") {
			return rest
		}
		if len(rest) != len(next) {
			// A quoted nickname may still be followed by a surname.
			if key := strings.IndexAny(next, "=\"<>\n"); key >= 0 && (next[key] == '=' || next[key] == '>') {
				return rest
			}
		}
	}
}

// Bound parsing to one message. Never look for a sender in the body.
func splitMessage(part string) (header, body string) {
	if part == "" || !strings.ContainsRune(" >\t\r\n", rune(part[0])) {
		return "", part
	}
	attrs := strings.TrimLeft(part, " \t")
	if name, ok := strings.CutPrefix(attrs, `from="`); ok {
		attrs = afterName(name)
	}
	quoted := false
	for i, c := range attrs {
		if c == '"' {
			quoted = !quoted
		}
		if c == '\n' || (c == '>' && !quoted) {
			body = attrs[i+1:]
			return part[:len(part)-len(body)], body
		}
	}
	return part, ""
}

func senderHeader(header string) bool {
	for field := range strings.FieldsSeq(header) {
		key, _, ok := strings.Cut(field, "=")
		if ok && (key == "from" || key == "git_username" || key == "git_author_email" || key == "email") {
			return true
		}
	}
	return false
}

func promptText(prompt string) string {
	text, wrapped := strings.CutPrefix(strings.TrimSpace(prompt), chatMessageName)
	if !wrapped {
		return prompt
	}
	var messages []string
	for part := range strings.SplitSeq(text, chatMessageName) {
		header, body := splitMessage(part)
		sender := senderHeader(header)
		if len(messages) == 0 {
			if header == "" || (!sender && !strings.Contains(body, chatMessageClose)) {
				return prompt
			}
		} else {
			last := len(messages) - 1
			prev, closed := strings.CutSuffix(strings.TrimSpace(messages[last]), chatMessageClose)
			// An inner example has both its own close and the outer close.
			quoted := strings.Count(body, chatMessageClose) > 1
			inline := !strings.HasSuffix(messages[last], "\n") && !strings.Contains(header, "from=")
			if header == "" || (!closed && (!sender || quoted || inline)) {
				messages[last] += chatMessageName + part
				continue
			}
			messages[last] = strings.TrimSpace(prev)
		}
		messages = append(messages, body)
	}
	last := len(messages) - 1
	messages[last] = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(messages[last]), chatMessageClose))
	return strings.TrimSpace(strings.Join(messages, "\n\n"))
}
