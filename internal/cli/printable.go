package cli

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode"

	"github.com/obstalabs/hivebus/internal/safetext"
	"github.com/spf13/cobra"
)

// WO-485@v1: text from other parties is shown, never obeyed. A command's error becomes one line, the answerer's log
// keeps one line per message, and printed JSON escapes what encoding/json lets through.

// shownError is a command's error as one line with nothing hidden in it.
type shownError struct {
	err error
}

// Error shows the whole error on one line.
// WO-485@v1: an error's text cannot act on the terminal
func (shown shownError) Error() string {
	return safetext.Line(shown.err.Error())
}

// Unwrap keeps errors.Is and errors.As working.
// WO-485@v1: errors.Is and errors.As still reach the cause
func (shown shownError) Unwrap() error {
	return shown.err
}

// WO-485@v1: every command's error passes here, so no command has to remember it
func showErrors(command *cobra.Command) {
	if run := command.RunE; run != nil {
		command.RunE = func(cmd *cobra.Command, args []string) error {
			if err := run(cmd, args); err != nil {
				return shownError{err}
			}
			return nil
		}
	}
	for _, sub := range command.Commands() {
		showErrors(sub)
	}
}

// PrintError writes the error the program ends with. Cobra's own messages span lines, which stay; anything else that
// is hidden, in an argument they echo, is escaped.
// WO-485@v1: the last thing printed is as safe as the rest
func PrintError(w io.Writer, err error) {
	lines := strings.Split(err.Error(), "\n")
	for i, line := range lines {
		parts := strings.Split(line, "\t")
		for j := range parts {
			parts[j] = safetext.Line(parts[j])
		}
		lines[i] = strings.Join(parts, "\t")
	}
	_, _ = fmt.Fprintf(w, "Error: %s\n", strings.Join(lines, "\n"))
}

// WO-485@v1: a value in a log line is quoted when it holds a space, a quote, an equals sign or anything hidden, so it
// cannot pass for another field or line; an ordinary value is written as it is.
func logValue(value string) string {
	plain := strings.IndexFunc(value, func(r rune) bool {
		return r == '"' || r == '=' || unicode.IsSpace(r)
	}) < 0 && safetext.Line(value) == value
	if plain {
		return value
	}
	return safetext.Line(strconv.Quote(value))
}
