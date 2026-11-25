//go:build !unix

package agysession

import (
	"errors"
	"os"
)

func resumeSQLiteWriteLocked(_ *os.File) (bool, error) {
	return false, errors.ErrUnsupported
}
