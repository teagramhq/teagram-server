package e2e_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/gotd/td/session"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/jackc/pgx/v5"

	"github.com/teagramhq/teagram-server/internal/erasure"
	"github.com/teagramhq/teagram-server/internal/pgtest"
	"github.com/teagramhq/teagram-server/internal/rsakey"
	"github.com/teagramhq/teagram-server/internal/store"
)

// TestErasedAccountStaysErasedAfterDatabaseRestore erases an account, then
// restarts the real daemon on a database from before the erasure with the same
// journal: the first client it serves already finds the account erased.
func TestErasedAccountStaysErasedAfterDatabaseRestore(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	dsn := pgtest.DSN(t)
	deployment := newErasureDeployment(t)
	const password = "Erasure-Restore-Password-51820"

	openFixture := func() *store.Store {
		st, err := store.Open(ctx, dsn, deployment.authKey, store.WithoutBlobStore())
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		return st
	}
	closeFixture := func(st *store.Store) {
		if err := st.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}
	}
	// The drill's provisioning helper needs only the store and context. The
	// first account is the administrator, which cannot be erased.
	st := openFixture()
	provision := &restoreDrillDaemon{ctx: ctx, store: st}
	provision.createUser(t, "erasureoperator", password)
	alice := provision.createUser(t, "erasurealice", password)
	bob := provision.createUser(t, "erasurebob", password)
	closeFixture(st)

	aliceSession, bobSession := &session.StorageMemory{}, &session.StorageMemory{}
	var bobPeer *tg.InputUser
	daemon := deployment.start(t, ctx, dsn)
	daemon.run(t, ctx, bobSession, func(ctx context.Context, api *tg.Client) error {
		return signInUsernameAccount(ctx, api, bob.Username, password)
	})
	daemon.run(t, ctx, aliceSession, func(ctx context.Context, api *tg.Client) error {
		if err := signInUsernameAccount(ctx, api, alice.Username, password); err != nil {
			return err
		}
		resolved, err := api.ContactsResolveUsername(ctx, &tg.ContactsResolveUsernameRequest{Username: bob.Username})
		if err != nil {
			return err
		}
		for _, u := range resolved.Users {
			if user, ok := u.(*tg.User); ok && user.ID == bob.ID {
				bobPeer = &tg.InputUser{UserID: user.ID, AccessHash: user.AccessHash}
				return nil
			}
		}
		return errors.New("resolveUsername did not return the account")
	})
	daemon.stop(t)

	beforeErase := cloneStoppedDatabase(t, ctx, dsn)

	st = openFixture()
	journal, err := erasure.OpenJournal(deployment.journalDir)
	if err != nil {
		t.Fatalf("open journal: %v", err)
	}
	writer, err := journal.Lock()
	if err != nil {
		t.Fatalf("lock journal: %v", err)
	}
	eraser := erasure.NewService(st, writer, slog.New(slog.DiscardHandler))
	if err := eraser.Recover(ctx); err != nil {
		t.Fatalf("recover: %v", err)
	}
	stopEraser, err := eraser.Start()
	if err != nil {
		t.Fatalf("start eraser: %v", err)
	}
	if err := eraser.EraseAccount(ctx, bob.ID, time.Now()); err != nil {
		t.Fatalf("erase: %v", err)
	}
	stopEraser()
	if err := writer.Release(); err != nil {
		t.Fatalf("release journal: %v", err)
	}
	closeFixture(st)

	if count := countRestoredErasures(t, ctx, beforeErase, bob.ID); count != 0 {
		t.Fatalf("the clone already holds the erasure: %d", count)
	}
	restored := deployment.start(t, ctx, beforeErase)
	// The daemon listens and no client has spoken to it yet.
	if count := countRestoredErasures(t, ctx, beforeErase, bob.ID); count != 1 {
		t.Fatalf("erasures applied before the listener opened = %d, want 1", count)
	}

	restored.run(t, ctx, aliceSession, func(ctx context.Context, api *tg.Client) error {
		users, err := api.UsersGetUsers(ctx, []tg.InputUserClass{bobPeer})
		if err != nil {
			return err
		}
		if len(users) != 1 {
			return errors.New("getUsers returned no user for the erased account")
		}
		user, ok := users[0].(*tg.User)
		if !ok || !user.Deleted || user.Username != "" || user.FirstName != "" {
			t.Errorf("erased account after the restore = %+v", users[0])
		}
		return nil
	})
	restored.run(t, ctx, bobSession, func(ctx context.Context, api *tg.Client) error {
		_, err := api.UpdatesGetState(ctx)
		if !tgerr.Is(err, "AUTH_KEY_UNREGISTERED") {
			t.Errorf("erased account's old key = %v, want AUTH_KEY_UNREGISTERED", err)
		}
		return nil
	})
	restored.stop(t)
}

