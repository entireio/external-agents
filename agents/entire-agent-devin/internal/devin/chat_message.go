package devin

import (
	"regexp"
	"strings"
)

const (
	chatMessageName  = "<received_chat_message"
	chatMessageClose = "</received_chat_message>"
)

// Read a field at a time. A quoted value can contain line breaks and
// angle brackets. Unquoted values and flags require a matching close.
var chatField = regexp.MustCompile(`^([\w.:-]+)(?:="[^"]*"|=[^\s<>"]+)?`)

// Display names can include raw nickname quotes. The closing quote is
// followed by another field, the end of the tag or a line break.
var nameEnd = regexp.MustCompile(`"(?:[ \t]*[>\r\n]|[ \t]+[\w.:-]+(?:=|[ \t]*>)|$)`)

func nameRest(value string) string {
	end := nameEnd.FindStringIndex(value)
	if end == nil {
		return value
	}
	rest := value[end[0]+1:]
	body, closed := strings.CutPrefix(strings.TrimLeft(rest, " \t"), ">")
	if !closed {
		return rest
	}

	// A literal "> inside a name is ambiguous. Only continue if the
	// next quote finishes that name on this line.
	line, _, _ := strings.Cut(body, "\n")
	tail, fields, ok := strings.Cut(line, `"`)
	gitField := strings.HasPrefix(fields, ` git_username="`) || strings.HasPrefix(fields, ` git_author_email="`)
	betweenWords := strings.HasSuffix(value[:end[0]], " ") && strings.HasPrefix(tail, " ")
	if ok && (gitField && strings.Contains(fields, `">`) || betweenWords && strings.HasPrefix(fields, ">")) {
		return body[len(tail)+1:]
	}
	return rest
}

// chatBody returns the byte offset after the header, or zero for prose.
// A missing '>' is recoverable only after consecutive quoted fields.
func chatBody(part string, requireSender bool) int {
	paired := !requireSender && strings.HasSuffix(strings.TrimSpace(part), chatMessageClose)
	sender, email, bare := false, false, false
	fallback := 0
	rest := part
	for {
		next := strings.TrimLeft(rest, " \t\r\n")
		space := rest[:len(rest)-len(next)]
		newline := strings.Contains(space, "\n")
		if fallback == 0 && sender && !bare && (newline || next == "") {
			fallback = len(part) - len(rest)
		}
		if !newline && strings.HasPrefix(next, ">") && (paired || sender) {
			return len(part) - len(next) + 1
		}
		field := chatField.FindStringSubmatch(next)
		if field == nil || space == "" {
			return fallback
		}
		key := field[1]
		quoted := strings.Contains(field[0], `="`)
		if !quoted && (!paired || newline) {
			return fallback
		}
		bare = bare || !quoted
		switch key {
		case "from", "git_username", "git_author_email", "email":
			// The email ends the sender block. A new assignment on
			// the next line belongs to the prompt.
			if newline && email {
				return fallback
			}
			sender = sender || quoted
			email = email || key == "git_author_email" || key == "email"
		case "source", "message_id", "sent_at":
		default:
			if newline {
				return fallback
			}
		}
		rest = next[len(field[0]):]
		if key == "from" && quoted {
			rest = nameRest(next[len(`from="`):])
		}
	}
}

// Keep the original body slice until the next message boundary. An
// opening tag quoted mid-sentence belongs to the body.
func promptText(prompt string) string {
	text, ok := strings.CutPrefix(strings.TrimSpace(prompt), chatMessageName)
	if !ok {
		return prompt
	}
	var messages []string
	start, pos := 0, 0
	for part := range strings.SplitSeq(text, chatMessageName) {
		end := pos + len(part)
		if pos == 0 {
			start = chatBody(part, false)
			if start == 0 {
				return prompt
			}
		} else {
			prev := text[start : pos-len(chatMessageName)]
			body, closed := strings.CutSuffix(strings.TrimSpace(prev), chatMessageClose)
			line := prev == "" || strings.HasSuffix(strings.TrimRight(prev, " \t"), "\n")
			if closed || line && strings.Count(part, chatMessageClose) <= 1 {
				if header := chatBody(part, !closed); header != 0 {
					messages = append(messages, strings.TrimSpace(body))
					start = pos + header
				}
			}
		}
		pos = end + len(chatMessageName)
	}
	last := strings.TrimSuffix(strings.TrimSpace(text[start:]), chatMessageClose)
	messages = append(messages, strings.TrimSpace(last))
	return strings.TrimSpace(strings.Join(messages, "\n\n"))
}
