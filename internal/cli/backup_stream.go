package cli

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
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

// maxBufferMiB is the largest and the default buffer of a streamed prepare.
const maxBufferMiB = 512

// streamTarget is where hive backup prepare --stream-fd sends a generation.
// Its zero value means a folder, --output.
type streamTarget struct{ fd, bufferMiB int }

func (s streamTarget) on() bool { return s.fd != 0 }

func (s streamTarget) bufferBytes() int { return s.bufferMiB << 20 }

// flags are the options that name s again in a suggested command.
func (s streamTarget) flags() string {
	out := "--stream-fd " + strconv.Itoa(s.fd)
	if s.bufferMiB != maxBufferMiB {
		out += " --buffer-mib " + strconv.Itoa(s.bufferMiB)
	}
	return out
}

// prepareTarget reads where hive backup prepare writes, or says why the
// options do not go together. A stream always runs a reviewed plan: the
// program at its other end has to know which one.
func prepareTarget(o options) (s streamTarget, problem string) {
	given := func(flag string) bool { return slices.Contains(o.given, flag) }
	switch {
	case given("--stream-fd") && given("--output"):
		return s, "Choose one of --output DIR and --stream-fd N. A stream writes no generation folder."
	case given("--buffer-mib") && !given("--stream-fd"):
		return s, "--buffer-mib goes with --stream-fd N, the only mode with a memory buffer."
	case !given("--stream-fd") && o.output == "":
		return s, "hive backup prepare needs --output DIR: a folder you own, outside the config and the app data. A backup program can use --stream-fd N instead."
	case !given("--stream-fd"):
		return s, ""
	}
	fd, ok := canonicalNumber(o.streamFD)
	if !ok || fd < 3 {
		return s, "--stream-fd needs the number of an inherited file descriptor, 3 or higher, in plain decimal digits."
	}
	buffer := maxBufferMiB
	if given("--buffer-mib") {
		if buffer, ok = canonicalNumber(o.bufferMiB); !ok || buffer < 1 || buffer > maxBufferMiB {
			return s, fmt.Sprintf("--buffer-mib needs a whole number from 1 to %d, in plain decimal digits.", maxBufferMiB)
		}
	}
	if !given("--expect-plan-sha256") {
		return s, "--stream-fd needs --expect-plan-sha256 HEX: the planSHA256 that hive backup plan --json reported for the same target."
	}
	return streamTarget{fd: fd, bufferMiB: buffer}, ""
}

// canonicalNumber reads a decimal number written the one usual way: no
// sign, space or leading zero.
func canonicalNumber(s string) (int, bool) {
	n, err := strconv.ParseInt(s, 10, 32)
	return int(n), err == nil && strconv.FormatInt(n, 10) == s
}

// inheritedSocket checks that fd is an open socket. It must run before this
// command opens a connection: after that, a number the caller never passed
// could be the connection to Hive's own service.
func inheritedSocket(fd int) error {
	info, err := os.Stat("/proc/self/fd/" + strconv.Itoa(fd))
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("--stream-fd %d is not an open socket inherited from the program that started Hive. Nothing was stopped or copied.", fd)
	}
	return nil
}

// streamAdvice says what to look at before streaming again, by the code of
// the failure.
func streamAdvice(code string, s streamTarget) string {
	const again = " Then plan again: restarted apps change the plan's SHA-256."
	switch code {
	case "buffer_wait_exceeded":
		advice := "Compare this zone's cold data size with the buffer and the receiver's throughput. A steady receiver can still be too slow. Hive allows each zone 5 seconds in total of waiting for buffer space, even if data keeps moving."
		if s.bufferMiB < maxBufferMiB {
			advice += fmt.Sprintf(" A larger --buffer-mib, up to %d, also helps.", maxBufferMiB)
		}
		return advice + again
	case "receiver_failed", "receiver_stalled", "checkpoint_refused", "checkpoint_timeout":
		return "Check the backup program that reads the stream, and its destination." + again
	case "buffer_unavailable":
		return "Check the job's memory limits, including LimitMEMLOCK under systemd, or choose a smaller --buffer-mib." + again
	case "stream_unsupported":
		return "Check that the Hive client and service both support streaming before trying again."
	}
	return "Review the plan and its problems before streaming again. Restarted apps change its SHA-256."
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