// erasureDeployment is what stays the same when the database is replaced.
type erasureDeployment struct {
	binary      string
	journalDir  string
	rsaKeyPath  string
	key         *rsa.PrivateKey
	authKey     []byte
	authKeyFile string
	blobDir     string
}

func newErasureDeployment(t *testing.T) erasureDeployment {
	t.Helper()
	root := t.TempDir()
	d := erasureDeployment{
		binary:      buildSmokeTeagramd(t),
		journalDir:  filepath.Join(root, "journal"),
		rsaKeyPath:  filepath.Join(root, "server-key.pem"),
		authKey:     make([]byte, 32),
		authKeyFile: filepath.Join(root, "authkey.hex"),
		blobDir:     filepath.Join(root, "blobs"),
	}
	var err error
	if d.key, err = rsakey.Bootstrap(d.rsaKeyPath); err != nil {
		t.Fatalf("bootstrap identity: %v", err)
	}
	if _, err := rand.Read(d.authKey); err != nil {
		t.Fatalf("auth key: %v", err)
	}
	if err := os.WriteFile(d.authKeyFile, []byte(hex.EncodeToString(d.authKey)), 0o600); err != nil {
		t.Fatalf("write auth key: %v", err)
	}
	if err := os.Mkdir(d.blobDir, 0o700); err != nil {
		t.Fatalf("create blob directory: %v", err)
	}
	return d
}

type erasureDaemon struct {
	command *osexec.Cmd
	done    chan struct{}
	// waitErr is how the process ended, readable once done is closed.
	waitErr error
	stopped bool
	output  *bytes.Buffer
	port    int
	key     *rsa.PrivateKey
}

// start runs teagramd on dsn and returns once its MTProto port accepts.
func (d erasureDeployment) start(t *testing.T, ctx context.Context, dsn string) *erasureDaemon {
	t.Helper()
	port := reserveRestoreDrillPort(t)
	address := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	command := osexec.CommandContext(ctx, d.binary, "serve") // #nosec G204 -- fixed local server binary and arguments.
	command.Env = []string{
		"TG_POSTGRES_DSN=" + dsn,
		"TG_AUTHKEY_ENC_KEY_FILE=" + d.authKeyFile,
		"TG_RSA_KEY_PATH=" + d.rsaKeyPath,
		"TG_BLOB_DIR=" + d.blobDir,
		"TG_ERASURE_JOURNAL_DIR=" + d.journalDir,
		"TG_DC_ID=2",
		"TG_LISTEN_ADDR=" + address,
		"TG_ADVERTISE_ADDR=" + address,
		"TG_REGISTRATION=closed",
		"TG_PUBLIC_LINK_PREFIX=https://scratch.test/",
	}
	daemon := &erasureDaemon{command: command, done: make(chan struct{}), output: &bytes.Buffer{}, port: port, key: d.key}
	command.Stderr = daemon.output
	if err := command.Start(); err != nil {
		t.Fatalf("start teagramd: %v", err)
	}
	go func() {
		defer close(daemon.done)
		daemon.waitErr = command.Wait()
	}()
	t.Cleanup(func() {
		daemon.stop(t)
		if t.Failed() {
			t.Logf("teagramd log:\n%s", daemon.output.String())
		}
	})
	waitRestoreDrillReady(t, ctx, daemon.done, port)
	return daemon
}

