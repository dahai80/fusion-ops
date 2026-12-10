package drift

import (
	"fmt"
	"strings"
	"testing"
)

func TestDebugItems(t *testing.T) {
	conf := "services:\n  - name: office-bff\n    allowed_models:\n      - glm-4\n"
	lines := strings.Split(conf, "\n")
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		indent := len(line) - len(strings.TrimLeft(line, " "))
		fmt.Printf("%d dash=%v [%s]\n", indent, strings.HasPrefix(trimmed, "- "), trimmed)
	}
}
