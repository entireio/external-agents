package devin

import (
	"encoding/xml"
	"regexp"
	"strings"
)

const (
	chatMessageName  = "<received_chat_message"
	chatMessageClose = "</received_chat_message>"
)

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

// The body may contain arbitrary markup. Read only the opening token,
// and use the decoder's byte offset to take the original text verbatim.
func chatBody(part string, requireSender bool) int {
	paired := !requireSender && strings.HasSuffix(strings.TrimSpace(part), chatMessageClose)
	header := part
	// The display name is never retained. Mask it before tokenization so
	// raw quotes, '<' and '&' in it cannot invalidate the other fields.
	if prefix, value, ok := strings.Cut(part, `from="`); ok && !strings.Contains(prefix, ">") && len(prefix) > 0 && strings.ContainsRune(" \t\r\n", rune(prefix[len(prefix)-1])) {
		header = prefix + `from=""` + nameRest(value)
	}
	decoder := xml.NewDecoder(strings.NewReader(chatMessageName + header))
	token, err := decoder.RawToken()
	if err != nil {
		return incompleteHeader(part, paired)
	}
	tag, ok := token.(xml.StartElement)
	if !ok || tag.Name.Local != "received_chat_message" {
		return 0
	}
	if !paired {
		sender := false
		for _, field := range tag.Attr {
			switch field.Name.Local {
			case "from", "email", "git_username", "git_author_email":
				sender = true
			}
		}
		if !sender {
			return 0
		}
	}
	return int(decoder.InputOffset()) - len(chatMessageName) + len(part) - len(header)
}

// Only recover an unterminated line made entirely of quoted fields.
// Bare fields are allowed only with a matching pair of tags.
var truncatedHeader = regexp.MustCompile(`^(?:[ \t]+[\w.:-]+="[^"]*")+[ \t]*(?:\r?\n|$)`)
var senderField = regexp.MustCompile(`\s(?:from|email|git_username|git_author_email)="`)

func incompleteHeader(part string, paired bool) int {
	if line := truncatedHeader.FindString(part); senderField.MatchString(line) {
		return len(line)
	}
	if paired && strings.HasPrefix(part, " ") {
		if end := strings.IndexAny(part, ">\r\n"); end >= 0 && part[end] == '>' {
			return end + 1
		}
	}
	return 0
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
