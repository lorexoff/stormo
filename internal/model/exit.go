package model

import (
	"fmt"
	"regexp"
	"strconv"
)

// ExitReason says that a command ended with a code: ExitCodeIn reads it back, so
// the two change together.
func ExitReason(what string, code int) string {
	return fmt.Sprintf("%s exited with code %d", what, code)
}

// A node may add the name of a signal, or where to look.
var exitReason = regexp.MustCompile(`^(?:run|setup|suite\.run) exited with code (\d{1,3})(?:$| \(|: see the log$)`)

// ExitCodeIn is the code of the command that a reason or a problem of Stormo names.
func ExitCodeIn(text string) (int, bool) {
	m := exitReason.FindStringSubmatch(text)
	if m == nil {
		return 0, false
	}
	code, err := strconv.Atoi(m[1])
	return code, err == nil
}
