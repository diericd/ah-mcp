// Package groceries is the memory of the weekly grocery agent: a sqlite file with orders, runs,
// proposals, learnings and household rules. It replaces the db.sh wrapper of the groceries skill
// and runs the same SQL, so both give the same results on the same file.
package groceries

import (
	"bytes"
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"text/template"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed sql/*.sql
var sqlFS embed.FS

// SchemaVersion is the PRAGMA user_version this code expects. db.sh data migrations 1 and 2
// brought older files to it; a fresh file starts there.
const SchemaVersion = 2

const now = `strftime('%Y-%m-%dT%H:%M:%SZ','now')`

// skipReject is true for a slot_reject row (alias r) that still blocks its id: two or more rejects
// or one seen within 28 days, and the id has not landed since.
const skipReject = `(r.reject_count >= 2 OR r.last_seen >= strftime('%Y-%m-%dT%H:%M:%SZ','now','-28 days'))
	AND (r.last_landed IS NULL OR r.last_landed < r.last_seen)`

// Store is an open groceries database.
type Store struct {
	db   *sql.DB
	path string
	logs string
}

// Open opens (or creates) the database at path, backs it up once per UTC day into logs, and
// applies the schema. logs defaults to <dir of path>/logs.
func Open(ctx context.Context, path, logs string) (*Store, error) {
	if path == "" {
		return nil, errors.New("groceries: empty database path")
	}
	if logs == "" {
		logs = filepath.Join(filepath.Dir(path), "logs")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	_, statErr := os.Stat(path)
	fresh := errors.Is(statErr, os.ErrNotExist)
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// Scripts use TEMP tables, which live per connection. No idle connections means every command
	// starts on a fresh connection with no temp tables left over.
	db.SetMaxIdleConns(0)
	s := &Store{db: db, path: path, logs: logs}
	if !fresh {
		if err := s.backup(ctx, ""); err != nil {
			db.Close()
			return nil, fmt.Errorf("groceries: backup: %w", err)
		}
	}
	if err := s.applySchema(ctx, fresh); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// Path returns the database file path.
func (s *Store) Path() string { return s.path }

func (s *Store) applySchema(ctx context.Context, fresh bool) error {
	var v int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil {
		return err
	}
	if !fresh && v < SchemaVersion {
		return fmt.Errorf("groceries: %s is at schema version %d, need %d: run the old `db.sh init` once", s.path, v, SchemaVersion)
	}
	if v > SchemaVersion {
		return fmt.Errorf("groceries: %s is at schema version %d, newer than this server (%d): update the server", s.path, v, SchemaVersion)
	}
	schema, err := sqlFS.ReadFile("sql/schema.sql")
	if err != nil {
		return err
	}
	if _, err := s.run(ctx, string(schema)); err != nil {
		return fmt.Errorf("groceries: schema: %w", err)
	}
	if fresh {
		if _, err := s.db.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", SchemaVersion)); err != nil {
			return err
		}
	}
	return nil
}

// backup writes one consistent copy per UTC day (the first wins) and keeps the newest 8.
// prefix keeps an extra copy out of the rotation.
func (s *Store) backup(ctx context.Context, prefix string) error {
	if err := os.MkdirAll(s.logs, 0o755); err != nil {
		return err
	}
	dst := filepath.Join(s.logs, prefix+"groceries-"+time.Now().UTC().Format("2006-01-02")+".db")
	if _, err := os.Stat(dst); errors.Is(err, os.ErrNotExist) {
		if _, err := s.db.ExecContext(ctx, "VACUUM INTO ?", dst); err != nil {
			return err
		}
	}
	old, _ := filepath.Glob(filepath.Join(s.logs, "groceries-*.db"))
	sort.Sort(sort.Reverse(sort.StringSlice(old)))
	for i, f := range old {
		if i >= 8 {
			os.Remove(f)
			os.Remove(f + "-wal")
			os.Remove(f + "-shm")
		}
	}
	return nil
}

// render fills a template from sql/ with validated values only.
func render(name string, data map[string]any) (string, error) {
	b, err := sqlFS.ReadFile("sql/" + name)
	if err != nil {
		return "", err
	}
	t, err := template.New(name).Option("missingkey=error").Parse(string(b))
	if err != nil {
		return "", err
	}
	if data == nil {
		data = map[string]any{}
	}
	data["NOW"] = now
	data["SKIP"] = skipReject
	var out bytes.Buffer
	if err := t.Execute(&out, data); err != nil {
		return "", err
	}
	return out.String(), nil
}

var stmtEnd = regexp.MustCompile(`;[ \t]*\n`)

// statements splits a script on a semicolon at the end of a line, after dropping full-line
// comments. The embedded scripts keep every statement end on its own line end.
func statements(script string) []string {
	var b strings.Builder
	for _, line := range strings.Split(script, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "--") || strings.HasPrefix(t, ".") || strings.HasPrefix(t, "PRAGMA journal_mode") || strings.HasPrefix(t, "PRAGMA foreign_keys") {
			continue
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	var out []string
	for _, st := range stmtEnd.Split(b.String()+"\n", -1) {
		if strings.TrimSpace(st) != "" {
			out = append(out, st)
		}
	}
	return out
}

// run executes a script on one connection, the way `sqlite3 -bail` does. Every SELECT prints its
// first column per row (NULL as an empty line), which is how the scripts report. On an error the
// open transaction is rolled back. args bind to `?` in the first statement only.
func (s *Store) run(ctx context.Context, script string, args ...any) ([]string, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	return runOn(ctx, conn, script, args...)
}

func runOn(ctx context.Context, conn *sql.Conn, script string, args ...any) ([]string, error) {
	var lines []string
	for i, st := range statements(script) {
		var a []any
		if i == 0 {
			a = args
		}
		head := strings.ToUpper(strings.TrimSpace(st))
		if strings.HasPrefix(head, "SELECT") || strings.HasPrefix(head, "WITH") {
			rows, err := conn.QueryContext(ctx, st, a...)
			if err != nil {
				conn.ExecContext(ctx, "ROLLBACK")
				return lines, fmt.Errorf("%w\nin: %s", err, firstLine(st))
			}
			cols, _ := rows.Columns()
			for rows.Next() {
				vals := make([]any, len(cols))
				ptrs := make([]any, len(cols))
				for j := range vals {
					ptrs[j] = &vals[j]
				}
				if err := rows.Scan(ptrs...); err != nil {
					rows.Close()
					return lines, err
				}
				lines = append(lines, text(vals[0]))
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				conn.ExecContext(ctx, "ROLLBACK")
				return lines, err
			}
			continue
		}
		if _, err := conn.ExecContext(ctx, st, a...); err != nil {
			conn.ExecContext(ctx, "ROLLBACK")
			return lines, fmt.Errorf("%w\nin: %s", err, firstLine(st))
		}
	}
	return lines, nil
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i > 0 {
		return s[:i]
	}
	return s
}

func text(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case []byte:
		return string(t)
	case string:
		return t
	case int64:
		return fmt.Sprint(t)
	case float64:
		return fmt.Sprint(t)
	default:
		return fmt.Sprint(t)
	}
}
