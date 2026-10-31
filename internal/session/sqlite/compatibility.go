package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
)

const (
	sessionApplicationID = 0x434f564f // COVO
	sessionFormatVersion = 1
)

var ErrSessionCompatibility = errors.New("incompatible session database")

type compatibilityReader interface {
	schemaReader
	QueryRow(string, ...any) *sql.Row
}

func compatibilityError(format string, args ...any) error {
	return fmt.Errorf("%w: %s; use a compatible covo-agent build or restore a compatible backup; the database will not be reset",
		ErrSessionCompatibility, fmt.Sprintf(format, args...))
}

func databaseApplicationID(reader compatibilityReader) (int, error) {
	var id int
	if err := reader.QueryRow(`PRAGMA application_id`).Scan(&id); err != nil {
		return 0, fmt.Errorf("read session database identity: %w", err)
	}
	if id != 0 && id != sessionApplicationID {
		return 0, compatibilityError("application_id=%d belongs to another application", id)
	}
	return id, nil
}

// An absent or empty version table is the only versionless legacy format.
func databaseFormatVersion(reader compatibilityReader) (int, error) {
	var kind string
	err := reader.QueryRow(`SELECT type FROM sqlite_schema WHERE name='schema_version' COLLATE NOCASE`).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read session version table: %w", err)
	}
	if kind != "table" {
		return 0, compatibilityError("schema_version is not a table")
	}
	columns, err := sessionColumns(reader, "schema_version")
	if err != nil {
		return 0, err
	}
	found := false
	for _, column := range columns {
		if strings.EqualFold(column.name, "version") {
			found = strings.EqualFold(column.kind, "INTEGER") && column.primary == 1
		} else if column.primary != 0 {
			return 0, compatibilityError("schema_version has an unrecognized primary key")
		}
	}
	if !found {
		return 0, compatibilityError("schema_version.version is not an INTEGER PRIMARY KEY")
	}
	rows, err := reader.Query(`SELECT version FROM schema_version LIMIT 2`)
	if err != nil {
		return 0, fmt.Errorf("read session format version: %w", err)
	}
	defer rows.Close()
	version := 0
	for rows.Next() {
		var value any
		if err := rows.Scan(&value); err != nil {
			return 0, err
		}
		integer, ok := value.(int64)
		if !ok || integer <= 0 || integer != sessionFormatVersion {
			return 0, compatibilityError("unsupported schema_version=%v (this build supports %d)", value, sessionFormatVersion)
		}
		if version != 0 {
			return 0, compatibilityError("schema_version must contain exactly one version")
		}
		version = int(integer)
	}
	return version, rows.Err()
}

func requireCurrentSessionFormat(reader compatibilityReader) error {
	id, err := databaseApplicationID(reader)
	if err != nil {
		return err
	}
	version, err := databaseFormatVersion(reader)
	if err != nil {
		return err
	}
	if id != sessionApplicationID || version != sessionFormatVersion {
		return compatibilityError("session identity/version marker is missing or inconsistent (application_id=%d, version=%d)", id, version)
	}
	return nil
}

// Returns true only for an empty or recognized, unstamped legacy database.
func checkSessionCompatibility(reader compatibilityReader) (bool, error) {
	id, err := databaseApplicationID(reader)
	if err != nil {
		return false, err
	}
	version, err := databaseFormatVersion(reader)
	if err != nil {
		return false, err
	}
	if id == sessionApplicationID && version != sessionFormatVersion || id == 0 && version != 0 {
		return false, compatibilityError("session identity/version markers disagree (application_id=%d, version=%d)", id, version)
	}
	legacy := id == 0
	if legacy {
		var userVersion int
		if err := reader.QueryRow(`PRAGMA user_version`).Scan(&userVersion); err != nil {
			return false, err
		}
		if userVersion != 0 {
			return false, compatibilityError("unrecognized legacy user_version=%d", userVersion)
		}
	}
	if err := validateSessionLayout(reader, legacy); err != nil {
		return false, err
	}
	return legacy, nil
}

