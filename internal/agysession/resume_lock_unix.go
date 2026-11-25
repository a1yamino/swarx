//go:build unix

package agysession

import (
	"os"
	"syscall"
)

func resumeSQLiteWriteLocked(file *os.File) (bool, error) {
	// SQLite's POSIX write locks cover one or more of these bytes. F_GETLK
	// queries for conflicts without acquiring a lock or modifying the file.
	const sqlitePendingByte = 0x40000000
	lock := syscall.Flock_t{Type: syscall.F_RDLCK, Whence: 0, Start: sqlitePendingByte, Len: 512}
	err := syscall.FcntlFlock(file.Fd(), syscall.F_GETLK, &lock)
	return lock.Type != syscall.F_UNLCK, err
}
