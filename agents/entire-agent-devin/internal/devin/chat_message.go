package devin

import (
	"regexp"
	"strings"
)

// Devin cloud wraps a prompt in a tag containing the sender's identity.
// Only unwrap a matching pair or a header with sender information.
const (
	chatMessageName  = "<received_chat_message"
	chatMessageClose = "</received_chat_message>"
)

// Only recognized cloud fields continue a header across a newline.
// Otherwise a shell assignment after a truncated header becomes metadata.
const (
	fieldName = `[^\s"=<>]+`
	gitField  = `git_(?:username|author_email)`
	// A literal "> inside a name may precede the Git fields.
	nameTail    = `[ \t]*>[^"\n]*"\s+` + gitField + `="[^"]*"`
	displayName = `from="(?s:.*?)"(?:` + nameTail + `)?`
	cloudField  = `(?:` + gitField + `|email|source|message_id|sent_at)`
	quotedField = `(?:\s+` + displayName + `|(?:[ \t]+` + fieldName + `|\s+` + cloudField + `)="[^"]*")`
	bareField   = `[ \t]+` + fieldName + `(?:=[^\s"<>]*)?`
)

var (
	messageHeader = regexp.MustCompile(`^(?:` + quotedField + `|` + bareField + `)*[ \t]*(?:>|\r?\n|$)`)
	// An unescaped quote between name parts, as in Jane "> Doe",
	// needs a second terminator on the same line.
	surname     = regexp.MustCompile(`^[ \t]+[\pL .'-]+">`)
	senderField = regexp.MustCompile(`\s(?:from|` + gitField + `|email)=`)
)

func promptText(prompt string) string {
	text, wrapped := strings.CutPrefix(strings.TrimSpace(prompt), chatMessageName)
	if !wrapped {
		return prompt
	}
	var messages []string
	for part := range strings.SplitSeq(text, chatMessageName) {
		header := messageHeader.FindString(part)
		if header == "" && strings.HasPrefix(part, " ") {
			// A cut-off attribute can leave the last quote unmatched.
			header, _, _ = strings.Cut(part, "\n")
		}
		body := part[len(header):]
		if strings.HasSuffix(header, ` ">`) && strings.Contains(header, ` from="`) {
			body = body[len(surname.FindString(body)):]
		}
		sender := senderField.MatchString(header)
		if len(messages) == 0 {
			if header == "" || (!sender && !strings.HasSuffix(strings.TrimSpace(body), chatMessageClose)) {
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