func validateSessionLayout(reader compatibilityReader, legacy bool) error {
	expected, err := expectedSessionColumns()
	if err != nil {
		return err
	}
	var ftsKind, ftsSQL string
	if err := reader.QueryRow(`SELECT type,sql FROM sqlite_schema WHERE name='messages_fts' COLLATE NOCASE`).Scan(&ftsKind, &ftsSQL); err == nil {
		if err := validateSessionFTS(ftsKind, ftsSQL); err != nil {
			return err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	present := make(map[string]bool)
	for _, table := range []string{"sessions", "messages", "prompt_queue"} {
		var kind string
		err := reader.QueryRow(`SELECT type FROM sqlite_schema WHERE name=? COLLATE NOCASE`, table).Scan(&kind)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if kind != "table" {
			return compatibilityError("%s is not a table", table)
		}
		present[table] = true
		actual, err := sessionColumns(reader, table)
		if err != nil {
			return err
		}
		columns := make(map[string]sessionColumn, len(actual))
		for _, column := range actual {
			columns[strings.ToLower(column.name)] = column
			if column.primary != 0 {
				matches := false
				for _, want := range expected[table] {
					matches = matches || strings.EqualFold(column.name, want.name) && column.primary == want.primary
				}
				if !matches {
					return compatibilityError("unrecognized primary key %s.%s", table, column.name)
				}
			}
		}
		for _, want := range expected[table] {
			column, exists := columns[want.name]
			if !exists {
				if want.primary != 0 || want.required != 0 && !want.defaultValue.Valid {
					return compatibilityError("cannot safely repair required column %s.%s", table, want.name)
				}
				continue
			}
			if sqliteAffinity(column.kind) != sqliteAffinity(want.kind) || column.primary != want.primary {
				return compatibilityError("unrecognized column layout %s.%s", table, want.name)
			}
		}
	}
	if !legacy {
		for _, table := range []string{"sessions", "messages", "prompt_queue"} {
			if !present[table] {
				return compatibilityError("stamped database is missing table %s", table)
			}
		}
		return nil
	}
	if present["sessions"] {
		return nil
	}
	var objects int
	if err := reader.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE name NOT GLOB 'sqlite_*'`).Scan(&objects); err != nil {
		return err
	}
	if objects != 0 {
		return compatibilityError("unversioned database has no recognized sessions table")
	}
	return nil
}

func sqliteAffinity(kind string) string {
	kind = strings.ToUpper(kind)
	switch {
	case strings.Contains(kind, "INT"):
		return "INTEGER"
	case strings.Contains(kind, "CHAR"), strings.Contains(kind, "CLOB"), strings.Contains(kind, "TEXT"):
		return "TEXT"
	case kind == "", strings.Contains(kind, "BLOB"):
		return "BLOB"
	case strings.Contains(kind, "REAL"), strings.Contains(kind, "FLOA"), strings.Contains(kind, "DOUB"):
		return "REAL"
	default:
		return "NUMERIC"
	}
}

// Read-only preflight avoids applying journal pragmas to an incompatible file.
// Migration rechecks under the writer lock; this is not a filesystem CAS.
func preflightSessionDatabase(dsn string) error {
	uri, err := url.Parse(dsn)
	if err != nil {
		return err
	}
	path := uri.Path
	if path == "" && uri.Opaque != "" {
		path, err = url.PathUnescape(uri.Opaque)
		if err != nil {
			return err
		}
	}
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	params := uri.Query()
	params.Set("mode", "ro")
	params.Del("_txlock")
	params.Del("_pragma")
	params.Add("_pragma", "busy_timeout(5000)")
	uri.RawQuery = params.Encode()
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return err
	}
	defer db.Close()
	return retryWriterAdmission(context.Background(), func() error {
		tx, err := db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		_, err = checkSessionCompatibility(tx)
		return err
	})
}
