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
	fieldName   = `[^\s"=<>]+`
	gitField    = `git_(?:username|author_email)`
	displayName = `from="(?s:.*?)"`
	cloudField  = `(?:` + gitField + `|email|source|message_id|sent_at)`
	quotedField = `(?:\s+` + displayName + `|(?:[ \t]+` + fieldName + `|\s+` + cloudField + `)="[^"]*")`
	bareField   = `[ \t]+` + fieldName + `(?:=[^\s"<>]*)?`
)

var (
	messageHeader = regexp.MustCompile(`^` + quotedField + `*[ \t]*(?:>|\r?\n|$)`)
	pairedHeader  = regexp.MustCompile(`^(?:` + quotedField + `|` + bareField + `)*[ \t]*(?:>|\r?\n|$)`)
	// An unescaped quote between name parts, as in Jane "> Doe",
	// needs a second terminator on the same line.
	finalName   = regexp.MustCompile(`\sfrom="[^=]*"[ \t]*>$`)
	surname     = regexp.MustCompile(`^[ \t]+[\pL .'-]+">`)
	senderField = regexp.MustCompile(`\s(?:from|` + gitField + `|email)="`)
	// Without a closing bracket accept only uninterrupted quoted fields.
	truncatedHeader = regexp.MustCompile(`^(?:[ \t]+[\w.:-]+="[^"]*")+[ \t]*(?:\r?\n|$)`)
)

// A literal "> in the display name can leave sender fields after
// the apparent end. Only consume a complete continuation on this line.
func afterSender(header, body string) string {
	if !finalName.MatchString(header) {
		return body
	}
	if strings.HasSuffix(header, ` ">`) {
		if rest := surname.FindString(body); rest != "" {
			return body[len(rest):]
		}
	}
	before, fields, ok := strings.Cut(body, `"`)
	if !ok || strings.ContainsAny(before, "\r\n") || !strings.HasPrefix(fields, " git_") {
		return body
	}
	if tail := messageHeader.FindString(fields); strings.HasSuffix(tail, `">`) && !strings.ContainsAny(tail, "\r\n") && senderField.MatchString(tail) {
		return fields[len(tail):]
	}
	return body
}

func promptText(prompt string) string {
	text, wrapped := strings.CutPrefix(strings.TrimSpace(prompt), chatMessageName)
	if !wrapped {
		return prompt
	}
	var messages []string
	for part := range strings.SplitSeq(text, chatMessageName) {
		matcher := messageHeader
		// Without a closing tag, bare words and comparisons like
		// "len > 0" are indistinguishable from unquoted attributes.
		paired := strings.HasSuffix(strings.TrimSpace(part), chatMessageClose)
		if paired {
			matcher = pairedHeader
		}
		header := matcher.FindString(part)
		if !strings.HasSuffix(header, ">") {
			header = truncatedHeader.FindString(part)
			if !senderField.MatchString(header) {
				header = ""
			}
		}
		sender := senderField.MatchString(header)
		body := afterSender(header, part[len(header):])
		if len(messages) == 0 {
			if header == "" || (!sender && !paired) {
				return prompt
			}
		} else {
			last := len(messages) - 1
			prev, closed := strings.CutSuffix(strings.TrimSpace(messages[last]), chatMessageClose)
			// An inner example has both its own close and the outer close.
			quoted := strings.Count(body, chatMessageClose) > 1
			inline := messages[last] != "" && !strings.HasSuffix(strings.TrimRight(messages[last], " \t"), "\n")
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
