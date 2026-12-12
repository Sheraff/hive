package execute

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/secret"
)

// What follows hands a zone what only root can read: the files of its apps'
// secrets folders, and its login to the registries. Both are written by the
// zone's own user, inside the zone, from what hive sends on the command's
// standard input. Nothing of them is ever part of a command line, and
// nothing is written anywhere else on the way: root never writes into a
// folder that a zone's user controls.

// storeScript stores its input as a Podman secret named by its argument. The
// first line of the input is the secret's label (package secret); the rest,
// byte for byte, is the secret. "read" takes exactly the first line.
const storeScript = `IFS= read -r label && exec podman secret create --replace --label "` + secret.LabelKey + `=$label" -- "$1" -`

// storeSecret puts a file of an app's secrets folder in its zone's store,
// in place of what the store has under that name.
func storeSecret(z *plan.Zone, s *plan.Secret) error {
	content, err := os.ReadFile(s.Path)
	if err != nil {
		return err
	}
	if len(content) == 0 || len(content) > secret.MaxBytes {
		return fmt.Errorf("%s has %d bytes; Podman stores a secret of 1 to %d bytes", s.Path, len(content), secret.MaxBytes)
	}
	salt, err := secret.Salt()
	if err != nil {
		return err
	}
	input := append([]byte(secret.Label(salt, content)+"\n"), content...)
	_, err = inZoneWith(z, command{stdin: input}, "sh", "-c", storeScript, "hive-secret", s.Name)
	return withheld(err, content)
}

// removeSecret takes a secret out of a zone's store. One that is not there
// is removed.
func removeSecret(z *plan.Zone, name string) error {
	_, err := inZone(z, short, "podman", "secret", "rm", "--", name)
	if err != nil && strings.Contains(err.Error(), "no such secret") {
		return nil
	}
	return err
}

// withheld keeps a secret out of an error. Podman does not print what it is
// given to store; if a message ever held the secret, or one line of it, the
// message is dropped and only that is said.
func withheld(err error, content []byte) error {
	if err == nil {
		return nil
	}
	message := []byte(err.Error())
	for line := range bytes.Lines(content) {
		if line = bytes.TrimSpace(line); len(line) >= 4 && bytes.Contains(message, line) {
			return errors.New("the command failed, and its message is withheld: it holds a part of the secret")
		}
	}
	return err
}

// loginScript writes its input as the file named by its argument, readable
// by the zone's user alone, and puts it in place in one step.
const loginScript = `umask 077 && mkdir -p -- "$(dirname -- "$1")" && cat >"$1.hive-new" && mv -f -- "$1.hive-new" "$1"`

// installLogin gives a zone its login to the registries: the owner's file,
// byte for byte, where Podman reads it at every pull.
func installLogin(z *plan.Zone) error {
	content, err := os.ReadFile(z.RegistryFile)
	if err != nil {
		return err
	}
	_, err = inZoneWith(z, command{stdin: content}, "sh", "-c", loginScript, "hive-login", z.RegistryFor)
	return withheld(err, content)
}