// stop ends the daemon once and fails the test unless it exited cleanly or on
// the signal sent here.
func (d *erasureDaemon) stop(t *testing.T) {
	t.Helper()
	if d.stopped {
		return
	}
	d.stopped = true
	defer func() {
		if exit, ok := errors.AsType[*osexec.ExitError](d.waitErr); ok {
			if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() && status.Signal() == syscall.SIGTERM {
				return
			}
		}
		if d.waitErr != nil {
			t.Errorf("teagramd exit: %v", d.waitErr)
		}
	}()
	select {
	case <-d.done:
		return
	default:
	}
	if err := d.command.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		t.Errorf("stop teagramd: %v", err)
	}
	select {
	case <-d.done:
	case <-time.After(20 * time.Second):
		t.Error("teagramd did not stop")
		if err := d.command.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Errorf("kill teagramd: %v", err)
		}
		<-d.done
	}
}

func (d *erasureDaemon) run(t *testing.T, ctx context.Context, sess *session.StorageMemory, fn func(context.Context, *tg.Client) error) {
	t.Helper()
	client := newUsernameClient(d.port, d.key, 2, sess)
	if err := client.Run(ctx, func(ctx context.Context) error { return fn(ctx, client.API()) }); err != nil {
		t.Fatalf("client: %v", err)
	}
}

func signInUsernameAccount(ctx context.Context, api *tg.Client, username, password string) error {
	hash, err := sendCodeUsername(ctx, api, username)
	if err != nil {
		return err
	}
	if _, err := signInUsername(ctx, api, username, hash, ""); !isSessionPasswordNeeded(err) {
		return errors.Join(errors.New("sign-in did not ask for the password"), err)
	}
	return checkPasswordUsername(ctx, api, password)
}

// cloneStoppedDatabase copies a database nothing is connected to, as a dump
// taken at this moment would.
func cloneStoppedDatabase(t *testing.T, ctx context.Context, dsn string) string {
	t.Helper()
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse DSN: %v", err)
	}
	conn, err := pgx.Connect(ctx, pgtest.AdminDSN())
	if err != nil {
		t.Fatalf("connect admin: %v", err)
	}
	defer func() {
		if err := conn.Close(context.WithoutCancel(ctx)); err != nil {
			t.Errorf("close admin connection: %v", err)
		}
	}()
	name := "t_erasure_" + pgtest.RandomHex()
	statement := "CREATE DATABASE " + pgx.Identifier{name}.Sanitize() +
		" TEMPLATE " + pgx.Identifier{cfg.Database}.Sanitize()
	// A closed connection's backend can take a moment to leave.
	for attempt := 0; ; attempt++ {
		if _, err = conn.Exec(ctx, statement); err == nil {
			break
		}
		if attempt == 100 {
			t.Fatalf("clone database: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	pgtest.RegisterDatabaseCleanup(t, name)
	return pgtest.DSNFrom(name)
}

// countRestoredErasures counts tombstones with no auth key left bound, read
// straight from the database.
func countRestoredErasures(t *testing.T, ctx context.Context, dsn string, userID int64) int {
	t.Helper()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() {
		if err := conn.Close(context.WithoutCancel(ctx)); err != nil {
			t.Errorf("close connection: %v", err)
		}
	}()
	var count int
	if err := conn.QueryRow(ctx, `
		SELECT count(*) FROM users u
		WHERE u.id = $1 AND u.deleted_at IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM auth_keys k WHERE k.user_id = u.id)`, userID).Scan(&count); err != nil {
		t.Fatalf("read restored account: %v", err)
	}
	return count
}
