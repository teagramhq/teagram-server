//nolint:testpackage // Tests exercise internal generator and rewrite invariants.
package sqlport

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	sqlite3 "github.com/ncruces/go-sqlite3"
)

func TestRewriteQueryPreservesPositionalParameterIdentity(t *testing.T) {
	got, err := rewriteQuery("RepeatedOutOfOrder", `SELECT $2::bigint AS second, $1::bigint AS first, $2::bigint AS again`)
	if err != nil {
		t.Fatalf("rewrite query: %v", err)
	}
	want := `SELECT CAST(sqlc.arg(positional_2) AS INTEGER) AS second, CAST(sqlc.arg(positional_1) AS INTEGER) AS first, CAST(sqlc.arg(positional_2) AS INTEGER) AS again`
	if got != want {
		t.Fatalf("rewritten query = %q, want %q", got, want)
	}
}

func TestRewriteQueryCastsIntervalArgumentsToIntegerMicros(t *testing.T) {
	got, err := rewriteQuery("LeaseExpiry", `SELECT clock_timestamp() + $1::interval`)
	if err != nil {
		t.Fatalf("rewrite query: %v", err)
	}
	want := `SELECT sqlite_now_unix_micros() + CAST(sqlc.arg(positional_1) AS INTEGER)`
	if got != want {
		t.Fatalf("rewritten query = %q, want %q", got, want)
	}
}

func TestRewriteQueryMarksNonParameterIntervalCastsAsPending(t *testing.T) {
	_, err := rewriteQuery("IntervalLiteral", `SELECT now() + '1 minute'::interval`)
	var unsupported unsupportedConstructError
	if !errors.As(err, &unsupported) || unsupported.query != "IntervalLiteral" || unsupported.construct != "cast to interval" {
		t.Fatalf("rewrite error = %#v, want interval literal pending", err)
	}
}

func TestRewriteQueryMarksUnknownFunctionAsPending(t *testing.T) {
	for _, query := range []struct{ name, sql, function string }{
		{"UnknownDatePart", `SELECT date_part('year', created_at) FROM records`, "date_part"},
		{"UnknownDateBin", `SELECT date_bin('1 hour', created_at, '2000-01-01') FROM records`, "date_bin"},
	} {
		_, err := rewriteQuery(query.name, query.sql)
		var unsupported unsupportedConstructError
		if !errors.As(err, &unsupported) || unsupported.query != query.name || !strings.Contains(unsupported.construct, query.function) {
			t.Errorf("rewrite %s error = %#v, want query and unsupported %s function", query.name, err, query.function)
		}
	}
}

func TestRewriteQueryRemovesCatalogQualifierAndCompilesWithSQLite(t *testing.T) {
	got, err := rewriteQuery("CatalogLower", `SELECT pg_catalog.lower('Files_ID_Seq')`)
	if err != nil {
		t.Fatalf("rewrite query: %v", err)
	}
	if got != `SELECT lower('Files_ID_Seq')` {
		t.Fatalf("rewritten query = %q, want unqualified SQLite lower()", got)
	}
	validateWithSQLite(t, got)
}

func TestRewriteQueryMarksLimitAllAsPending(t *testing.T) {
	_, err := rewriteQuery("UnboundedLimit", `SELECT 1 LIMIT ALL`)
	var unsupported unsupportedConstructError
	if !errors.As(err, &unsupported) || unsupported.query != "UnboundedLimit" || unsupported.construct != "LIMIT ALL" {
		t.Fatalf("rewrite error = %#v, want named LIMIT ALL pending", err)
	}
}

func TestRewriteQueryConvertsRowConstructorsForSQLite(t *testing.T) {
	got, err := rewriteQuery("TupleComparison", `SELECT (1, 2) > ROW(1, 1)`)
	if err != nil {
		t.Fatalf("rewrite query: %v", err)
	}
	if got != `SELECT (1, 2) > (1, 1)` {
		t.Fatalf("rewritten query = %q, want SQLite row-value comparison", got)
	}
	validateWithSQLite(t, got)
}

func TestSQLiteValidationReportsQueryAndSyntaxError(t *testing.T) {
	err := validateSQLiteQuery("InvalidSQLiteSyntax", `SELECT (1`)
	var unsupported unsupportedConstructError
	if !errors.As(err, &unsupported) || unsupported.query != "InvalidSQLiteSyntax" || !strings.Contains(unsupported.construct, "SQLite SQL error") {
		t.Fatalf("SQLite validation error = %#v, want named SQLite syntax error", err)
	}
}

func TestSQLiteQueryValidatorChecksAgainstMigrationSchema(t *testing.T) {
	start, err := filepath.Abs(".")
	if err != nil {
		t.Fatalf("resolve test directory: %v", err)
	}
	root, err := repositoryRoot(start)
	if err != nil {
		t.Fatalf("find repository root: %v", err)
	}
	validator, err := newSQLiteQueryValidator(root)
	if err != nil {
		t.Fatalf("create SQLite query validator: %v", err)
	}
	defer func() {
		if err := validator.Close(); err != nil {
			t.Errorf("close SQLite query validator: %v", err)
		}
	}()
	if err := validator.Validate("ChatIDs", `SELECT id FROM chats`); err != nil {
		t.Fatalf("validate SQLite query against chats schema: %v", err)
	}
	err = validator.Validate("UnknownFunction", `SELECT missing_sqlite_function(title) FROM chats`)
	var unsupported unsupportedConstructError
	if !errors.As(err, &unsupported) || unsupported.query != "UnknownFunction" || !strings.Contains(unsupported.construct, "missing_sqlite_function") {
		t.Fatalf("SQLite validation error = %#v, want named unsupported function error", err)
	}
}

func validateWithSQLite(t *testing.T, query string) {
	t.Helper()
	conn, err := sqlite3.Open(":memory:")
	if err != nil {
		t.Fatalf("open SQLite validator: %v", err)
	}
	defer func() {
		if err := conn.Close(); err != nil {
			t.Errorf("close SQLite validator: %v", err)
		}
	}()
	stmt, tail, err := conn.Prepare(query)
	if err != nil {
		t.Fatalf("SQLite rejected final query %q: %v", query, err)
	}
	if stmt != nil {
		if err := stmt.Close(); err != nil {
			t.Fatalf("close prepared SQLite query: %v", err)
		}
	}
	if strings.TrimSpace(tail) != "" {
		t.Fatalf("SQLite left trailing SQL after preparing %q: %q", query, tail)
	}
}

