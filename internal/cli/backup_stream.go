package cli

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// streamInput is the --input of hive backup verify that means standard
// input. It is never a path: a folder named "-" is "./-".
const streamInput = "-"

// streamProblem says why the options of hive backup verify do not go
// together, or nothing. A stream needs a digest from elsewhere: whoever
// can write the stream can write the manifest in it.
func streamProblem(o options) string {
	if o.input != streamInput {
		for _, flag := range []string{"--expect-manifest-sha256", "--manifest"} {
			if slices.Contains(o.given, flag) {
				return flag + " goes with --input -, which reads a generation as a tar from standard input."
			}
		}
		return ""
	}
	switch {
	case !slices.Contains(o.given, "--expect-manifest-sha256"):
		return "--input - needs --expect-manifest-sha256 HEX: the manifestSHA256 that hive backup prepare reported, kept apart from the stream."
	case !sha256Hex.MatchString(o.expectManifest):
		return "--expect-manifest-sha256 needs the manifestSHA256 of hive backup prepare: 64 lowercase hexadecimal digits."
	case o.manifest == streamInput:
		return "--manifest needs a file: standard input holds the generation."
	case slices.Contains(o.given, "--manifest") && strings.TrimSpace(o.manifest) == "":
		return "--manifest needs a file after it."
	}
	return ""
}

// untilDone runs f, but does not wait for it once ctx has ended. A read of
// standard input cannot be interrupted, and the program that feeds it may
// never write again. Then f is left in that one read, which ends with its
// input or with this process: the command returns next, and exits.
func untilDone[T any](ctx context.Context, f func() (T, error)) (T, error) {
	type answer struct {
		value T
		err   error
	}
	done := make(chan answer, 1) // f never waits for a reader
	go func() {
		value, err := f()
		done <- answer{value, err}
	}()
	select {
	case a := <-done:
		return a.value, a.err
	case <-ctx.Done():
		var none T
		return none, fmt.Errorf("Interrupted while reading standard input. The generation was not verified: %w", ctx.Err())
	}
}
