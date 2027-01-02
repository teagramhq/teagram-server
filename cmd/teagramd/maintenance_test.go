package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/blob"
	"github.com/teagramhq/teagram-server/internal/erasure"
	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/store"
)

func TestRunCommandMaintenanceAssignOperator(t *testing.T) {
	dsn := pgtest.DSN(t)
	t.Setenv("TG_POSTGRES_DSN", dsn)
	t.Setenv("TG_AUTHKEY_ENC_KEY", strings.Repeat("2a", 32))
	t.Setenv("TG_AUTHKEY_ENC_KEY_FILE", "")
	t.Setenv("TG_REGISTRATION", "closed")
	rsaKeyPath := filepath.Join(t.TempDir(), "must-not-be-created.pem")
	blobDir := filepath.Join(t.TempDir(), "must-not-be-created")
	t.Setenv("TG_RSA_KEY_PATH", rsaKeyPath)
	t.Setenv("TG_BLOB_DIR", blobDir)

	seedMaintenanceOperator(t, dsn)

	var stdout, stderr bytes.Buffer
	if err := runCommand([]string{"maintenance", "assign-operator"}, slog.New(slog.DiscardHandler), &stdout, &stderr); err != nil {
		t.Fatalf("maintenance command: %v", err)
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout = %q, want empty", stdout.String())
	}
	if stderr.String() != "Operator server administrator assigned\n" {
		t.Fatalf("stderr = %q, want confirmation", stderr.String())
	}
	if _, err := os.Stat(rsaKeyPath); !os.IsNotExist(err) {
		t.Fatalf("maintenance command created RSA key, stat error = %v", err)
	}
	if _, err := os.Stat(blobDir); !os.IsNotExist(err) {
		t.Fatalf("maintenance command created blob directory, stat error = %v", err)
	}
}

func TestRunCommandMaintenanceReseedErasureJournal(t *testing.T) {
	dsn := pgtest.DSN(t)
	t.Setenv("TG_POSTGRES_DSN", dsn)
	t.Setenv("TG_AUTHKEY_ENC_KEY", strings.Repeat("2a", 32))
	t.Setenv("TG_AUTHKEY_ENC_KEY_FILE", "")
	journalDir := filepath.Join(t.TempDir(), "journal")
	t.Setenv("TG_ERASURE_JOURNAL_DIR", journalDir)

	st, err := store.Open(t.Context(), dsn, pgtest.EncKey(), store.WithoutBlobStore())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	// The first account becomes the administrator, which cannot be erased.
	var last store.User
	for _, phone := range []string{"+15551820101", "+15551820102"} {
		if last, err = st.CreateUser(t.Context(), phone); err != nil {
			t.Fatalf("create user: %v", err)
		}
	}
	if err := st.EraseAccountRecorded(t.Context(), last.ID, time.Now()); err != nil {
		t.Fatalf("erase: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	for _, want := range []string{"Erasure journal reseeded: 1 records added\n", "Erasure journal reseeded: 0 records added\n"} {
		var stdout, stderr bytes.Buffer
		if err := runCommand([]string{"maintenance", "reseed-erasure-journal"}, slog.New(slog.DiscardHandler), &stdout, &stderr); err != nil {
			t.Fatalf("maintenance command: %v", err)
		}
		if want = "Warning: " + erasure.ReseedWarning + "\n" + want; stderr.String() != want {
			t.Fatalf("stderr = %q, want %q", stderr.String(), want)
		}
	}
	journal, err := erasure.OpenJournal(journalDir)
	if err != nil {
		t.Fatal(err)
	}
	records, exists, err := journal.Load()
	if err != nil || !exists || len(records) != 1 {
		t.Fatalf("journal = %+v, exists=%v, err=%v", records, exists, err)
	}
}

func TestRunCommandMaintenanceReseedRefusesBeforeOpeningTheDatabase(t *testing.T) {
	dsn := pgtest.DSN(t)
	journalDir := filepath.Join(t.TempDir(), "journal")
	st, err := store.Open(t.Context(), dsn, pgtest.EncKey(), store.WithoutBlobStore())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	}()
	journal, err := erasure.OpenJournal(journalDir)
	if err != nil {
		t.Fatal(err)
	}
	held, err := journal.Lock()
	if err != nil {
		t.Fatal(err)
	}
	running := erasure.NewService(st, held, slog.New(slog.DiscardHandler))
	if err := running.Recover(t.Context()); err != nil {
		t.Fatalf("recover: %v", err)
	}
	defer func() {
		if err := held.Release(); err != nil {
			t.Errorf("release journal: %v", err)
		}
	}()

	// Nothing listens here, so a reseed that reaches for the database first
	// fails on the connection instead of the lock.
	t.Setenv("TG_POSTGRES_DSN", "postgres://nobody@127.0.0.1:1/none?connect_timeout=2")
	t.Setenv("TG_AUTHKEY_ENC_KEY", strings.Repeat("2a", 32))
	t.Setenv("TG_AUTHKEY_ENC_KEY_FILE", "")
	t.Setenv("TG_ERASURE_JOURNAL_DIR", journalDir)
	var stdout, stderr bytes.Buffer
	err = runCommand([]string{"maintenance", "reseed-erasure-journal"}, slog.New(slog.DiscardHandler), &stdout, &stderr)
	if !errors.Is(err, erasure.ErrJournalInUse) {
		t.Fatalf("reseed beside a running server = %v, want ErrJournalInUse", err)
	}
}

