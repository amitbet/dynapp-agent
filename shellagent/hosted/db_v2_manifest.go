package hosted

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
)

// Database v2 (capability db.v2): named SQLite databases declared on
// server.store, besides the classic db.sqlite.

// CapDatabaseV2 is the server.requires token for named databases,
// connection handles, typed values and cursors.
const CapDatabaseV2 = "db.v2"

const maxNamedDatabases = 8

// storeSchema is the schema name the classic db.sqlite is attached under
// when a connection's main database is a named one. It is reserved, like
// main and temp.
const storeSchema = "store"

var databaseNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// parseDatabases reads server.store "databases".
func (p *Permission) parseDatabases(object map[string]any) error {
	value, present := object["databases"]
	if !present || value == nil {
		return nil
	}
	if p.Permission != PermStore {
		return errors.New("databases is allowed only on server.store")
	}
	list, ok := value.([]any)
	if !ok || len(list) > maxNamedDatabases {
		return fmt.Errorf("server.store databases must list at most %d names", maxNamedDatabases)
	}
	for _, item := range list {
		name, _ := item.(string)
		if !databaseNamePattern.MatchString(name) || name == "main" || name == "temp" || name == storeSchema {
			return fmt.Errorf("server.store has an invalid database name %q (lowercase letters, digits and _; not main, temp or store)", name)
		}
		if slices.Contains(p.Databases, name) {
			return fmt.Errorf("server.store lists database %q twice", name)
		}
		p.Databases = append(p.Databases, name)
	}
	return nil
}

// Databases lists the named databases on server.store.
func (s *Spec) Databases() []string {
	if p := s.permission(PermStore); p != nil {
		return append([]string(nil), p.Databases...)
	}
	return nil
}

// HasDatabase reports whether server.store declares the named database.
func (s *Spec) HasDatabase(name string) bool {
	p := s.permission(PermStore)
	return p != nil && slices.Contains(p.Databases, name)
}

// databaseFile is the path of a named database ("main" is db.sqlite).
func databaseFile(dataDir, name string) string {
	if name == "main" {
		return filepath.Join(dataDir, "db.sqlite")
	}
	return filepath.Join(dataDir, "databases", name+".sqlite")
}
