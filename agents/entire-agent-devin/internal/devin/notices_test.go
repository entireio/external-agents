package devin

import (
	"regexp"
	"strings"
	"testing"
)

// The license texts must follow every change of a module in the binary.
func TestNotices_NameEveryModule(t *testing.T) {
	notices := strings.ReplaceAll(readString(t, "../../NOTICES"), "\r\n", "\n") // git's line ends on Windows
	modules := regexp.MustCompile(`(?m)^(?:require)?\s+(\S+\.\S+/\S+) (v\S+)`).FindAllStringSubmatch(readString(t, "../../go.mod"), -1)
	if len(modules) == 0 {
		t.Fatal("no modules found in go.mod")
	}
	for _, m := range modules {
		if !strings.Contains(notices, "\n"+m[1]+" "+m[2]+": LICENSE\n") {
			t.Errorf("%s %s is missing: run scripts/gen-notices.sh", m[1], m[2])
		}
	}
}
