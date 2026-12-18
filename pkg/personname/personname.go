// Package personname has the rules for a person's name. Every service that
// takes a name uses them, so a name one service accepts isn't refused by the
// next.
package personname

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/monzo/terrors"
)

// MaxLen is the longest name allowed, in characters, not bytes, like
// Postgres's length(). A table that stores names checks the same limit.
const MaxLen = 200

// Tidy checks name and returns it with the spaces around it removed. A name
// that breaks a rule is a terrors bad_request with a message that's safe to
// show the caller, naming the request field it came from: for holder_name,
// the code is bad_request.holder_name and the message starts "holder name".
// The name itself is never in the error.
func Tidy(field, name string) (string, error) {
	invalid := func(problem string) (string, error) {
		return "", terrors.BadRequest(field, strings.ReplaceAll(field, "_", " ")+" "+problem, nil)
	}
	if !utf8.ValidString(name) {
		// Postgres would refuse the bytes with an encoding error; say so clearly instead.
		return invalid("must be valid UTF-8")
	}
	name = strings.TrimSpace(name)
	switch n := utf8.RuneCountInString(name); {
	case n == 0:
		return invalid("is required")
	case n > MaxLen:
		return invalid(fmt.Sprintf("must be at most %d characters", MaxLen))
	}
	if strings.ContainsFunc(name, unicode.IsControl) {
		// Newlines, tabs and similar have no place in a name and could break logs.
		// Display tricks like right-to-left overrides are handled where names
		// are shown, by isolating user text, not by a list of banned characters.
		return invalid("must not contain control characters")
	}
	return name, nil
}
