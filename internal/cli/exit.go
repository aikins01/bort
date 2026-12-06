package cli

import "errors"

// silentError has already been reported on stdout, such as a --json error
// document, so main prints nothing more.
type silentError struct{ err error }

func (e silentError) Error() string { return e.err.Error() }
func (e silentError) Unwrap() error { return e.err }

// exitCodeError asks main to exit with a specific code.
type exitCodeError struct {
	err  error
	code int
}

func (e exitCodeError) Error() string { return e.err.Error() }
func (e exitCodeError) Unwrap() error { return e.err }

// ExitCode returns the process exit code for err, and whether main should
// print it.
func ExitCode(err error) (int, bool) {
	code := 1
	var coded exitCodeError
	if errors.As(err, &coded) {
		code = coded.code
	}
	var silent silentError
	return code, !errors.As(err, &silent)
}
