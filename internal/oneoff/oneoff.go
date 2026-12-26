// Package oneoff holds what the platforms have in common about running a release command.
package oneoff

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/nsgo-dev/nsgo-deployer"
)

// Stays is the warning of a plan that goes back to a release from before a release command.
const Stays = "a rollback runs no release command and undoes none: what they changed since that release, such as a database schema, stays as it is"

// kept is how many lines of a command's output an error repeats. All of them were shown as progress already.
const kept = 20

// Output keeps the end of what a release command wrote. The zero value is empty.
type Output struct{ lines []string }

// Add takes the next line and returns it as progress shows it.
func (o *Output) Add(line string) string {
	if o.lines = append(o.lines, line); len(o.lines) > kept {
		o.lines = o.lines[1:]
	}
	return "release command: " + line
}

// Failed is the error of a release command that did not succeed. why follows the words "the release command failed", as in " with exit code 1".
func (o *Output) Failed(why string) error {
	tail := ""
	if len(o.lines) > 0 {
		tail = "\nlast log lines:\n" + strings.Join(o.lines, "\n")
	}
	return fmt.Errorf("%w%s; nothing of the new release was started%s", deployer.ErrReleaseCommand, why, tail)
}

// Exited is the why of a command that ended. reason is the platform's word for it, or "".
func Exited(code int, reason string) string {
	why := fmt.Sprintf(" with exit code %d", code)
	if reason != "" {
		why += " (" + reason + ")"
	}
	return why
}

// Left adds to err that what the command ran in could not be removed. left is nil if it was.
func Left(err error, what string, left error) error {
	if left == nil {
		return err
	}
	text := fmt.Sprintf("%s could not be removed and may still run: %v", what, left)
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("%v; %s", err, text) // the text of a cancellation may not be shown
	}
	return fmt.Errorf("%w; %s", err, text)
}
