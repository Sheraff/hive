// Package secret says how hive knows that a secret in a zone's store is
// still the file the owner placed, without keeping a copy of the file or a
// record of its own anywhere.
//
// When hive stores a file as a Podman secret, it gives the secret one label:
// a random salt, and the HMAC-SHA256 of the file's content with the salt as
// its key. To compare, it reads the label back and computes the same over
// the file as it is now. The store itself is never read back.
//
// The label is not a secret's content, and it is still kept off command
// lines and out of the journal where it can be (package execute): from the
// hash of a short password, the password can be guessed by trying. The salt
// makes two equal files look different, and a table of known hashes useless.
package secret

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// LabelKey is the name of the label on a Podman secret.
const LabelKey = "hive.hash"

// Podman stores a secret of 1 to MaxBytes bytes.
const MaxBytes = 511999

// Salt returns the random part of a new label.
func Salt() ([]byte, error) {
	salt := make([]byte, 16)
	_, err := rand.Read(salt)
	return salt, err
}

// Label returns the label for a file's content: "<salt>:<hash>", both in
// hexadecimal.
func Label(salt, content []byte) string {
	return hex.EncodeToString(salt) + ":" + hex.EncodeToString(sum(salt, content))
}

// Matches reports whether a label was made from this content. A label that
// cannot be read matches nothing: the secret is then stored again.
func Matches(label string, content []byte) bool {
	saltPart, hashPart, found := strings.Cut(label, ":")
	if !found {
		return false
	}
	salt, err := hex.DecodeString(saltPart)
	if err != nil || len(salt) == 0 {
		return false
	}
	want, err := hex.DecodeString(hashPart)
	if err != nil {
		return false
	}
	return hmac.Equal(want, sum(salt, content))
}

func sum(salt, content []byte) []byte {
	h := hmac.New(sha256.New, salt)
	h.Write(content)
	return h.Sum(nil)
}