func TestRewriteSQLiteArgumentsUsesPostgresParameterOrder(t *testing.T) {
	got, err := rewriteSQLiteArguments("RepeatedOutOfOrder", `SELECT sqlc.arg(local_id), sqlc.arg(owner_id), sqlc.arg(local_id)`, map[int]string{1: "owner_id", 2: "local_id"})
	if err != nil {
		t.Fatalf("rewrite SQLite arguments: %v", err)
	}
	want := `SELECT ?2, ?1, ?2`
	if got != want {
		t.Fatalf("rewritten query = %q, want %q", got, want)
	}
}

func TestRewriteSQLiteArgumentsMatchesAcronymParameterNames(t *testing.T) {
	got, err := rewriteSQLiteArguments("AcronymArgument", `SELECT sqlc.arg(g_a_or_b)`, map[int]string{1: "ga_or_b"})
	if err != nil {
		t.Fatalf("rewrite SQLite arguments: %v", err)
	}
	if got != `SELECT ?1` {
		t.Fatalf("rewritten query = %q, want %q", got, `SELECT ?1`)
	}
}

func TestRewriteSQLiteArgumentsLeavesQuotedTextAndCommentsAlone(t *testing.T) {
	got, err := rewriteSQLiteArguments("QuotedArguments", `SELECT sqlc.arg(id), 'sqlc.arg(id)' -- sqlc.arg(id)`, map[int]string{1: "id"})
	if err != nil {
		t.Fatalf("rewrite SQLite arguments: %v", err)
	}
	want := `SELECT ?1, 'sqlc.arg(id)' -- sqlc.arg(id)`
	if got != want {
		t.Fatalf("rewritten query = %q, want %q", got, want)
	}
}

func TestRewriteSQLiteArgumentsRejectsUnknownParameter(t *testing.T) {
	_, err := rewriteSQLiteArguments("UnknownArgument", `SELECT sqlc.arg(missing)`, map[int]string{1: "id"})
	if err == nil || !strings.Contains(err.Error(), "UnknownArgument") || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("rewrite error = %v, want query and parameter name", err)
	}
}