func TestRunCommandMaintenanceAssignOperatorRequiresExactInvocation(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	for _, args := range [][]string{
		{"maintenance"},
		{"maintenance", "assign-operator", "1"},
		{"maintenance", "other"},
	} {
		if err := runCommand(args, slog.New(slog.DiscardHandler), &stdout, &stderr); err == nil {
			t.Fatalf("runCommand(%v) succeeded, want usage error", args)
		}
		stdout.Reset()
		stderr.Reset()
	}
}

func TestRunCommandMaintenanceSummaryInitializerRequiresPositiveChannelID(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"maintenance", "initialize-channel-post-summaries"},
		{"maintenance", "initialize-channel-post-summaries", "--channel-id", "0"},
		{"maintenance", "initialize-channel-post-summaries", "--channel-id", "-1"},
		{"maintenance", "initialize-channel-post-summaries", "--channel-id", "not-an-id"},
		{"maintenance", "initialize-channel-post-summaries", "--channel-id", "1", "extra"},
	} {
		if err := runCommand(args, slog.New(slog.DiscardHandler), &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
			t.Fatalf("runCommand(%v) succeeded, want usage error", args)
		}
	}
}

func TestRunCommandMaintenanceExpiringSummaryInitializerRejectsBadBatchSize(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"maintenance", "initialize-channel-post-expiring-summaries", "--batch-size", "0"},
		{"maintenance", "initialize-channel-post-expiring-summaries", "--batch-size", "1001"},
		{"maintenance", "initialize-channel-post-expiring-summaries", "--batch-size", "x"},
		{"maintenance", "initialize-channel-post-expiring-summaries", "extra"},
	} {
		if err := runCommand(args, slog.New(slog.DiscardHandler), &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
			t.Fatalf("runCommand(%v) succeeded, want usage error", args)
		}
	}
}

