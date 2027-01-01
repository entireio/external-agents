package devin

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
)

func TestTranscriptLimit(t *testing.T) {
	for value, want := range map[string]int{"": 9 << 20, "x": 9 << 20, "5": 9 << 20, "52428800": 49 << 20} {
		t.Setenv("ENTIRE_MAX_TRANSCRIPT_BYTES", value)
		if got := maxTranscriptBytes(); got != want {
			t.Errorf("limit for %q = %d, want %d", value, got, want)
		}
	}
	t.Setenv("ENTIRE_MAX_TRANSCRIPT_BYTES", "52428800")
	long := record{ID: "a", Role: roleAssistant, Text: strings.Repeat("a line\n", 2_000_000)}
	data, err := encodeRecords([]record{long})
	if err != nil || strings.Contains(string(data), "left out by Entire") {
		t.Errorf("a 14 MB transcript was shortened: %v", err)
	}
}

// What a long session keeps is close to what there is room for.
func TestEncodeRecords_UsesTheRoomThereIs(t *testing.T) {
	var records []record
	for i := range 60 {
		records = append(records, record{ID: strconv.Itoa(i), Role: roleAssistant, Text: strings.Repeat(fmt.Sprintf("line %d\n", i), 200<<10/8)})
	}
	data, err := encodeRecords(records)
	if err != nil {
		t.Fatal(err)
	}
	if limit := maxTranscriptBytes(); len(data) > limit || len(data) < limit*8/10 {
		t.Errorf("kept %d bytes, with room for %d", len(data), limit)
	}
}
