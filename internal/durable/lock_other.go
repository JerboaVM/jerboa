//go:build !unix && !windows

package durable

import (
	"errors"
	"os"
)

func lockFile(*os.File) error {
	return errors.New("file locks are not supported on this system")
}
