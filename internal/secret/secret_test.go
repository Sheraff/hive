package secret

import (
	"regexp"
	"strings"
	"testing"
)

func TestLabel(t *testing.T) {
	content := []byte("TOKEN=abc\n")
	salt, err := Salt()
	if err != nil {
		t.Fatal(err)
	}
	label := Label(salt, content)
	if !Matches(label, content) {
		t.Errorf("the label %q does not match the content it was made from", label)
	}
	if Matches(label, []byte("TOKEN=abd\n")) {
		t.Error("the label matches another content")
	}
	other, _ := Salt()
	if Label(other, content) == label {
		t.Error("two labels of the same content are equal: the salt does nothing")
	}
	// A random hexadecimal salt or MAC can contain "abc" by chance.
	// Assert the entire wire format and check the MAC against a fixed
	// independent vector in TestLabelIsHMACSHA256WithTheSaltAsKey.
	if !regexp.MustCompile(`^[0-9a-f]{32}:[0-9a-f]{64}$`).MatchString(label) {
		t.Errorf("expected only a 16-byte salt and a SHA-256 MAC, got %q", label)
	}
	for _, bad := range []string{"", "zz", "zz:zz", "0:" + label, label[strings.Index(label, ":"):], label + "00"} {
		if Matches(bad, content) {
			t.Errorf("the label %q matches", bad)
		}
	}
}

// The label of a known salt and content, worked out outside hive (openssl
// dgst -sha256 -mac HMAC -macopt hexkey:<salt>).
func TestLabelIsHMACSHA256WithTheSaltAsKey(t *testing.T) {
	salt := []byte("0123456789abcdef")
	const want = "30313233343536373839616263646566:46048dc173f596c7f0bc05b01e29c668f1db9b9e267320f1eff70f1340187a96"
	if got := Label(salt, []byte("TOKEN=abc\n")); got != want {
		t.Errorf("the label is %q, want %q", got, want)
	}
}