func seedMaintenanceOperator(t *testing.T, dsn string) {
	t.Helper()
	ctx := context.Background()
	blobs, err := blob.NewLocal(t.TempDir())
	if err != nil {
		t.Fatalf("create fixture blob store: %v", err)
	}
	s, err := store.Open(ctx, dsn, pgtest.EncKey(), store.WithBlobStore(blobs))
	if err != nil {
		t.Fatalf("open fixture store: %v", err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Errorf("close fixture store: %v", err)
		}
	}()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect fixture database: %v", err)
	}
	defer func() {
		if err := conn.Close(ctx); err != nil {
			t.Errorf("close fixture database: %v", err)
		}
	}()

	operator, err := s.CreateUsernameUser(ctx, "operator", "Operator", "")
	if err != nil {
		t.Fatalf("create operator fixture: %v", err)
	}
	if _, err := conn.Exec(ctx, `
		INSERT INTO usernames (handle, owner_type, owner_id)
		VALUES ('operator', 'user', $1)
	`, operator.ID); err != nil {
		t.Fatalf("claim operator fixture: %v", err)
	}
	if _, err := conn.Exec(ctx,
		`UPDATE users SET username = 'operator' WHERE id = $1`, operator.ID); err != nil {
		t.Fatalf("set operator fixture username: %v", err)
	}
	if err := s.UpsertPassword(ctx, store.UserPassword{
		UserID:   operator.ID,
		Salt1:    []byte("salt1"),
		Salt2:    []byte("salt2"),
		Verifier: []byte("readable verifier"),
	}); err != nil {
		t.Fatalf("set operator fixture verifier: %v", err)
	}
	if _, err := conn.Exec(ctx, `
		UPDATE server_administration
		SET election_closed = TRUE, administrator_user_id = NULL
		WHERE singleton_id = 1
	`); err != nil {
		t.Fatalf("close unassigned election fixture: %v", err)
	}
}

func TestErasureFailureEndsServing(t *testing.T) {
	t.Parallel()
	failed, failures := make(chan error, 1), make(chan error, 1)
	go forwardErasureFailure(t.Context(), failed, func() {}, failures)
	want := errors.New("database no longer matches the journal")
	failed <- want

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	// Serving returns cleanly once told to stop; the error that reaches main,
	// and makes it exit non-zero, is the tripwire's.
	err := serveUntilBotAPIError(ctx, failures, func(serveCtx context.Context) error {
		<-serveCtx.Done()
		return nil
	})
	if !errors.Is(err, want) || ctx.Err() != nil {
		t.Fatalf("serve = %v (context %v), want the tripwire error", err, ctx.Err())
	}
}

func TestErasureFailureStopsAdmittingWhileTheDrainIsBlocked(t *testing.T) {
	t.Parallel()
	var lc net.ListenConfig
	servers := make([]*http.Server, 2)
	addresses := make([]string, len(servers))
	for i := range servers {
		ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		servers[i] = &http.Server{Handler: http.NotFoundHandler(), ReadHeaderTimeout: time.Second}
		addresses[i] = ln.Addr().String()
		serveBotAPIServer(servers[i], ln, "test", slog.New(slog.DiscardHandler), nil)
	}
	armed, arm := context.WithCancel(t.Context())
	defer arm()
	halt := haltAdmission(slog.New(slog.DiscardHandler), arm, servers)

	failed, failures := make(chan error, 1), make(chan error, 1)
	go forwardErasureFailure(t.Context(), failed, halt, failures)
	drain, served := make(chan struct{}), make(chan error, 1)
	go func() {
		served <- serveUntilBotAPIError(t.Context(), failures, func(ctx context.Context) error {
			<-ctx.Done()
			<-drain
			return nil
		})
	}()
	want := errors.New("database no longer matches the journal")
	failed <- want

	select {
	case <-armed.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the shutdown deadline was not armed")
	}
	dialer := net.Dialer{Timeout: time.Second}
	for _, address := range addresses {
		deadline := time.Now().Add(10 * time.Second)
		for {
			conn, err := dialer.DialContext(t.Context(), "tcp", address)
			if err != nil {
				break
			}
			if err := conn.Close(); err != nil {
				t.Fatal(err)
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s still accepts clients during the drain", address)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	select {
	case err := <-served:
		t.Fatalf("serving returned before the drain finished: %v", err)
	default:
	}
	close(drain)
	if err := <-served; !errors.Is(err, want) {
		t.Fatalf("serve = %v, want the tripwire error", err)
	}
}
