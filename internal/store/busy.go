package store

import (
	"errors"

	"modernc.org/sqlite"
)

// WO-433@v2: SQLite's primary result code for a lock that another connection holds
const sqliteBusyCode = 5

// WO-433@v2: IsBusy reports whether a statement gave up waiting for another writer
func IsBusy(err error) bool {
	var failure *sqlite.Error
	return errors.As(err, &failure) && failure.Code()&0xff == sqliteBusyCode
}