func TestGenerateSQLitePackageFromPostgresRewritesCallsAndOmitsPendingMethods(t *testing.T) {
	root := t.TempDir()
	postgresDir := filepath.Join(root, "db")
	sqliteDir := filepath.Join(root, "dbsqlite")
	if err := os.MkdirAll(postgresDir, 0o700); err != nil {
		t.Fatal(err)
	}
	models := "// Code generated by sqlc. DO NOT EDIT.\n\npackage db\n\n// User is the generated test model.\ntype User struct { ID int64 }\n"
	if err := os.WriteFile(filepath.Join(postgresDir, "models.go"), []byte(models), 0o600); err != nil {
		t.Fatal(err)
	}
	queries := `package db

import "context"

const getUser = ` + "`" + `-- name: GetUser :one
SELECT id FROM users WHERE owner_id = $1::bigint
` + "`" + `

type GetUserParams struct { OwnerID int64 }

func (q *Queries) GetUser(ctx context.Context, arg GetUserParams) (int64, error) {
	row := q.db.QueryRow(ctx, getUser, arg.OwnerID)
	var id int64
	err := row.Scan(&id)
	return id, err
}

const tryConsume = ` + "`" + `-- name: TryConsume :one
INSERT INTO rate_limits (subject_id) VALUES ($1) RETURNING subject_id
` + "`" + `

type TryConsumeParams struct { SubjectID int64 }

func (q *Queries) TryConsume(ctx context.Context, arg TryConsumeParams) (int64, error) {
	row := q.db.QueryRow(ctx, tryConsume, arg.SubjectID)
	var id int64
	err := row.Scan(&id)
	return id, err
}

const deleteEvents = ` + "`" + `-- name: DeleteEvents :many
DELETE FROM rate_limits WHERE subject_id = $1 RETURNING subject_id
` + "`" + `

type DeleteEventsParams struct { SubjectID int64 }

func (q *Queries) DeleteEvents(ctx context.Context, arg DeleteEventsParams) ([]int64, error) {
	rows, err := q.db.Query(ctx, deleteEvents, arg.SubjectID)
	if err != nil { return nil, err }
	defer rows.Close()
	return nil, rows.Err()
}

const notPorted = ` + "`" + `-- name: NotPorted :many
SELECT id FROM users
` + "`" + `

type NotPortedParams struct { ID int64 }

// NotPorted must stay unavailable to SQLite callers.
func (q *Queries) NotPorted(ctx context.Context) ([]int64, error) {
	rows, err := q.db.Query(ctx, notPorted)
	if err != nil { return nil, err }
	defer rows.Close()
	return nil, rows.Err()
}

const setUser = ` + "`" + `-- name: SetUser :execrows
UPDATE users SET id = $1 WHERE id = $2
` + "`" + `

type SetUserParams struct { NewID int64; ID int64 }

func (q *Queries) SetUser(ctx context.Context, arg SetUserParams) (int64, error) {
	result, err := q.db.Exec(ctx, setUser, arg.NewID, arg.ID)
	if err != nil { return 0, err }
	return result.RowsAffected(), nil
}
`
	if err := os.WriteFile(filepath.Join(postgresDir, "users.sql.go"), []byte(queries), 0o600); err != nil {
		t.Fatal(err)
	}
	prepared := preparedQueries{
		queries: []namedQuery{
			{name: "GetUser", text: "-- name: GetUser :one\nSELECT id FROM users WHERE owner_id = sqlc.arg(owner_id)::bigint"},
			{name: "TryConsume", text: "-- name: TryConsume :one\nINSERT INTO rate_limits (subject_id) VALUES (sqlc.arg(subject_id)) RETURNING subject_id"},
			{name: "DeleteEvents", text: "-- name: DeleteEvents :many\nDELETE FROM rate_limits WHERE subject_id = sqlc.arg(subject_id) RETURNING subject_id"},
			{name: "SetUser", text: "-- name: SetUser :execrows\nUPDATE users SET id = sqlc.arg(new_id) WHERE id = sqlc.arg(id)"},
		},
		pending: map[string]string{"NotPorted": "LATERAL"},
	}
	positions := map[string]map[int]string{
		"GetUser":      {1: "owner_id"},
		"TryConsume":   {1: "subject_id"},
		"DeleteEvents": {1: "subject_id"},
		"SetUser":      {1: "new_id", 2: "id"},
		"NotPorted":    {},
	}
	if err := writeSQLitePackageFromPostgres(postgresDir, sqliteDir, prepared, positions); err != nil {
		t.Fatalf("generate SQLite package: %v", err)
	}
	generated, err := os.ReadFile(filepath.Join(sqliteDir, "users.sql.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"package dbsqlite", "WHERE owner_id = ?1", "q.db.QueryRowContext(ctx, getUser", "q.WriteQueryRowContext(ctx, tryConsume", "q.WriteQueryContext(ctx, deleteEvents", "arg.OwnerID", "return result.RowsAffected()"} {
		if !strings.Contains(string(generated), want) {
			t.Errorf("generated SQLite query file does not contain %q:\n%s", want, generated)
		}
	}
	for _, unwanted := range []string{"NotPorted(ctx", "const notPorted", "NotPortedParams", "NotPorted must stay unavailable", "q.db.QueryContext(ctx, deleteEvents", "RowsAffected(), nil"} {
		if strings.Contains(string(generated), unwanted) {
			t.Errorf("generated SQLite package retained %q:\n%s", unwanted, generated)
		}
	}
	generatedModels, err := os.ReadFile(filepath.Join(sqliteDir, "models.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(generatedModels), "package dbsqlite") || !strings.Contains(string(generatedModels), "// Code generated by sqlc. DO NOT EDIT.") || !strings.Contains(string(generatedModels), "// User is the generated test model.\ntype User struct") {
		t.Fatalf("generated SQLite models were not copied: %s", generatedModels)
	}
	generatedDB, err := os.ReadFile(filepath.Join(sqliteDir, "db.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"QueryContext(context.Context, string, ...interface{}) (*sqlite.Rows, error)",
		"WriteQueryContext(context.Context, string, ...interface{}) (*sqlite.Rows, error)",
		"WriteQueryRowContext(context.Context, string, ...interface{}) *sqlite.Row",
		"func (q *Queries) ReadQueryRowContext(ctx context.Context, query string, args ...interface{}) *sqlite.Row",
		"func (q *Queries) QueryContext(ctx context.Context, query string, args ...interface{}) (*sqlite.Rows, error)",
		"func (q *Queries) QueryRowContext(ctx context.Context, query string, args ...interface{}) *sqlite.Row",
		"func (q *Queries) WriteQueryContext(ctx context.Context, query string, args ...interface{}) (*sqlite.Rows, error)",
		"func (q *Queries) WriteQueryRowContext(ctx context.Context, query string, args ...interface{}) *sqlite.Row",
		"return q.db.WriteQueryContext(ctx, query, args...)",
		"return q.db.WriteQueryRowContext(ctx, query, args...)",
	} {
		if !strings.Contains(string(generatedDB), want) {
			t.Errorf("generated SQLite DBTX helper does not contain %q: %s", want, generatedDB)
		}
	}
	bulkWrites, err := os.ReadFile(filepath.Join(sqliteDir, "message_writes.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"func ValidateMessageWriteArrayLengths(query string",
		"func ValidateMessageWriteUniqueIDs(query, name string",
		"func ValidateMessageWriteUniquePairs(query, firstName string",
		"func hasDuplicateMessageWriteID(values []int64) bool",
		"func (q *Queries) withWriteTx(ctx context.Context",
	} {
		if !strings.Contains(string(bulkWrites), want) {
			t.Errorf("generated SQLite message-write helpers do not contain %q: %s", want, bulkWrites)
		}
	}
}

func TestSQLiteAcknowledgementUsesGeneratedOverrideQuery(t *testing.T) {
	query := namedQuery{
		name: "AcknowledgeChatRemovalEventsForState",
		text: `-- name: AcknowledgeChatRemovalEventsForState :many
SELECT state_rows.chat_id, state_rows.resume_date
FROM chat_removal_client_state_history AS state_rows
WHERE state_rows.owner_id = sqlc.arg(owner_id)
  AND state_rows.auth_key_id = sqlc.arg(auth_key_id)
  AND state_rows.difference_state_date = sqlc.arg(difference_state_date)
  AND state_rows.difference_state_pts <= sqlc.arg(request_pts)
  AND state_rows.difference_state_qts <= sqlc.arg(request_qts)`,
	}
	source := []byte(`package db

import "context"

const acknowledgeChatRemovalEventsForState = "-- name: AcknowledgeChatRemovalEventsForState :many\nSELECT 1"

type AcknowledgeChatRemovalEventsForStateParams struct {
	OwnerID int64
	AuthKeyID int64
	DifferenceStateDate int64
	RequestPts int64
	RequestQts int64
}

func (q *Queries) AcknowledgeChatRemovalEventsForState(ctx context.Context, arg AcknowledgeChatRemovalEventsForStateParams) ([]int64, error) {
	return nil, nil
}
`)
	generated, _, _, err := adaptPostgresQueryFile("chats.sql.go", source,
		map[string]namedQuery{query.name: query}, map[string]string{},
		map[string]map[int]string{query.name: {1: "owner_id", 2: "auth_key_id", 3: "difference_state_date", 4: "request_pts", 5: "request_qts"}},
	)
	if err != nil {
		t.Fatalf("generate acknowledgement override: %v", err)
	}
	for _, want := range []string{
		"SELECT state_rows.chat_id, state_rows.resume_date",
	} {
		if !strings.Contains(string(generated), want) {
			t.Errorf("generated acknowledgement query does not contain %q:\n%s", want, generated)
		}
	}
	if !strings.Contains(sqliteMessageWritesSource, "txQueries.db.QueryContext(writeCtx, acknowledgeChatRemovalEventsForState") {
		t.Fatal("generated acknowledgement method does not use its override query constant")
	}
	if strings.Contains(sqliteMessageWritesSource, "readChatRemovalAcknowledgementRows") {
		t.Fatal("generated acknowledgement method retained a duplicate SQL constant")
	}
}

func TestBulkMessageInsertCustomQueriesDeferDuplicateKeysToSQLite(t *testing.T) {
	for _, name := range []string{
		"InsertAlbumMessages",
		"InsertChannelAlbumMessages",
		"InsertChannelForwardMessages",
		"InsertNewMessageEvents",
		"InsertChannelNewMessageEvents",
	} {
		body := sqliteCustomQueryBodies[name]
		if !strings.Contains(body, "ValidateMessageWriteArrayLengths") {
			t.Errorf("%s no longer validates parallel array lengths", name)
		}
		if strings.Contains(body, "ValidateMessageWriteUnique") {
			t.Errorf("%s redundantly validates keys already enforced by SQLite", name)
		}
	}
	if !strings.Contains(sqliteCustomQueryBodies["UpsertDialogs"], "ValidateMessageWriteUniquePairs") {
		t.Fatal("UpsertDialogs lost its duplicate-conflict guard")
	}
}

func TestSQLiteChannelPostMarkerHasSingleLastPostAtWriter(t *testing.T) {
	queryDir := filepath.Join("..", "..", "internal", "store", "sqlite", "queries")
	entries, err := os.ReadDir(queryDir)
	if err != nil {
		t.Fatalf("read SQLite query directory: %v", err)
	}
	updateLastPostAt := regexp.MustCompile(`(?is)\bupdate\s+channel_participants\b.*?\bset\b.*?\blast_post_at\s*=`)
	var writers []string
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".sql" {
			continue
		}
		contents, err := os.ReadFile(filepath.Join(queryDir, entry.Name()))
		if err != nil {
			t.Fatalf("read SQLite query %s: %v", entry.Name(), err)
		}
		if updateLastPostAt.Match(contents) {
			writers = append(writers, entry.Name())
		}
	}
	if !reflect.DeepEqual(writers, []string{"UpdateChannelPostMarker.sql"}) {
		t.Fatalf("SQLite last_post_at writers = %v, want only UpdateChannelPostMarker.sql", writers)
	}
}

func TestSQLiteRetentionWritesAreGeneratedWithCanonicalMethods(t *testing.T) {
	outputDir := t.TempDir()
	if err := writeSQLiteRetentionWrites(outputDir); err != nil {
		t.Fatalf("generate SQLite retention writes: %v", err)
	}
	methods, err := loadSQLiteQueryMethods(outputDir)
	if err != nil {
		t.Fatalf("load generated SQLite retention methods: %v", err)
	}
	for _, name := range []string{"ExtendMessageDeleteReceiptRetention", "ConfirmErasureFlushPosition"} {
		if _, ok := methods[name]; !ok {
			t.Errorf("generated SQLite retention methods do not include %s", name)
		}
	}
}

func TestSQLiteWriteReturningQueryRecognizesCTEWrites(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		query string
		want  bool
	}{
		{
			name:  "update with returning",
			query: `WITH clock AS MATERIALIZED (SELECT 1 AS at) UPDATE auth_keys SET user_id = NULL RETURNING id`,
			want:  true,
		},
		{
			name:  "insert with returning",
			query: `WITH clock AS MATERIALIZED (SELECT 1 AS at) INSERT INTO receipts (id) SELECT at FROM clock RETURNING id`,
			want:  true,
		},
		{
			name:  "read CTE containing a returning word",
			query: `WITH sample AS (SELECT 'RETURNING' AS label) SELECT label FROM sample`,
			want:  false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sqliteWriteReturningQuery(tc.query); got != tc.want {
				t.Fatalf("sqliteWriteReturningQuery(%q) = %t, want %t", tc.query, got, tc.want)
			}
		})
	}
}

func TestRewriteQueryNamesPositionalParametersFromPostgresArgs(t *testing.T) {
	got, err := rewriteQueryWithPositions("RepeatedOutOfOrder", `SELECT $2::bigint AS second, $1::bigint AS first, $2::bigint AS again`, map[int]string{1: "owner_id", 2: "local_id"})
	if err != nil {
		t.Fatalf("rewrite query: %v", err)
	}
	want := `SELECT CAST(sqlc.arg(local_id) AS INTEGER) AS second, CAST(sqlc.arg(owner_id) AS INTEGER) AS first, CAST(sqlc.arg(local_id) AS INTEGER) AS again`
	if got != want {
		t.Fatalf("rewritten query = %q, want %q", got, want)
	}
}

func TestRewriteQueryUsesIntegerMicrosecondClock(t *testing.T) {
	got, err := rewriteQuery("ClockValues", `SELECT now(), statement_timestamp(), $1::timestamptz`)
	if err != nil {
		t.Fatalf("rewrite query: %v", err)
	}
	want := `SELECT sqlite_now_unix_micros(), sqlite_now_unix_micros(), CAST(sqlc.arg(positional_1) AS INTEGER)`
	if got != want {
		t.Fatalf("rewritten query = %q, want %q", got, want)
	}
}

func TestRewriteQueryUsesSQLitePostgresGreatestAndLeastFunctions(t *testing.T) {
	got, err := rewriteQuery("ClampedOffsets", `SELECT GREATEST(0::bigint, $1::bigint), LEAST($2::bigint, 100::bigint)`)
	if err != nil {
		t.Fatalf("rewrite query: %v", err)
	}
	want := `SELECT sqlite_greatest(CAST(0 AS INTEGER), CAST(sqlc.arg(positional_1) AS INTEGER)), sqlite_least(CAST(sqlc.arg(positional_2) AS INTEGER), CAST(100 AS INTEGER))`
	if got != want {
		t.Fatalf("rewritten query = %q, want %q", got, want)
	}
}

func TestRewriteQueryUsesIndexableJSONEachArrayMembership(t *testing.T) {
	got, err := rewriteQuery("UsersByIDs", `SELECT id FROM users WHERE id = ANY($2::bigint[]) AND kind = $1`)
	if err != nil {
		t.Fatalf("rewrite query: %v", err)
	}
	want := `SELECT id FROM users WHERE id IN (SELECT value FROM json_each(CAST(sqlc.arg(positional_2) AS TEXT))) AND kind = sqlc.arg(positional_1)`
	if got != want {
		t.Fatalf("rewritten query = %q, want %q", got, want)
	}
}

func TestRewriteQueryMarksUnnestAsPending(t *testing.T) {
	_, err := rewriteQuery("PairedIDs", `SELECT owner_values.owner_id, local_values.local_id FROM unnest(sqlc.arg(owner_ids)::bigint[]) WITH ORDINALITY AS owner_values(owner_id, ordinal) JOIN unnest(sqlc.arg(local_ids)::bigint[]) WITH ORDINALITY AS local_values(local_id, ordinal) USING (ordinal)`)
	var unsupported unsupportedConstructError
	if !errors.As(err, &unsupported) || unsupported.query != "PairedIDs" || unsupported.construct != "unnest" {
		t.Fatalf("rewrite error = %#v, want named unnest pending", err)
	}
}

func TestRewriteQueryLeavesPostgresLikeTextInCommentsAndStringsAlone(t *testing.T) {
	input := `SELECT '$1::bigint LATERAL now()' AS text -- FOR UPDATE $2
FROM users WHERE id = $1`
	got, err := rewriteQuery("QuotedText", input)
	if err != nil {
		t.Fatalf("rewrite query: %v", err)
	}
	want := `SELECT '$1::bigint LATERAL now()' AS text -- FOR UPDATE $2
FROM users WHERE id = sqlc.arg(positional_1)`
	if got != want {
		t.Fatalf("rewritten query = %q, want %q", got, want)
	}
}

func TestRewriteQueryHandlesMultipleCastsInOneStatement(t *testing.T) {
	got, err := rewriteQuery("ActiveOrdinaryMessageInDialog", `-- ActiveOrdinaryMessageInDialog is the authoritative lookup.
-- name: ActiveOrdinaryMessageInDialog :one
SELECT messages.local_id FROM messages WHERE owner_id = sqlc.arg(owner_id)::bigint AND local_id = sqlc.arg(local_id)::bigint AND peer_type = sqlc.arg(peer_type)::smallint AND peer_id = sqlc.arg(peer_id)::bigint AND (expires_at IS NULL OR expires_at > statement_timestamp())`)
	if err != nil {
		t.Fatalf("rewrite query: %v", err)
	}
	if strings.Count(got, "CAST(") != 4 || !strings.Contains(got, "sqlite_now_unix_micros()") {
		t.Fatalf("rewritten query = %q, want four casts and integer clock", got)
	}
}

func TestGenerateSQLitePositionalProbeKeepsItInTestPackage(t *testing.T) {
	root := t.TempDir()
	queryDir := filepath.Join(root, "internal", "store", "sqlite", "testdata")
	if err := os.MkdirAll(queryDir, 0o700); err != nil {
		t.Fatal(err)
	}
	query := `-- name: PositionalParameterProbe :one
SELECT $2::bigint AS second_value, $1::bigint AS first_value, $2::bigint AS repeated_second_value;`
	if err := os.WriteFile(filepath.Join(queryDir, "positional_parameters_test.sql"), []byte(query), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := generateSQLitePositionalParameterProbe(root); err != nil {
		t.Fatalf("generate SQLite positional probe: %v", err)
	}

	outputPath := filepath.Join(root, "internal", "store", "sqlite", "positional_parameters_probe_test.go")
	generated, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("read generated test query: %v", err)
	}
	for _, want := range []string{"package sqlite_test", "SELECT CAST(?2 AS INTEGER) AS second_value, CAST(?1 AS INTEGER) AS first_value, CAST(?2 AS INTEGER) AS repeated_second_value", "func positionalParameterProbe("} {
		if !strings.Contains(string(generated), want) {
			t.Errorf("generated test query %s does not contain %q", outputPath, want)
		}
	}
}

func TestRewriteQueryCastsExpressionContainingStringLiteral(t *testing.T) {
	got, err := rewriteQuery("CastFunctionExpression", `SELECT coalesce(lower('files_id_seq'), '')::bigint`)
	if err != nil {
		t.Fatalf("rewrite query: %v", err)
	}
	want := `SELECT CAST(coalesce(lower('files_id_seq'), '') AS INTEGER)`
	if got != want {
		t.Fatalf("rewritten query = %q, want %q", got, want)
	}
}

func TestRewriteQueryRejectsUnknownPostgresConstructWithQueryName(t *testing.T) {
	_, err := rewriteQuery("NeedsLateral", `SELECT users.id FROM users u LEFT JOIN LATERAL (SELECT 1) x ON true`)
	if err == nil {
		t.Fatal("rewrite accepted an unsupported PostgreSQL construct")
	}
	for _, want := range []string{"NeedsLateral", "LATERAL"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("rewrite error %q does not name %q", err, want)
		}
	}
}

func TestRewriteQueryMarksSQLiteParserUnsupportedMaterializedCTE(t *testing.T) {
	_, err := rewriteQuery("MaterializedWindow", `WITH event_window AS MATERIALIZED (SELECT 1 AS value) SELECT event_window.value FROM event_window`)
	var unsupported unsupportedConstructError
	if err == nil || !errors.As(err, &unsupported) || unsupported.query != "MaterializedWindow" || unsupported.construct != "MATERIALIZED CTE" {
		t.Fatalf("rewrite error = %#v, want named MATERIALIZED CTE pending", err)
	}
}

func TestRewriteQueryUsesSQLiteEquivalentDistinctAndUpdateAliasSyntax(t *testing.T) {
	got, err := rewriteQuery("TouchAuthKey", `UPDATE auth_keys AS key SET ip = $1 WHERE key.ip IS DISTINCT FROM $2`)
	if err != nil {
		t.Fatalf("rewrite query: %v", err)
	}
	want := `UPDATE auth_keys SET ip = sqlc.arg(positional_1) WHERE auth_keys.ip IS NOT sqlc.arg(positional_2)`
	if got != want {
		t.Fatalf("rewritten query = %q, want %q", got, want)
	}
}

func TestRewriteQueryAddsSQLiteUpdateAndDeleteAliases(t *testing.T) {
	gotUpdate, err := rewriteQuery("UpdateAlias", `UPDATE usernames held_username SET owner_id = $1 WHERE held_username.handle = $2`)
	if err != nil {
		t.Fatalf("rewrite update alias: %v", err)
	}
	if want := `UPDATE usernames SET owner_id = sqlc.arg(positional_1) WHERE usernames.handle = sqlc.arg(positional_2)`; gotUpdate != want {
		t.Fatalf("rewritten update = %q, want %q", gotUpdate, want)
	}
	gotDelete, err := rewriteQuery("DeleteAlias", `DELETE FROM files f WHERE f.id = $1`)
	if err != nil {
		t.Fatalf("rewrite delete alias: %v", err)
	}
	if want := `DELETE FROM files WHERE files.id = sqlc.arg(positional_1)`; gotDelete != want {
		t.Fatalf("rewritten delete = %q, want %q", gotDelete, want)
	}
}

func TestRewriteQueryCastsCaseElseAndFilteredAggregateExpressions(t *testing.T) {
	got, err := rewriteQuery("CastExpressions", `SELECT CASE WHEN x THEN y ELSE (SELECT count(*) FROM rows)::int END, count(*) FILTER (WHERE enabled)::bigint FROM rows`)
	if err != nil {
		t.Fatalf("rewrite casts: %v", err)
	}
	want := `SELECT CASE WHEN x THEN y ELSE CAST((SELECT count(*) FROM rows) AS INTEGER) END, CAST(count(*) FILTER (WHERE enabled) AS INTEGER) FROM rows`
	if got != want {
		t.Fatalf("rewritten query = %q, want %q", got, want)
	}
}

func TestRewriteQueryReplacesEmptyProjectionWithOne(t *testing.T) {
	got, err := rewriteQuery("Exists", `SELECT FROM users WHERE id = $1`)
	if err != nil {
		t.Fatalf("rewrite empty projection: %v", err)
	}
	if want := `SELECT 1 FROM users WHERE id = sqlc.arg(positional_1)`; got != want {
		t.Fatalf("rewritten query = %q, want %q", got, want)
	}
}

func TestRewriteQueryMarksPostgresFunctionsPending(t *testing.T) {
	for _, query := range []struct {
		name, sql, construct string
	}{
		{"SequenceValue", `SELECT pg_sequence_last_value('x')`, "PostgreSQL function pg_sequence_last_value"},
		{"IntervalValue", `SELECT make_interval(secs => 1)`, "PostgreSQL date or interval function"},
		{"CatalogLookup", `SELECT to_regclass('public.users')`, "PostgreSQL function to_regclass"},
		{"StickerSearchKey", `SELECT public.user_sticker_set_search_key(lower(title))`, "PostgreSQL function user_sticker_set_search_key"},
	} {
		_, err := rewriteQuery(query.name, query.sql)
		var unsupported unsupportedConstructError
		if !errors.As(err, &unsupported) || unsupported.query != query.name || unsupported.construct != query.construct {
			t.Errorf("rewrite %s error = %#v, want pending %s", query.name, err, query.construct)
		}
	}
}

func TestRewriteQueryMarksPostgresRegexOperatorsPending(t *testing.T) {
	for _, query := range []string{`SELECT * FROM phone_codes WHERE code ~ '^[0-9]+$'`, `SELECT * FROM phone_codes WHERE code !~ '^[0-9]+$'`} {
		_, err := rewriteQuery("PostgresRegex", query)
		var unsupported unsupportedConstructError
		if !errors.As(err, &unsupported) || unsupported.query != "PostgresRegex" || unsupported.construct != "PostgreSQL regex operator" {
			t.Errorf("rewrite error = %#v, want named PostgreSQL regex pending", err)
		}
	}
}

func TestRewriteQueryUsesSQLiteSubstringAndByteLength(t *testing.T) {
	got, err := rewriteQuery("PhotoChunk", `SELECT substring(bytes FROM CAST($1 AS integer) + 1 FOR CAST($2 AS integer)), octet_length(CAST($3 AS bytea))`)
	if err != nil {
		t.Fatalf("rewrite query: %v", err)
	}
	want := `SELECT substr(bytes, CAST(sqlc.arg(positional_1) AS integer) + 1, CAST(sqlc.arg(positional_2) AS integer)), length(CAST(sqlc.arg(positional_3) AS bytea))`
	if got != want {
		t.Fatalf("rewritten query = %q, want %q", got, want)
	}
}

func TestRewriteQueryDecodesPostgresEscapeStrings(t *testing.T) {
	got, err := rewriteQuery("EscapeString", `SELECT E'\\' AS slash, E'can\'t' AS word`)
	if err != nil {
		t.Fatalf("rewrite query: %v", err)
	}
	want := `SELECT CAST(X'5C' AS TEXT) AS slash, 'can''t' AS word`
	if got != want {
		t.Fatalf("rewritten query = %q, want %q", got, want)
	}
}

func TestRewriteQueryMarksUpdateFromAndCTEInsertPending(t *testing.T) {
	for _, query := range []struct{ name, sql, construct string }{
		{"UpdateFrom", `UPDATE targets SET value = source.value FROM source WHERE source.id = targets.id`, "PostgreSQL UPDATE FROM"},
		{"InsertFromCTE", `WITH latest AS (SELECT id FROM source) INSERT INTO targets(id) SELECT id FROM latest`, "CTE INSERT"},
	} {
		_, err := rewriteQuery(query.name, query.sql)
		var unsupported unsupportedConstructError
		if !errors.As(err, &unsupported) || unsupported.query != query.name || unsupported.construct != query.construct {
			t.Errorf("rewrite %s error = %#v, want pending %s", query.name, err, query.construct)
		}
	}
}

func TestValidateOverridesRejectsNamesMissingFromSource(t *testing.T) {
	err := validateOverrideNames(map[string]struct{}{"CurrentQuery": {}}, map[string]struct{}{"StaleQuery": {}})
	if err == nil || !strings.Contains(err.Error(), "StaleQuery") {
		t.Fatalf("override validation error = %v, want stale query name", err)
	}
}

func TestSplitQueriesKeepsEachNamedStatementSeparate(t *testing.T) {
	queries, err := splitQueries("-- file note\n-- name: First :one\nSELECT 1;\n\n-- name: Second :exec\nDELETE FROM users;")
	if err != nil {
		t.Fatalf("split queries: %v", err)
	}
	if len(queries) != 2 || queries[0].name != "First" || queries[1].name != "Second" {
		t.Fatalf("split queries = %#v, want First and Second", queries)
	}
	if !strings.Contains(queries[0].text, "SELECT 1") || !strings.Contains(queries[1].text, "DELETE FROM users") {
		t.Fatalf("query blocks lost SQL: %#v", queries)
	}
	if strings.Contains(queries[1].text, "SELECT 1") || strings.Contains(queries[0].text, "Second :exec") {
		t.Fatalf("query blocks overlap: %#v", queries)
	}
}

func TestSQLiteQueryFilesOmitSourceDocumentationComments(t *testing.T) {
	query := namedQuery{name: "Count", text: "-- Count rows with the source-only explanation.\n-- name: Count :one\nSELECT count(*) FROM users WHERE name = '-- keep literal';\n-- another source-only note\n"}
	got := stripSQLiteQueryDocumentation(query.text)
	if strings.Contains(got, "source-only") || strings.Contains(got, "another source-only") {
		t.Fatalf("generated SQLite query retained source documentation:\n%s", got)
	}
	for _, want := range []string{"-- name: Count :one", "SELECT count(*)", "'-- keep literal'"} {
		if !strings.Contains(got, want) {
			t.Errorf("generated SQLite query does not contain %q:\n%s", want, got)
		}
	}
}

func TestPrepareQueriesRejectsUnlistedNewPendingQuery(t *testing.T) {
	source := map[string]namedQuery{
		"Supported":  {name: "Supported", text: "-- name: Supported :many\nSELECT 1"},
		"NeedsArray": {name: "NeedsArray", text: "-- name: NeedsArray :many\nSELECT * FROM users u JOIN LATERAL (SELECT 1) x ON true"},
	}
	_, err := prepareQueries(source, nil, map[string]struct{}{}, true)
	if err == nil || !strings.Contains(err.Error(), "NeedsArray") || !strings.Contains(err.Error(), "PENDING") {
		t.Fatalf("prepare error = %v, want rejection naming new pending query", err)
	}
}

func TestPrepareQueriesKeepsNextvalQueriesPending(t *testing.T) {
	source := map[string]namedQuery{
		"NextFanoutID": {name: "NextFanoutID", text: "-- name: NextFanoutID :one\nSELECT nextval('message_fanout_seq')::bigint"},
	}
	prepared, err := prepareQueries(source, nil, map[string]struct{}{"NextFanoutID": {}}, true)
	if err != nil {
		t.Fatalf("prepare nextval query: %v", err)
	}
	if len(prepared.queries) != 0 || prepared.pending["NextFanoutID"] != "SQL function nextval" {
		t.Fatalf("prepared nextval query = %#v, want a pending query with typed not-ported behavior", prepared)
	}
}

func TestLoadPositionalNamesUsesPostgresQuerierArgumentFields(t *testing.T) {
	dbDir := t.TempDir()
	generated := `package db
import "context"
type MessageByOwnerLocalParams struct {
    OwnerID int64
    LocalID int64
}
type Queries struct{}
func (q *Queries) MessageByOwnerLocal(ctx context.Context, arg MessageByOwnerLocalParams) error { return nil }
func (q *Queries) DeleteAuthKey(ctx context.Context, id int64) error { return nil }
`
	if err := os.WriteFile(filepath.Join(dbDir, "queries.sql.go"), []byte(generated), 0o600); err != nil {
		t.Fatalf("write generated query fixture: %v", err)
	}
	got, err := loadPositionalNames(dbDir)
	if err != nil {
		t.Fatalf("load PostgreSQL positional names: %v", err)
	}
	want := map[string]map[int]string{
		"MessageByOwnerLocal": {1: "owner_id", 2: "local_id"},
		"DeleteAuthKey":       {1: "id"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("positional names = %#v, want %#v", got, want)
	}
}

func TestSQLiteOnlyRetentionClocksFollowPostgresQueryArguments(t *testing.T) {
	dbDir := t.TempDir()
	generated := `package db
import "context"
type InsertSavedGIFParams struct { OwnerID int64; ID int64; AccessHash int64 }
type InsertMessageDeleteNoChangeReceiptParams struct { OwnerID int64; AuthKeyID []byte; SessionID int64; MsgID int64; Method string; IDSpace string; Revoke bool; TargetIds []int32; Pts int32; PtsCount int32; ReceiptKey []byte; RetainUntil int64 }
type SweepNeverBoundAuthKeyBatchParams struct { IdleWindowMicros int64; MaxAgeMicros int64; PendingLifetimeMicros int64; Batch int32 }
type ConfirmErasureFlushPositionParams struct { Epoch int64; StreamID []byte; Seq int64; Generation int64; Checksum []byte; ArrivalSeq int64; ProofKind string; OperationKey []byte }
type Queries struct{}
func (q *Queries) InsertSavedGIF(ctx context.Context, arg InsertSavedGIFParams) error { return nil }
func (q *Queries) InsertMessageDeleteNoChangeReceipt(ctx context.Context, arg InsertMessageDeleteNoChangeReceiptParams) error { return nil }
func (q *Queries) SweepExpiredAuthorizationBatch(ctx context.Context, batch int32) error { return nil }
func (q *Queries) SweepNeverBoundAuthKeyBatch(ctx context.Context, arg SweepNeverBoundAuthKeyBatchParams) error { return nil }
func (q *Queries) ConfirmErasureFlushPosition(ctx context.Context, arg ConfirmErasureFlushPositionParams) error { return nil }
`
	if err := os.WriteFile(filepath.Join(dbDir, "queries.sql.go"), []byte(generated), 0o600); err != nil {
		t.Fatalf("write generated query fixture: %v", err)
	}
	positions, err := loadPositionalNames(dbDir)
	if err != nil {
		t.Fatalf("load PostgreSQL positional names: %v", err)
	}
	want := map[string]map[int]string{
		"InsertSavedGIF":                     {1: "owner_id", 2: "id", 3: "access_hash", 4: "test_statement_at_unix_micros", 5: "test_transaction_at_unix_micros"},
		"InsertMessageDeleteNoChangeReceipt": {1: "owner_id", 2: "auth_key_id", 3: "session_id", 4: "msg_id", 5: "method", 6: "id_space", 7: "revoke", 8: "target_ids", 9: "pts", 10: "pts_count", 11: "receipt_key", 12: "retain_until", 13: "test_statement_at_unix_micros"},
		"SweepExpiredAuthorizationBatch":     {1: "batch", 2: "test_transaction_at_unix_micros"},
		"SweepNeverBoundAuthKeyBatch":        {1: "idle_window_micros", 2: "max_age_micros", 3: "pending_lifetime_micros", 4: "batch", 5: "test_clock_unix_micros"},
		"ConfirmErasureFlushPosition":        {1: "epoch", 2: "stream_id", 3: "seq", 4: "generation", 5: "checksum", 6: "arrival_seq", 7: "proof_kind", 8: "operation_key", 9: "test_transaction_at_unix_micros"},
	}
	if !reflect.DeepEqual(positions, want) {
		t.Fatalf("positional names = %#v, want %#v", positions, want)
	}
}

func TestAdaptPostgresQueryAddsSQLiteOnlyClockFieldAndBinding(t *testing.T) {
	generated := []byte(`package db
import "context"
const insertSavedGIF = "-- name: InsertSavedGIF :execrows\nINSERT INTO saved_gifs (owner_id) VALUES ($1)"
const sweepExpiredAuthorizationBatch = "-- name: SweepExpiredAuthorizationBatch :many\nSELECT $1::integer"
type InsertSavedGIFParams struct { OwnerID int64 }
type Queries struct { db DBTX }
func (q *Queries) InsertSavedGIF(ctx context.Context, arg InsertSavedGIFParams) (int64, error) {
    result, err := q.db.Exec(ctx, insertSavedGIF, arg.OwnerID)
    if err != nil { return 0, err }
    return result.RowsAffected(), nil
}
func (q *Queries) SweepExpiredAuthorizationBatch(ctx context.Context, batch int32) ([]int64, error) {
    rows, err := q.db.Query(ctx, sweepExpiredAuthorizationBatch, batch)
    if err != nil { return nil, err }
    defer rows.Close()
    return nil, nil
}
`)
	queries := map[string]namedQuery{
		"InsertSavedGIF":                 {name: "InsertSavedGIF", text: "-- name: InsertSavedGIF :execrows\nSELECT sqlc.narg(test_statement_at_unix_micros), sqlc.arg(owner_id), sqlc.narg(test_transaction_at_unix_micros)"},
		"SweepExpiredAuthorizationBatch": {name: "SweepExpiredAuthorizationBatch", text: "-- name: SweepExpiredAuthorizationBatch :many\nSELECT sqlc.narg(test_transaction_at_unix_micros), sqlc.arg(batch)"},
	}
	positions := map[string]map[int]string{
		"InsertSavedGIF":                 {1: "owner_id", 2: "test_statement_at_unix_micros", 3: "test_transaction_at_unix_micros"},
		"SweepExpiredAuthorizationBatch": {1: "batch", 2: "test_transaction_at_unix_micros"},
	}
	got, _, _, err := adaptPostgresQueryFile("saved_gifs.sql.go", generated, queries, nil, positions)
	if err != nil {
		t.Fatalf("adapt PostgreSQL query for SQLite: %v", err)
	}
	for _, want := range []string{
		"TestStatementAtUnixMicros",
		"arg.TestTransactionAtUnixMicros = sqliteTransactionClock(q.db, arg.TestTransactionAtUnixMicros)",
		"arg.OwnerID, arg.TestStatementAtUnixMicros, arg.TestTransactionAtUnixMicros",
		"testTransactionAtUnixMicros = sqliteTransactionClock(q.db, testTransactionAtUnixMicros)",
		"testTransactionAtUnixMicros *int64",
		"batch, testTransactionAtUnixMicros",
		"SELECT ?2, ?1",
	} {
		if !strings.Contains(string(got), want) {
			t.Errorf("adapted SQLite query does not contain %q:\n%s", want, got)
		}
	}
}

func TestSQLiteAdapterDefaultsStandaloneTestClockArgumentsToNil(t *testing.T) {
	interfaces := `package store
import "context"
type Querier interface {
    SweepExpiredAuthorizationBatch(ctx context.Context, batch int32) ([]int64, error)
}`
	sqliteMethods := map[string]sqliteQueryMethod{
		"SweepExpiredAuthorizationBatch": {params: []string{"int32", "*int64"}, results: []string{"[]int64"}},
	}
	got, err := renderAdapter([]byte(interfaces), nil, sqliteMethods)
	if err != nil {
		t.Fatalf("render SQLite adapter: %v", err)
	}
	if !strings.Contains(got, "q.queries.SweepExpiredAuthorizationBatch(ctx, sqliteArg0, nil)") {
		t.Fatalf("generated adapter does not supply a nil SQLite test clock:\n%s", got)
	}
}

func TestWritePendingIsSortedAndNamesTheConstruct(t *testing.T) {
	path := filepath.Join(t.TempDir(), "PENDING")
	if err := writePending(path, map[string]string{"Second": "LATERAL", "First": "ANY(array)"}); err != nil {
		t.Fatalf("write PENDING: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read PENDING: %v", err)
	}
	want := "# Queries intentionally unavailable in SQLite mode. This list may only shrink.\nFirst\tANY(array)\nSecond\tLATERAL\n"
	if string(got) != want {
		t.Fatalf("PENDING = %q, want %q", got, want)
	}
}

func TestRenderAdapterReturnsTypedNotPortedErrors(t *testing.T) {
	interfaces := `package store
import (
    "context"
    "net/netip"
    "github.com/teagramhq/teagram-server/internal/store/db"
    "github.com/jackc/pgx/v5/pgtype"
)
type Querier interface {
    Present(ctx context.Context, arg db.PresentParams) (db.PresentRow, error)
    Missing(ctx context.Context, ownerID int64) (int64, error)
    ExternalTypes(ctx context.Context, ipKey netip.Prefix) (pgtype.Timestamptz, error)
}`
	sqliteMethods := map[string]sqliteQueryMethod{
		"Present":       {params: []string{"dbsqlite.PresentParams"}, results: []string{"dbsqlite.PresentRow"}},
		"Missing":       {params: []string{"int64"}, results: []string{"int64"}},
		"ExternalTypes": {params: []string{"netip.Prefix"}, results: []string{"pgtype.Timestamptz"}},
	}
	got, err := renderAdapter([]byte(interfaces), map[string]string{"Missing": "LATERAL"}, sqliteMethods)
	if err != nil {
		t.Fatalf("render adapter: %v", err)
	}
	for _, want := range []string{
		`"context"`,
		`"net/netip"`,
		`"github.com/jackc/pgx/v5/pgtype"`,
		"q.queries.Present(ctx, sqliteArg0)",
		"sqliteConvert[dbsqlite.PresentParams](arg)",
		"sqliteConvert[db.PresentRow](sqliteResult)",
		"&QueryNotPortedError{Query: \"Missing\"}",
		"func (err *QueryNotPortedError) Unwrap() error",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("adapter source does not contain %q", want)
		}
	}
}

func TestPrepareQueriesReportsGenerationSplit(t *testing.T) {
	source := map[string]namedQuery{
		"Unchanged":  {name: "Unchanged", text: "-- name: Unchanged :one\nSELECT 1;"},
		"Rewritten":  {name: "Rewritten", text: "-- name: Rewritten :one\nSELECT now();"},
		"Overridden": {name: "Overridden", text: "-- name: Overridden :one\nSELECT 2;"},
	}
	overrides := map[string]namedQuery{
		"Overridden": {name: "Overridden", text: "-- name: Overridden :one\nSELECT 3;"},
	}
	got, err := prepareQueries(source, overrides, nil, false)
	if err != nil {
		t.Fatalf("prepare queries: %v", err)
	}
	if got.unchanged != 1 || got.rewritten != 1 || got.overridden != 1 || len(got.pending) != 0 {
		t.Fatalf("generation split = unchanged:%d rewritten:%d overridden:%d pending:%d, want 1/1/1/0", got.unchanged, got.rewritten, got.overridden, len(got.pending))
	}
}
