package repository_test

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/spongepowered/systemofadownload/internal/testutil"
)

var sqlLineComment = regexp.MustCompile(`--[^\n]*`)

// catalogQueries describe a database's schema as sorted lines of text. Column
// order is left out: every query names its columns, and a migration that drops
// a column leaves a gap schema.sql cannot reproduce.
var catalogQueries = []struct {
	name  string
	query string
}{
	{
		name: "tables",
		query: `SELECT relname::text FROM pg_class
WHERE relnamespace = 'public'::regnamespace AND relkind = 'r' ORDER BY 1`,
	},
	{
		name: "columns",
		query: `SELECT format('%s.%s %s notnull=%s default=%s', c.relname, a.attname,
    format_type(a.atttypid, a.atttypmod), a.attnotnull, pg_get_expr(d.adbin, d.adrelid))
FROM pg_attribute a
JOIN pg_class c ON c.oid = a.attrelid AND c.relkind = 'r'
LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
WHERE c.relnamespace = 'public'::regnamespace AND a.attnum > 0 AND NOT a.attisdropped
ORDER BY 1`,
	},
	{
		name: "indexes",
		query: `SELECT format('%s valid=%s ready=%s', pg_get_indexdef(i.indexrelid), i.indisvalid, i.indisready)
FROM pg_index i
JOIN pg_class c ON c.oid = i.indrelid
WHERE c.relnamespace = 'public'::regnamespace
ORDER BY 1`,
	},
	{
		name: "constraints",
		query: `SELECT format('%s %s (%s): %s', conrelid::regclass, conname, contype, pg_get_constraintdef(oid))
FROM pg_constraint WHERE connamespace = 'public'::regnamespace ORDER BY 1`,
	},
	{
		name: "sequences",
		query: `SELECT relname::text FROM pg_class
WHERE relnamespace = 'public'::regnamespace AND relkind = 'S' ORDER BY 1`,
	},
}

// TestIntegration_Migrations keeps db/migrations and db/schema.sql telling the
// same story: the tests and sqlc read schema.sql, production runs the
// migrations.
func TestIntegration_Migrations(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	t.Parallel()

	dir := filepath.Join("..", "..", "db", "migrations")
	ups, err := filepath.Glob(filepath.Join(dir, "*.up.sql"))
	if err != nil || len(ups) == 0 {
		t.Fatalf("no up migrations in %s (%v)", dir, err)
	}
	downs, err := filepath.Glob(filepath.Join(dir, "*.down.sql"))
	if err != nil || len(downs) != len(ups) {
		t.Fatalf("%d down migrations for %d up migrations in %s (%v)", len(downs), len(ups), dir, err)
	}
	// The zero-padded version prefix makes name order the version order.
	slices.Sort(ups)
	slices.Sort(downs)
	slices.Reverse(downs)

	// golang-migrate sends a file as one query, which Postgres runs as one
	// transaction when it holds several statements. CONCURRENTLY refuses that.
	for _, file := range slices.Concat(ups, downs) {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		code := sqlLineComment.ReplaceAllString(string(raw), "")
		if !strings.Contains(strings.ToUpper(code), "CONCURRENTLY") {
			continue
		}
		statements := slices.DeleteFunc(strings.Split(code, ";"), func(statement string) bool {
			return strings.TrimSpace(statement) == ""
		})
		if len(statements) != 1 {
			t.Errorf("%s uses CONCURRENTLY and holds %d statements, want exactly 1",
				filepath.Base(file), len(statements))
		}
	}

	migrated := testutil.NewEmptyPool(t)
	// One Exec per file, without arguments: the same single simple query the
	// migrate CLI sends.
	apply := func(files []string) {
		t.Helper()
		for _, file := range files {
			raw, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := migrated.Exec(t.Context(), string(raw)); err != nil {
				t.Fatalf("applying %s: %v", filepath.Base(file), err)
			}
		}
	}
	catalog := func(pool *pgxpool.Pool) map[string][]string {
		t.Helper()
		out := make(map[string][]string, len(catalogQueries))
		for _, q := range catalogQueries {
			rows, err := pool.Query(t.Context(), q.query)
			if err != nil {
				t.Fatalf("reading %s: %v", q.name, err)
			}
			lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				t.Fatalf("reading %s: %v", q.name, err)
			}
			// An empty database is an empty map.
			if len(lines) > 0 {
				out[q.name] = lines
			}
		}
		return out
	}
	fromSchema := catalog(testutil.NewPool(t))

	steps := []struct {
		name  string
		files []string
		want  map[string][]string
	}{
		{name: "every up migration gives db/schema.sql", files: ups, want: fromSchema},
		{name: "every down migration leaves nothing behind", files: downs},
		{name: "migrating up again gives db/schema.sql", files: ups, want: fromSchema},
	}
	for _, step := range steps {
		apply(step.files)
		if diff := cmp.Diff(step.want, catalog(migrated), cmpopts.EquateEmpty()); diff != "" {
			t.Fatalf("%s: schema mismatch (-want +got):\n%s", step.name, diff)
		}
	}
}
