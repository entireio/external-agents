package devin

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

// maxTranscriptBytes keeps the transcript under the 10 MB Entire accepts from
// an agent. Past that it saves no checkpoint for the turn at all.
const maxTranscriptBytes = 9 << 20

// encodeRecords writes records as transcript lines. When they do not fit in
// maxTranscriptBytes, the longest texts lose their middle, and if that is not
// enough the oldest messages lose their text. Each cut is marked where it was
// made, and every record keeps its line.
func encodeRecords(records []record) ([]byte, error) {
	data, err := writeLines(toLines(records))
	if err != nil || len(data) <= maxTranscriptBytes {
		return data, err
	}
	shortened := records
	for limit := 256 << 10; limit >= 1<<10; limit /= 4 {
		shortened = make([]record, len(records))
		for i, r := range records {
			shortened[i] = r.shorten(limit)
		}
		if data, err = writeLines(toLines(shortened)); err != nil || len(data) <= maxTranscriptBytes {
			return data, err
		}
	}
	// Drop about as many bytes as are over, oldest first.
	excess := len(data) - maxTranscriptBytes
	for i := 0; i < len(shortened) && excess > 0; i++ {
		before, err := writeLines(toLines(shortened[i : i+1]))
		if err != nil {
			return nil, err
		}
		shortened[i] = shortened[i].drop()
		after, err := writeLines(toLines(shortened[i : i+1]))
		if err != nil {
			return nil, err
		}
		excess -= len(before) - len(after)
	}
	if data, err = writeLines(toLines(shortened)); err != nil {
		return nil, err
	}
	if len(data) > maxTranscriptBytes {
		return nil, fmt.Errorf("session has too many messages to save (%d)", len(records))
	}
	return data, nil
}

func leftOut(bytes int) string {
	return fmt.Sprintf("[%d bytes left out by Entire: the session is too long to save in full]", bytes)
}

// shorten cuts the middle out of texts longer than limit.
func (r record) shorten(limit int) record {
	r.Text = shortenText(r.Text, limit)
	r.Thinking = shortenText(r.Thinking, limit)
	calls := make([]recordToolCall, len(r.ToolCalls))
	for i, call := range r.ToolCalls {
		if len(call.Input) > limit {
			call.Input = shortenInput(call.Input, limit)
		}
		if call.Result != nil {
			result := *call.Result
			result.Output = shortenText(result.Output, limit)
			call.Result = &result
		}
		calls[i] = call
	}
	if r.ToolCalls != nil {
		r.ToolCalls = calls
	}
	return r
}

func shortenText(s string, limit int) string {
	if len(s) <= limit || strings.Contains(s, "bytes left out by Entire") && len(s) <= limit+200 {
		return s
	}
	head, tail := limit/2, len(s)-limit/2
	for head > 0 && !utf8.RuneStart(s[head]) {
		head--
	}
	for tail < len(s) && !utf8.RuneStart(s[tail]) {
		tail++
	}
	return s[:head] + "\n" + leftOut(tail-head) + "\n" + s[tail:]
}

// shortenInput shortens the strings in a tool call's input, keeping its shape
// so that a changed file's path can still be read from it.
func shortenInput(input json.RawMessage, limit int) json.RawMessage {
	var fields map[string]any
	if json.Unmarshal(input, &fields) == nil {
		for name, value := range fields {
			if text, ok := value.(string); ok {
				fields[name] = shortenText(text, limit)
			}
		}
		if short, err := marshalJSON(fields); err == nil && len(short) <= 4*limit {
			return short
		}
	}
	short := map[string]any{"note": leftOut(len(input))}
	if path, ok := fields["file_path"].(string); ok {
		short["file_path"] = path
	}
	data, err := marshalJSON(short)
	if err != nil {
		return nil
	}
	return data
}

// drop removes a message's content, leaving what checkpoints count: whose turn
// it was, its tokens and its files.
func (r record) drop() record {
	size := len(r.Text) + len(r.Thinking)
	for _, call := range r.ToolCalls {
		size += len(call.Input)
	}
	if size <= len(leftOut(size)) {
		return r
	}
	r.Text, r.Thinking = leftOut(size), ""
	for i, call := range r.ToolCalls {
		if len(call.Input) > 200 {
			r.ToolCalls[i].Input = shortenInput(call.Input, 0)
		}
	}
	return r
}
