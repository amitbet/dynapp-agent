package hosted

import (
	"database/sql"
	"os"
	"strings"
	"sync"
)

var sqliteTempDirMu sync.Mutex

// useSQLiteTempDir points SQLite's temporary files (sort and index spills,
// temp tables, statement journals) at dir instead of the system temp
// folder, so hosted databases write only inside the agent's state. The
// setting is process-wide in SQLite; the manager sets it once at startup,
// before servers open databases. Leftovers from a crash are removed first.
func useSQLiteTempDir(dir string) error {
	sqliteTempDirMu.Lock()
	defer sqliteTempDirMu.Unlock()
	_ = os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.Exec("PRAGMA temp_store_directory = '" + strings.ReplaceAll(dir, "'", "''") + "'")
	return err
}
