// Command teagramd runs the MTProto server.
package main

import (
	"bufio"
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"filippo.io/age"
	"filippo.io/age/armor"
	gotdsrp "github.com/gotd/td/crypto/srp"
	"github.com/gotd/td/exchange"

	"github.com/teagramhq/teagram-server/internal/admin"
	"github.com/teagramhq/teagram-server/internal/api"
	"github.com/teagramhq/teagram-server/internal/blob"
	"github.com/teagramhq/teagram-server/internal/blobmode"
	"github.com/teagramhq/teagram-server/internal/blobscan"
	"github.com/teagramhq/teagram-server/internal/botapi"
	"github.com/teagramhq/teagram-server/internal/config"
	"github.com/teagramhq/teagram-server/internal/discovery"
	"github.com/teagramhq/teagram-server/internal/erasure"
	"github.com/teagramhq/teagram-server/internal/fleet"
	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/peerhash"
	"github.com/teagramhq/teagram-server/internal/photohash"
	"github.com/teagramhq/teagram-server/internal/photothumb"
	"github.com/teagramhq/teagram-server/internal/rsakey"
	tsrp "github.com/teagramhq/teagram-server/internal/srp"
	"github.com/teagramhq/teagram-server/internal/store"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := runCommand(os.Args[1:], log, os.Stdout, os.Stderr); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

// sweepInterval is how often the background sweep deletes expired login codes.
const sweepInterval = 5 * time.Minute

const blobModeDirectory = "/run/teagramd/blob-mode"

// adminShutdownTimeout bounds how long the admin server waits for in-flight
// requests to finish before it gives up.
const adminShutdownTimeout = 5 * time.Second

const botAPIShutdownTimeout = 5 * time.Second

type botUpdateNotifier interface {
	NotifyUpdates(int64)
}

func deliverWithBotAPINotify(ctx context.Context, notifier botUpdateNotifier, deliver func(context.Context, int64), ownerID int64) {
	notifier.NotifyUpdates(ownerID)
	deliver(ctx, ownerID)
}

type publicWebSocketListener struct {
	listener            net.Listener
	handler             mtproto.Handler
	originPatterns      []string
	browserOnly         bool
	discovery           discovery.Document
	trustCFConnectingIP bool
}

func runCommand(args []string, log *slog.Logger, stdout, stderr io.Writer) error {
	switch {
	case len(args) == 0:
		return run(log)
	case args[0] == "serve":
		if len(args) != 1 {
			return errors.New("serve takes no arguments")
		}
		return run(log)
	case args[0] == "invite":
		return runInviteCommand(args[1:], log, stdout, stderr)
	case args[0] == "bot":
		return runBotCommand(args[1:], log, stdout, stderr)
	case args[0] == "maintenance":
		return runMaintenanceCommand(args[1:], log, stdout, stderr)
	case args[0] == "admin":
		return runAdminCommand(args[1:], os.Stdin, log, stderr)
	case args[0] == "client-config":
		if len(args) == 2 && slices.Contains(args[1:], "--help") {
			return writeClientConfigUsage(stdout)
		}
		if len(args) != 1 {
			return errors.New("client-config takes no arguments")
		}
		return runClientConfigCommand(stdout)
	case args[0] == "bootstrap-identity":
		if len(args) == 2 && slices.Contains(args[1:], "--help") {
			return writeBootstrapIdentityUsage(stdout)
		}
		if len(args) != 1 {
			return errors.New("bootstrap-identity takes no arguments")
		}
		return runBootstrapIdentityCommand(stdout)
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}

var adminUsernameRE = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]{1,31}$`)

func runAdminCommand(args []string, stdin io.Reader, _ *slog.Logger, stderr io.Writer) (err error) {
	return runAdminCommandWithEUID(args, stdin, stderr, os.Geteuid())
}

func runAdminCommandWithEUID(args []string, stdin io.Reader, stderr io.Writer, euid int) (err error) {
	if len(args) > 0 && args[0] == "create-user" {
		if euid != 0 {
			return errors.New("admin create-user requires root")
		}
		return runAdminCreateUserCommand(args[1:], stdin, stderr)
	}
	if len(args) == 0 || args[0] != "set-password" {
		return adminUsageError()
	}
	handle, err := parseAdminSetPasswordArgs(args[1:])
	if err != nil {
		return err
	}
	handle = strings.TrimPrefix(handle, "@")
	if !adminUsernameRE.MatchString(handle) {
		return errors.New("invalid username handle")
	}
	handle = strings.ToLower(handle)

	password, err := readAdminPassword(stdin)
	if err != nil {
		return err
	}
	defer clear(password)

	salt1 := make([]byte, 32)
	if _, err := io.ReadFull(cryptorand.Reader, salt1); err != nil {
		return fmt.Errorf("generate password salt: %w", err)
	}
	salt2 := make([]byte, 32)
	if _, err := io.ReadFull(cryptorand.Reader, salt2); err != nil {
		return fmt.Errorf("generate password salt: %w", err)
	}
	verifier, augmentedSalt1, err := gotdsrp.NewSRP(cryptorand.Reader).NewHash(password, gotdsrp.Input{
		Salt1: salt1,
		Salt2: salt2,
		G:     tsrp.G,
		P:     tsrp.PBytes(),
	})
	if err != nil {
		return fmt.Errorf("generate SRP verifier: %w", err)
	}
	defer clear(verifier)
	if len(verifier) != tsrp.PadLen || !tsrp.ValidVerifier(verifier) {
		return errors.New("generate SRP verifier: invalid verifier")
	}

	// Config and store startup logs can add paths and other details to stderr;
	// the operator command exposes only its explicit confirmation or error.
	quietLog := slog.New(slog.DiscardHandler)
	cfg, err := config.Load(quietLog)
	if err != nil {
		return err
	}
	ctx := context.Background()
	st, err := store.Open(ctx, cfg.PostgresDSN, cfg.AuthKeyEncKey,
		store.WithLogger(quietLog),
		store.WithPoolConfig(cfg.PostgresPool),
		store.WithStatementTimeout(cfg.StatementTimeout),
		store.WithSQLiteHighFrequencyFlushInterval(cfg.SQLiteHighFrequencyFlushInterval),
		store.WithSessionIP(cfg.SessionIP),
		store.WithSessionDeviceLabels(cfg.SessionDeviceLabels),
		store.WithoutBlobStore(),
	)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() {
		if closeErr := st.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close store: %w", closeErr))
		}
	}()

	reset, err := st.ResetUsernamePassword(ctx, handle, augmentedSalt1, salt2, verifier)
	if err != nil {
		return fmt.Errorf("reset username password: %w", err)
	}
	if _, err := fmt.Fprintf(stderr, "Password reset: %s (user id: %d)\n", reset.Handle, reset.UserID); err != nil {
		return fmt.Errorf("write password reset confirmation: %w", err)
	}
	return nil
}

func parseAdminSetPasswordArgs(args []string) (string, error) {
	var flag, username string
	for index, arg := range args {
		switch index {
		case 0:
			flag = arg
		case 1:
			username = arg
		default:
			return "", adminUsageError()
		}
	}
	switch len(args) {
	case 2:
		if flag == "--username" {
			return username, nil
		}
	case 1:
		if username, ok := strings.CutPrefix(flag, "--username="); ok {
			return username, nil
		}
	}
	return "", adminUsageError()
}

func adminUsageError() error {
	return errors.New("usage: teagramd admin set-password --username <handle>")
}

func runAdminCreateUserCommand(args []string, stdin io.Reader, stderr io.Writer) (err error) {
	handle, err := parseAdminCreateUserArgs(args)
	if err != nil {
		return err
	}
	handle = strings.TrimPrefix(handle, "@")
	if !adminUsernameRE.MatchString(handle) {
		return errors.New("invalid username handle")
	}
	handle = strings.ToLower(handle)
	if api.IsReservedUsername(handle) {
		return errors.New("reserved username handle")
	}

	password, err := readAdminPassword(stdin)
	if err != nil {
		return err
	}
	defer clear(password)

	salt1 := make([]byte, 32)
	if _, err := io.ReadFull(cryptorand.Reader, salt1); err != nil {
		return fmt.Errorf("generate password salt: %w", err)
	}
	salt2 := make([]byte, 32)
	if _, err := io.ReadFull(cryptorand.Reader, salt2); err != nil {
		return fmt.Errorf("generate password salt: %w", err)
	}
	verifier, augmentedSalt1, err := gotdsrp.NewSRP(cryptorand.Reader).NewHash(password, gotdsrp.Input{
		Salt1: salt1,
		Salt2: salt2,
		G:     tsrp.G,
		P:     tsrp.PBytes(),
	})
	if err != nil {
		return fmt.Errorf("generate SRP verifier: %w", err)
	}
	defer clear(verifier)
	if len(verifier) != tsrp.PadLen || !tsrp.ValidVerifier(verifier) {
		return errors.New("generate SRP verifier: invalid verifier")
	}

	quietLog := slog.New(slog.DiscardHandler)
	cfg, err := config.Load(quietLog)
	if err != nil {
		return err
	}
	ctx := context.Background()
	st, err := store.Open(ctx, cfg.PostgresDSN, cfg.AuthKeyEncKey,
		store.WithLogger(quietLog),
		store.WithPoolConfig(cfg.PostgresPool),
		store.WithStatementTimeout(cfg.StatementTimeout),
		store.WithSQLiteHighFrequencyFlushInterval(cfg.SQLiteHighFrequencyFlushInterval),
		store.WithSessionIP(cfg.SessionIP),
		store.WithSessionDeviceLabels(cfg.SessionDeviceLabels),
		store.WithoutBlobStore(),
	)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() {
		if closeErr := st.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close store: %w", closeErr))
		}
	}()

	user, err := st.CreateUsernameAccountWithPassword(ctx, handle, augmentedSalt1, salt2, verifier)
	if err != nil {
		return fmt.Errorf("create username account: %w", err)
	}
	if _, err := fmt.Fprintf(stderr, "User created: %s (user id: %d)\n", handle, user.ID); err != nil {
		return fmt.Errorf("write account creation confirmation: %w", err)
	}
	return nil
}

func parseAdminCreateUserArgs(args []string) (string, error) {
	if len(args) == 2 && args[0] == "--username" {
		return args[1], nil
	}
	if len(args) == 1 {
		if handle, ok := strings.CutPrefix(args[0], "--username="); ok {
			return handle, nil
		}
	}
	return "", errors.New("usage: teagramd admin create-user --username <handle>")
}

func readAdminPassword(stdin io.Reader) ([]byte, error) {
	if file, ok := stdin.(*os.File); ok {
		info, err := file.Stat()
		if err != nil {
			return nil, errors.New("read password input from stdin")
		}
		if info.Mode()&os.ModeCharDevice != 0 {
			return nil, errors.New("interactive password input is unsupported; provide protected stdin")
		}
	}
	reader := bufio.NewReader(stdin)
	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, errors.New("read password input from stdin")
	}
	if err == nil {
		if _, err := reader.ReadByte(); err == nil || !errors.Is(err, io.EOF) {
			return nil, errors.New("password input must contain exactly one line")
		}
	}
	line, hasLF := strings.CutSuffix(line, "\n")
	if hasLF {
		line = strings.TrimSuffix(line, "\r")
	}
	if line == "" {
		return nil, errors.New("password input must be nonempty")
	}
	return []byte(line), nil
}

func runMaintenanceCommand(args []string, log *slog.Logger, _ io.Writer, stderr io.Writer) (err error) {
	var channelSummaryID int64
	var messageSearchPostingsBatchSize int
	var expiringSummaryBatchSize int
	if len(args) == 0 {
		return maintenanceUsageError()
	}
	switch args[0] {
	case "assign-operator", reseedErasureJournal:
		if len(args) != 1 {
			return maintenanceUsageError()
		}
	case "initialize-channel-post-summaries":
		if len(args) != 3 {
			return maintenanceUsageError()
		}
		if args[1] != "--channel-id" {
			return maintenanceUsageError()
		}
		channelSummaryID, err = strconv.ParseInt(args[2], 10, 64)
		if err != nil || channelSummaryID <= 0 {
			return maintenanceUsageError()
		}
	case "initialize-channel-post-expiring-summaries":
		flagSet := flag.NewFlagSet("initialize-channel-post-expiring-summaries", flag.ContinueOnError)
		flagSet.SetOutput(io.Discard)
		batchSize := flagSet.Int("batch-size", 100, "channels per run (1-1000)")
		if err := flagSet.Parse(args[1:]); err != nil || flagSet.NArg() != 0 || *batchSize < 1 || *batchSize > store.ChannelPostExpiringSummaryMaxBatchSize {
			return maintenanceUsageError()
		}
		expiringSummaryBatchSize = *batchSize
	case "initialize-message-search-postings":
		flagSet := flag.NewFlagSet("initialize-message-search-postings", flag.ContinueOnError)
		flagSet.SetOutput(io.Discard)
		batchSize := flagSet.Int("batch-size", 100, "messages per dialog transaction (1-1000)")
		if err := flagSet.Parse(args[1:]); err != nil || flagSet.NArg() != 0 || *batchSize < 1 || *batchSize > store.MessageSearchPostingsInitializationMaxBatchSize {
			return maintenanceUsageError()
		}
		messageSearchPostingsBatchSize = *batchSize
	default:
		return maintenanceUsageError()
	}

	cfg, err := config.Load(log)
	if err != nil {
		return err
	}

	// Maintenance commands deliberately do not validate TG_REGISTRATION or
	// initialize any of the server's listeners, keys, blob backends, or sweeps.
	ctx := context.Background()
	// A reseed holds the journal before the database is first touched, so that
	// one beside a running server is refused without reaching it.
	var journalWriter *erasure.WriterLock
	if args[0] == reseedErasureJournal {
		journal, err := erasure.OpenJournal(cfg.ErasureJournalDir)
		if err != nil {
			return err
		}
		journalWriter, err = journal.Lock()
		if err != nil {
			return err
		}
		// Deferred before the store's Close, so it runs after it.
		defer func() {
			if releaseErr := journalWriter.Release(); releaseErr != nil {
				err = errors.Join(err, releaseErr)
			}
		}()
	}
	storeOptions := []store.Option{
		store.WithLogger(log),
		store.WithPoolConfig(cfg.PostgresPool),
		store.WithSQLiteHighFrequencyFlushInterval(cfg.SQLiteHighFrequencyFlushInterval),
		store.WithSessionIP(cfg.SessionIP),
		store.WithSessionDeviceLabels(cfg.SessionDeviceLabels),
		store.WithoutBlobStore(),
	}
	if messageSearchPostingsBatchSize == 0 && expiringSummaryBatchSize == 0 {
		storeOptions = append(storeOptions, store.WithStatementTimeout(cfg.StatementTimeout))
	}
	st, err := store.Open(ctx, cfg.PostgresDSN, cfg.AuthKeyEncKey, storeOptions...)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() {
		if closeErr := st.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close store: %w", closeErr))
		}
	}()

	if channelSummaryID > 0 {
		if err := st.InitializeChannelPostSummaries(ctx, channelSummaryID); err != nil {
			return fmt.Errorf("initialize channel post summaries: %w", err)
		}
		if _, err := fmt.Fprintf(stderr, "Channel post summaries initialized: %d\n", channelSummaryID); err != nil {
			return fmt.Errorf("write channel post summary confirmation: %w", err)
		}
		return nil
	}
	if expiringSummaryBatchSize > 0 {
		initialized, remaining, err := st.InitializeChannelPostExpiringSummaries(ctx, expiringSummaryBatchSize)
		if err != nil {
			// The error carries the rebuilt and pending counts; a failed run
			// never prints the completion line.
			return fmt.Errorf("initialize channel post expiring summaries: %w", err)
		}
		if _, err := fmt.Fprintf(stderr, "Channel post expiring summaries initialized: %d channels, %d remaining\n", initialized, remaining); err != nil {
			return fmt.Errorf("write channel post expiring summary confirmation: %w", err)
		}
		return nil
	}
	if messageSearchPostingsBatchSize > 0 {
		initialized, err := st.InitializeMessageSearchPostings(ctx, messageSearchPostingsBatchSize)
		if err != nil {
			return fmt.Errorf("initialize message search postings: %w", err)
		}
		if _, err := fmt.Fprintf(stderr, "Message search postings initialized: %d dialogs\n", initialized); err != nil {
			return fmt.Errorf("write message search postings confirmation: %w", err)
		}
		return nil
	}
	if journalWriter != nil {
		if _, err := fmt.Fprintf(stderr, "Warning: %s\n", erasure.ReseedWarning); err != nil {
			return fmt.Errorf("write erasure journal warning: %w", err)
		}
		added, err := erasure.Reseed(ctx, st, journalWriter)
		if err != nil {
			return fmt.Errorf("reseed erasure journal: %w", err)
		}
		if _, err := fmt.Fprintf(stderr, "Erasure journal reseeded: %d records added\n", added); err != nil {
			return fmt.Errorf("write erasure journal confirmation: %w", err)
		}
		return nil
	}
	if err := st.AssignOperatorServerAdministrator(ctx); err != nil {
		return fmt.Errorf("assign operator server administrator: %w", err)
	}
	if _, err := fmt.Fprintln(stderr, "Operator server administrator assigned"); err != nil {
		return fmt.Errorf("write maintenance confirmation: %w", err)
	}
	return nil
}

const reseedErasureJournal = "reseed-erasure-journal"

func maintenanceUsageError() error {
	return errors.New("usage: teagramd maintenance assign-operator | initialize-channel-post-summaries --channel-id <positive-id> | initialize-channel-post-expiring-summaries [--batch-size <1-1000>] | initialize-message-search-postings [--batch-size <1-1000>] | " + reseedErasureJournal)
}

func writeClientConfigUsage(w io.Writer) error {
	if _, err := fmt.Fprintln(w, "usage: teagramd client-config"); err != nil {
		return fmt.Errorf("write client-config usage: %w", err)
	}
	return nil
}

func runClientConfigCommand(stdout io.Writer) error {
	cfg, err := config.LoadClientConfig()
	if err != nil {
		return err
	}
	key, err := loadServerRSAIdentity(cfg.RSAKeyPath)
	if err != nil {
		return err
	}
	endpoint := net.JoinHostPort(cfg.AdvertiseHost, strconv.Itoa(cfg.AdvertisePort))
	wipeGeneration := ""
	if cfg.AdvertiseDemoGuestSignUp {
		wipeGeneration, err = store.ReadDemoWipeGeneration(context.Background(), os.Getenv("TG_POSTGRES_DSN"))
		if err != nil {
			return fmt.Errorf("read demo wipe generation for client-config: %w", err)
		}
	}
	doc, err := discovery.NewDocumentWithWebSocketAdvertiseAddr(
		endpoint,
		endpoint,
		cfg.DCID,
		&key.PublicKey,
		cfg.AdvertiseDemoGuestSignUp,
		wipeGeneration,
		cfg.WebSocketBrowserOnly,
	)
	if err != nil {
		return err
	}
	if cfg.TurnstileEnabled && cfg.PublicWebSocketListenAddr == "" {
		doc.Turnstile = &discovery.Turnstile{SiteKey: cfg.TurnstileSiteKey}
	}
	return discovery.WriteDocument(stdout, doc)
}

func loadServerRSAIdentity(path string) (*rsa.PrivateKey, error) {
	key, err := rsakey.Load(path)
	if err == nil {
		return key, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("server RSA identity missing at %s; on a new install run the bootstrap-identity Job (deploy/k8s/README.md): %w", path, err)
	}
	return nil, fmt.Errorf("load server RSA identity at %s: %w", path, err)
}

func writeBootstrapIdentityUsage(w io.Writer) error {
	if _, err := fmt.Fprintln(w, "usage: teagramd bootstrap-identity"); err != nil {
		return fmt.Errorf("write bootstrap-identity usage: %w", err)
	}
	return nil
}

func runBootstrapIdentityCommand(stdout io.Writer) error {
	path := config.RSAKeyPath()
	key, err := rsakey.Bootstrap(path)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(stdout, "RSA identity bootstrapped: fingerprint=%d path=%s\n", rsakey.Fingerprint(&key.PublicKey), path); err != nil {
		return fmt.Errorf("write identity bootstrap confirmation: %w", err)
	}
	return nil
}

func runInviteCommand(args []string, log *slog.Logger, stdout, stderr io.Writer) (err error) {
	if len(args) == 0 {
		return inviteUsageError()
	}

	var (
		handle   string
		lifetime time.Duration
		id       int64
		userID   int64
	)
	switch args[0] {
	case "issue":
		handle, lifetime, err = parseInviteIssueArgs(args[1:])
		if err != nil {
			return err
		}
	case "list":
		if len(args) != 1 {
			return inviteUsageError()
		}
	case "revoke":
		if len(args) != 2 {
			return inviteUsageError()
		}
		id, err = strconv.ParseInt(args[1], 10, 64)
		if err != nil {
			return fmt.Errorf("invalid invite id %q: %w", args[1], err)
		}
	case "revoke-user", "invitees", "inviter":
		if len(args) != 2 {
			return inviteUsageError()
		}
		userID, err = strconv.ParseInt(args[1], 10, 64)
		if err != nil {
			return fmt.Errorf("invalid user id %q: %w", args[1], err)
		}
		if userID <= 0 {
			return fmt.Errorf("invalid user id %q", args[1])
		}
	default:
		return inviteUsageError()
	}

	cfg, err := config.Load(log)
	if err != nil {
		return err
	}

	// Invite commands deliberately do not validate TG_REGISTRATION or initialize
	// any of the server's listeners, keys, blob backends, or sweeps.
	ctx := context.Background()
	st, err := store.Open(ctx, cfg.PostgresDSN, cfg.AuthKeyEncKey,
		store.WithLogger(log),
		store.WithPoolConfig(cfg.PostgresPool),
		store.WithStatementTimeout(cfg.StatementTimeout),
		store.WithSQLiteHighFrequencyFlushInterval(cfg.SQLiteHighFrequencyFlushInterval),
		store.WithSessionIP(cfg.SessionIP),
		store.WithSessionDeviceLabels(cfg.SessionDeviceLabels),
		store.WithoutBlobStore(),
	)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() {
		if closeErr := st.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close store: %w", closeErr))
		}
	}()

	switch args[0] {
	case "issue":
		var (
			invite store.RegistrationInvite
			secret string
		)
		if lifetime == 0 {
			invite, secret, err = st.IssueInvite(ctx, handle)
		} else {
			invite, secret, err = st.IssueInvite(ctx, handle, lifetime)
		}
		if err != nil {
			return fmt.Errorf("issue invite for %q: %w", strings.ToLower(handle), err)
		}
		if _, err := fmt.Fprintln(stdout, secret); err != nil {
			return fmt.Errorf("write invite secret: %w", err)
		}
		return writeInviteIssued(stderr, invite)
	case "list":
		invites, err := st.ListInvites(ctx)
		if err != nil {
			return err
		}
		return writeInviteList(stdout, invites)
	case "revoke":
		if err := st.RevokeInvite(ctx, id); err != nil {
			return fmt.Errorf("revoke invite %d: %w", id, err)
		}
		if _, err := fmt.Fprintf(stderr, "Revoked: id=%d\n", id); err != nil {
			return fmt.Errorf("write revoke confirmation: %w", err)
		}
		return nil
	case "revoke-user", "invitees", "inviter":
		if _, exists, err := st.UserByID(ctx, userID); err != nil {
			return err
		} else if !exists {
			return fmt.Errorf("unknown user %d", userID)
		}
		switch args[0] {
		case "revoke-user":
			count, err := st.RevokeUserInvites(ctx, userID)
			if err != nil {
				return err
			}
			if _, err := fmt.Fprintf(stderr, "Revoked: user_id=%d count=%d\n", userID, count); err != nil {
				return fmt.Errorf("write user invite revocation count: %w", err)
			}
			return nil
		case "invitees":
			invitees, err := st.ListInviteesForUser(ctx, userID)
			if err != nil {
				return err
			}
			return writeInvitees(stdout, invitees)
		case "inviter":
			inviterID, found, err := st.InviterForUser(ctx, userID)
			if err != nil {
				return err
			}
			return writeInviteAttribution(stdout, userID, inviterID, found)
		default:
			return inviteUsageError()
		}
	default:
		return inviteUsageError()
	}
}

func runBotCommand(args []string, log *slog.Logger, stdout, stderr io.Writer) (err error) {
	return runBotCommandWithEUID(args, log, stdout, stderr, os.Geteuid())
}

func runBotCommandWithEUID(args []string, log *slog.Logger, stdout, stderr io.Writer, euid int) (err error) {
	return runBotCommandWithIO(args, log, os.Stdin, stdout, stderr, euid)
}

func runBotCommandWithIO(args []string, log *slog.Logger, stdin io.Reader, stdout, stderr io.Writer, euid int) (err error) {
	if len(args) == 0 {
		return botUsageError()
	}
	if args[0] == "encrypt" {
		return runBotEncryptCommand(args[1:], stdin, stdout)
	}
	switch args[0] {
	case "create", "rotate", "revoke", "lookup":
		if euid != 0 {
			return fmt.Errorf("bot %s requires root", args[0])
		}
	default:
		return botUsageError()
	}
	var (
		username  string
		firstName string
		botID     int64
	)
	switch args[0] {
	case "create":
		if len(args) != 3 {
			return botUsageError()
		}
		username, firstName = args[1], args[2]
		if api.IsReservedUsername(username) {
			return errors.New("reserved username handle")
		}
	case "rotate", "revoke":
		if len(args) != 2 {
			return botUsageError()
		}
		botID, err = strconv.ParseInt(args[1], 10, 64)
		if err != nil || botID <= 0 {
			return errors.New("invalid bot id")
		}
	case "lookup":
		if len(args) != 2 {
			return botUsageError()
		}
		username = args[1]
	default:
		return botUsageError()
	}

	cfg, err := config.Load(log)
	if err != nil {
		return err
	}
	ctx := context.Background()
	st, err := store.Open(ctx, cfg.PostgresDSN, cfg.AuthKeyEncKey,
		store.WithLogger(log),
		store.WithPoolConfig(cfg.PostgresPool),
		store.WithStatementTimeout(cfg.StatementTimeout),
		store.WithSQLiteHighFrequencyFlushInterval(cfg.SQLiteHighFrequencyFlushInterval),
		store.WithSessionIP(cfg.SessionIP),
		store.WithSessionDeviceLabels(cfg.SessionDeviceLabels),
		store.WithoutBlobStore(),
	)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() {
		if closeErr := st.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close store: %w", closeErr))
		}
	}()

	switch args[0] {
	case "create":
		_, token, err := st.CreateBot(ctx, username, firstName)
		if err != nil {
			return fmt.Errorf("create bot: %w", err)
		}
		if _, err := fmt.Fprintln(stdout, token); err != nil {
			return fmt.Errorf("write bot token: %w", err)
		}
		return nil
	case "rotate":
		token, err := st.RotateBotToken(ctx, botID)
		if err != nil {
			return fmt.Errorf("rotate bot token: %w", err)
		}
		if _, err := fmt.Fprintln(stdout, token); err != nil {
			return fmt.Errorf("write bot token: %w", err)
		}
		return nil
	case "revoke":
		if err := st.RevokeBotToken(ctx, botID); err != nil {
			return fmt.Errorf("revoke bot token: %w", err)
		}
		if _, err := fmt.Fprintf(stderr, "Revoked bot token: id=%d\n", botID); err != nil {
			return fmt.Errorf("write bot token revocation: %w", err)
		}
		return nil
	case "lookup":
		resolution, found, err := st.UsernameByHandle(ctx, username)
		if err != nil {
			return fmt.Errorf("lookup bot username: %w", err)
		}
		if !found {
			return json.NewEncoder(stdout).Encode(map[string]string{"state": "missing"})
		}
		if resolution.Kind == store.UsernameKindChannel {
			return json.NewEncoder(stdout).Encode(map[string]any{
				"state": "found", "owner": "channel", "id": resolution.Channel.ID,
			})
		}
		active := false
		if resolution.User.Kind == store.UserKindBot {
			active, err = st.BotTokenActive(ctx, resolution.User.ID)
			if err != nil {
				return err
			}
		}
		return json.NewEncoder(stdout).Encode(map[string]any{
			"state": "found", "owner": "user", "id": resolution.User.ID,
			"kind": resolution.User.Kind, "first_name": resolution.User.FirstName,
			"token_active": active,
		})
	default:
		return botUsageError()
	}
}

func runBotEncryptCommand(args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) >= 2 {
		if args[0] == "--check-recipient" {
			if len(args) != 2 {
				return botUsageError()
			}
			_, err := age.ParseX25519Recipient(args[1])
			if err != nil {
				return errors.New("invalid age recipient")
			}
			return nil
		}
	}
	if len(args) != 1 {
		return botUsageError()
	}
	recipient, err := age.ParseX25519Recipient(args[0])
	if err != nil {
		return errors.New("invalid age recipient")
	}
	token, err := readBotToken(stdin)
	if err != nil {
		return err
	}
	defer clear(token)

	var ciphertext bytes.Buffer
	armored := armor.NewWriter(&ciphertext)
	encrypted, err := age.Encrypt(armored, recipient)
	if err != nil {
		return errors.New("cannot encrypt bot token")
	}
	if _, err := encrypted.Write(token); err != nil {
		return errors.New("cannot encrypt bot token")
	}
	if err := encrypted.Close(); err != nil {
		return errors.New("cannot encrypt bot token")
	}
	if err := armored.Close(); err != nil {
		return errors.New("cannot encrypt bot token")
	}
	if _, err := stdout.Write(ciphertext.Bytes()); err != nil {
		return errors.New("cannot write encrypted bot token")
	}
	return nil
}

func readBotToken(stdin io.Reader) ([]byte, error) {
	token, err := io.ReadAll(io.LimitReader(stdin, 66))
	if err != nil {
		return nil, errors.New("cannot read bot token")
	}
	if len(token) > 64 {
		clear(token)
		return nil, errors.New("invalid bot token input")
	}
	if len(token) > 0 && token[len(token)-1] == '\n' {
		token = token[:len(token)-1]
	}
	if len(token) == 0 || bytes.ContainsAny(token, "\r\n") {
		clear(token)
		return nil, errors.New("invalid bot token input")
	}
	separator := bytes.IndexByte(token, ':')
	if separator <= 0 || separator == len(token)-1 || bytes.IndexByte(token[separator+1:], ':') >= 0 {
		clear(token)
		return nil, errors.New("invalid bot token input")
	}
	idText := token[:separator]
	if idText[0] == '0' {
		clear(token)
		return nil, errors.New("invalid bot token input")
	}
	for _, b := range idText {
		if b < '0' || b > '9' {
			clear(token)
			return nil, errors.New("invalid bot token input")
		}
	}
	id, parseErr := strconv.ParseInt(string(idText), 10, 64)
	secret := token[separator+1:]
	decoded := make([]byte, base64.RawURLEncoding.DecodedLen(len(secret)))
	decodedLen, decodeErr := base64.RawURLEncoding.Strict().Decode(decoded, secret)
	decoded = decoded[:decodedLen]
	if parseErr != nil || id <= 0 || len(secret) != 43 || decodeErr != nil || len(decoded) != 32 {
		clear(decoded)
		clear(token)
		return nil, errors.New("invalid bot token input")
	}
	clear(decoded)
	return token, nil
}

func botUsageError() error {
	return errors.New("usage: teagramd bot create <username> <first_name> | teagramd bot rotate <bot_id> | teagramd bot revoke <bot_id> | teagramd bot lookup <username> | teagramd bot encrypt <age_recipient> (token on stdin)")
}

func parseInviteIssueArgs(args []string) (string, time.Duration, error) {
	if len(args) == 0 {
		return "", 0, inviteUsageError()
	}
	if len(args) == 1 {
		return args[0], 0, nil
	}
	if len(args) != 3 || args[1] != "--lifetime" {
		return "", 0, inviteUsageError()
	}
	handle := args[0]
	lifetime, err := time.ParseDuration(args[2])
	if err != nil {
		return "", 0, fmt.Errorf("invalid invite lifetime %q: %w", args[2], err)
	}
	return handle, lifetime, nil
}

func inviteUsageError() error {
	return errors.New("usage: teagramd invite issue <handle> [--lifetime <duration>] | teagramd invite list | teagramd invite revoke <id> | teagramd invite revoke-user <user-id> | teagramd invite invitees <user-id> | teagramd invite inviter <user-id>")
}

func writeInviteIssued(w io.Writer, invite store.RegistrationInvite) error {
	if _, err := fmt.Fprintf(w, "Invite issued: id=%d handle=%s expires=%s\n", invite.ID, invite.Handle, invite.ExpiresAt.Format(time.RFC3339)); err != nil {
		return fmt.Errorf("write invite metadata: %w", err)
	}
	return nil
}

func writeInviteList(w io.Writer, invites []store.RegistrationInvite) error {
	table := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(table, "ID\tHANDLE\tINVITER\tSTATE\tISSUED\tEXPIRES"); err != nil {
		return fmt.Errorf("write invite list: %w", err)
	}
	for _, invite := range invites {
		inviter := ""
		if invite.InviterUserID != nil {
			inviter = strconv.FormatInt(*invite.InviterUserID, 10)
		}
		if _, err := fmt.Fprintf(table, "%d\t%s\t%s\t%s\t%s\t%s\n",
			invite.ID,
			invite.Handle,
			inviter,
			invite.State,
			invite.IssuedAt.Format(time.RFC3339),
			invite.ExpiresAt.Format(time.RFC3339),
		); err != nil {
			return fmt.Errorf("write invite list: %w", err)
		}
	}
	if err := table.Flush(); err != nil {
		return fmt.Errorf("write invite list: %w", err)
	}
	return nil
}

func writeInvitees(w io.Writer, invitees []store.RegistrationInvitee) error {
	table := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(table, "INVITEE_USER_ID\tREDEEMED_AT"); err != nil {
		return fmt.Errorf("write invitees: %w", err)
	}
	for _, invitee := range invitees {
		if _, err := fmt.Fprintf(table, "%d\t%s\n", invitee.UserID, invitee.RedeemedAt.Format(time.RFC3339)); err != nil {
			return fmt.Errorf("write invitees: %w", err)
		}
	}
	if err := table.Flush(); err != nil {
		return fmt.Errorf("write invitees: %w", err)
	}
	return nil
}

func writeInviteAttribution(w io.Writer, userID, inviterID int64, found bool) error {
	if !found {
		if _, err := fmt.Fprintf(w, "User %d was created without a user invite\n", userID); err != nil {
			return fmt.Errorf("write invite attribution: %w", err)
		}
		return nil
	}
	if _, err := fmt.Fprintf(w, "User %d was invited by user %d\n", userID, inviterID); err != nil {
		return fmt.Errorf("write invite attribution: %w", err)
	}
	return nil
}

func run(log *slog.Logger) error {
	return runAtBlobModePath(log, blobModeDirectory)
}

func photoThumbSupervisorForStartup(
	log *slog.Logger,
	newSupervisor func() (*photothumb.Supervisor, error),
) *photothumb.Supervisor {
	supervisor, err := newSupervisor()
	if err != nil {
		log.Warn("photo thumbnail worker unavailable; photo uploads will continue without derivatives", "err", err)
		return nil
	}
	return supervisor
}

func newPublicBotAPIListener(listener net.Listener, maxConnections int) net.Listener {
	return botapi.LimitConnectionsGlobally(listener, maxConnections)
}

func newTailnetBotAPIListener(listener net.Listener, logger *slog.Logger) net.Listener {
	return botapi.RequireProxyV1(listener, logger)
}

func serveBotAPIServer(server *http.Server, listener net.Listener, name string, logger *slog.Logger, failures chan<- error) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error(name+" Bot API server", "err", err)
			if failures != nil {
				failures <- fmt.Errorf("%s Bot API server: %w", name, err)
			}
		}
	}()
	return done
}

func serveUntilBotAPIError(ctx context.Context, failures <-chan error, serve func(context.Context) error) error {
	serveCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	served := make(chan error, 1)
	go func() { served <- serve(serveCtx) }()
	select {
	case err := <-failures:
		cancel()
		return errors.Join(err, <-served)
	case err := <-served:
		return err
	case <-ctx.Done():
		cancel()
		return <-served
	}
}

func runAtBlobModePath(log *slog.Logger, blobModePath string) (runErr error) {
	if err := validateServeEnvironment(); err != nil {
		return err
	}
	var cfg config.Config
	var stickerSets *api.StickerSetCatalog
	var stopLimaMemoryDiagnostics func()
	var startupErr error
	restoreLimaGoMemoryLimit, err := withLimaGoMemoryLimit(log, limaCgroupMemoryMaxPath, func() error {
		stopLimaMemoryDiagnostics, startupErr = startLimaRuntimeMemoryDiagnostics(log)
		if startupErr != nil {
			return startupErr
		}
		cfg, startupErr = config.LoadServerConfig(log)
		if startupErr != nil {
			return startupErr
		}
		stickerSets, startupErr = api.LoadStickerSetCatalog(cfg.StickerBundle)
		if startupErr != nil {
			return fmt.Errorf("load sticker catalogue: %w", startupErr)
		}
		return nil
	})
	if err != nil {
		if stopLimaMemoryDiagnostics != nil {
			stopLimaMemoryDiagnostics()
		}
		return err
	}
	defer restoreLimaGoMemoryLimit()
	defer stopLimaMemoryDiagnostics()
	blobAuthority, err := blobmode.Read(blobModePath, blobmode.EffectiveConfig{BlobDir: cfg.BlobDir, BlobS3: cfg.BlobS3})
	if err != nil {
		return err
	}

	// Validate registration modes immediately after config load, before any
	// resource-intensive init (RSA/DB/blob). A bad value fails fast with a
	// message naming the variable.
	if err := cfg.ValidateRegistrationMode(); err != nil {
		return err
	}
	processIdentity, err := admin.NewProcessIdentity(cfg.ReplicaID)
	if err != nil {
		return fmt.Errorf("process identity: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	stopShutdownWatchdog := startProcessShutdownWatchdog(ctx, processShutdownTimeout)
	defer stopShutdownWatchdog()
	// The erasure tripwire shuts down without a signal, so it has its own.
	trippedCtx, armTripwireDeadline := context.WithCancel(context.Background())
	stopTripwireWatchdog := startProcessShutdownWatchdog(trippedCtx, processShutdownTimeout)
	defer armTripwireDeadline()
	defer stopTripwireWatchdog()
	serviceCtx, cancelService := context.WithCancel(context.Background())
	defer cancelService()

	key, err := loadServerRSAIdentity(cfg.RSAKeyPath)
	if err != nil {
		return err
	}
	fingerprint := rsakey.Fingerprint(&key.PublicKey)
	if cfg.ExpectedRSAFingerprint != nil && fingerprint != *cfg.ExpectedRSAFingerprint {
		return errors.New("server RSA key fingerprint does not match TG_RSA_KEY_FINGERPRINT")
	}
	keyID, err := rsakey.KeyID(&key.PublicKey)
	if err != nil {
		return err
	}
	advertise := net.JoinHostPort(cfg.AdvertiseHost, strconv.Itoa(cfg.AdvertisePort))
	log.Info("server RSA key", "key_id", keyID, "fingerprint", fingerprint, "path", cfg.RSAKeyPath)

	blobs, err := newBlobStoreWithAuthority(ctx, cfg, log, blobAuthority)
	if err != nil {
		return err
	}

	// The journal's writer lock is taken before the database is first touched, so
	// that a second server on the same journal is refused without reaching it.
	journal, err := erasure.OpenJournal(cfg.ErasureJournalDir)
	if err != nil {
		return err
	}
	journalWriter, err := journal.Lock()
	if err != nil {
		return err
	}
	// Deferred before the store's Close, so it runs after it.
	defer func() {
		if releaseErr := journalWriter.Release(); releaseErr != nil {
			runErr = errors.Join(runErr, releaseErr)
		}
	}()

	st, err := store.Open(ctx, cfg.PostgresDSN, cfg.AuthKeyEncKey, store.WithLogger(log),
		store.WithAuthKeyUnbindLogging(cfg.LogAuthKeyUnbinds), store.WithBlobStore(blobs),
		store.WithPoolConfig(cfg.PostgresPool),
		store.WithStatementTimeout(cfg.StatementTimeout),
		store.WithSQLiteHighFrequencyFlushInterval(cfg.SQLiteHighFrequencyFlushInterval),
		store.WithSessionIP(cfg.SessionIP),
		store.WithSessionDeviceLabels(cfg.SessionDeviceLabels))
	if err != nil {
		return err
	}
	defer closeStoreOnReturn(log, st.Close, &runErr)
	wipeGeneration := ""
	if cfg.AdvertiseDemoGuestSignUp {
		wipeGeneration, err = st.DemoWipeGeneration(ctx)
		if err != nil {
			return fmt.Errorf("read demo wipe generation: %w", err)
		}
	}
	clientDiscovery, publicClientDiscovery, err := listenerDiscoveryDocuments(cfg, &key.PublicKey, wipeGeneration)
	if err != nil {
		return err
	}
	hasStoredAuthKeys, err := st.ValidateAuthKeyEncryption(ctx)
	if err != nil {
		return fmt.Errorf("validate auth-key encryption identity: %w", err)
	}
	if !hasStoredAuthKeys {
		log.Info("auth-key encryption readiness: first-bootstrap database has no stored auth keys")
	}
	if err := st.ValidateChannelPostSummariesReady(ctx); err != nil {
		return fmt.Errorf("validate channel post summaries before startup: %w", err)
	}
	if pending, err := st.ChannelPostExpiringSummaryPending(ctx); err != nil {
		log.Warn("channel post expiring summary rollout check failed", "err", err)
	} else if pending > 0 {
		log.Warn("group history still scans expired unswept posts for channels awaiting the expiring-summary rollout; run `teagramd maintenance initialize-channel-post-expiring-summaries` until it reports 0 remaining",
			"pending_channels", pending)
	}
	// Before any listener opens: erasures a restore removed are applied again,
	// and a database that cannot be reconciled with the journal is not served.
	erasures := erasure.NewService(st, journalWriter, log)
	if err := erasures.Recover(ctx); err != nil {
		return fmt.Errorf("erasure journal gate: %w", err)
	}
	stopErasures, err := erasures.Start()
	if err != nil {
		return err
	}
	defer stopErasures()
	if err := st.RefreshCatalogSnapshot(ctx); err != nil {
		// Catalog data is optional for the built-in English behavior. A failed
		// refresh must not prevent the core server from starting.
		log.Warn("language catalog refresh failed", "err", err)
	}
	log.Info("file assembly concurrency bound",
		"limit", st.AssemblyConcurrencyLimit(),
		"reserved_pool_connections", st.AssemblyPoolHeadroom())

	// Run the sweep under a cancelable child context and wait for it to exit
	// before the store pool closes, so shutdown never closes the pool out from
	// under an in-flight sweep. This defer is registered after st.Close so it
	// runs first (LIFO): cancel the sweep, wait it out, then Close runs.
	sweepCtx, cancelSweep := context.WithCancel(serviceCtx)
	var sweepWG sync.WaitGroup
	sweepWG.Go(func() {
		sweepExpiredCodes(sweepCtx, st, log)
	})
	sweepWG.Go(func() {
		sweepExpiredAuthorizations(sweepCtx, st, log)
	})
	sweepWG.Go(func() {
		sweepNeverBoundAuthKeys(sweepCtx, st, cfg.AuthKeySweepIdleWindow, cfg.AuthKeySweepMaxAge, mtproto.DefaultPendingLoginLifetime, log)
	})
	sweepWG.Go(func() {
		sweepExpiredUploadParts(sweepCtx, st, cfg.UploadPartTTL, log)
	})
	sweepWG.Go(func() {
		sweepExpiredChatReadReceipts(sweepCtx, st, log)
	})
	sweepWG.Go(func() {
		reclaimOrphanedPartBytes(sweepCtx, st, cfg.UploadPartTTL, log)
	})
	sweepWG.Go(func() {
		sweepExpiredRateLimits(sweepCtx, st, log)
	})
	sweepWG.Go(func() {
		sweepExpiredSendCodeIPLimits(sweepCtx, st, log)
	})
	sweepWG.Go(func() {
		sweepExpiredSignInFailLimits(sweepCtx, st, log)
	})
	sweepWG.Go(func() {
		sweepExpiredAdminSessions(sweepCtx, st, log)
	})
	sweepWG.Go(func() {
		sweepExpiredUserStickerSetReports(sweepCtx, st, log)
	})
	sweepWG.Go(func() {
		sweepExpiredSRPChallenges(sweepCtx, st, log)
	})
	sweepWG.Go(func() {
		sweepExpiredHistoryMessages(sweepCtx, st, log)
	})
	sweepWG.Go(func() {
		sweepDeletedChannelPosts(sweepCtx, st, log)
	})
	if cfg.MediaErasureReportInterval > 0 {
		sweepWG.Go(func() {
			reportMediaErasureCandidates(sweepCtx, st, cfg.MediaErasureMinAge, cfg.BlobScanTempMinAge, cfg.MediaErasureReportInterval, log)
		})
	}
	if cfg.MediaErasureIntervalMin > 0 {
		sweepWG.Go(func() {
			sweepMediaErasure(sweepCtx, st, cfg, log)
		})
	}
	defer func() {
		cancelSweep()
		sweepWG.Wait()
	}()

	if cfg.BlobScanReportInterval > 0 {
		sweepWG.Go(func() {
			reportBlobDisk(sweepCtx, blobs, st, cfg.BlobScanTempMinAge, cfg.BlobScanReportInterval, log)
		})
	}

	// Derive the peer-hash subkey here, at process start, and hand only the
	// subkey to the RPC layer. cfg.AuthKeyEncKey itself must not travel past
	// store.Open: its reach today is storage, and this must not widen it.
	peerSubkey, err := peerhash.Subkey(cfg.AuthKeyEncKey)
	if err != nil {
		return err
	}
	peers, err := peerhash.New(peerSubkey)
	if err != nil {
		return err
	}

	// The profile-photo hash is its own capability domain and gets its own
	// subkey from the same master, derived at process start for the same reason:
	// only the subkey reaches the RPC layer, and the gallery lane holds nothing
	// but that.
	photoSubkey, err := photohash.Subkey(cfg.AuthKeyEncKey)
	if err != nil {
		return err
	}
	photos, err := photohash.New(photoSubkey)
	if err != nil {
		return err
	}
	photoThumbs := photoThumbSupervisorForStartup(log, photothumb.New)

	tgcfg := api.DefaultConfig(cfg.DCID, cfg.AdvertiseHost, cfg.AdvertisePort)
	tgcfg.MeURLPrefix = cfg.PublicLinkPrefix
	notifyMetrics := store.NewNotificationMetrics()
	dialogFilterSync := api.NewDialogFilterSync()
	var turnstileVerifier api.SignUpTurnstileVerifier
	if cfg.Turnstile.Enabled() {
		turnstileVerifier = api.NewTurnstileVerifierWithConfig(
			cfg.Turnstile.SecretKey, cfg.Turnstile.Hostnames, cfg.Turnstile.QABypassToken, log,
		)
	}
	newHandler := func(registrationMode config.RegistrationMode, turnstileEnabled, turnstileSignInEnabled bool) mtproto.Handler {
		turnstileSiteKey := ""
		var verifier api.SignUpTurnstileVerifier
		if turnstileEnabled && cfg.Turnstile.Enabled() {
			turnstileSiteKey = cfg.Turnstile.SiteKey
			verifier = turnstileVerifier
		}
		return api.NewWithPhotoThumbsAndDialogFilterSyncAndUploadPartTTLAndTurnstileAndWelcomeChannelAndSignInAndStickerCatalogAndUserInviteQuotaAndDemoGeneralChat(
			st, cfg.DCID, tgcfg, log, cfg.LogLoginCodes, cfg.MaxFileBytes, blobs,
			cfg.MaxUserStorageBytes, peers, photos, cfg.RateLimits, registrationMode,
			dialogFilterSync, photoThumbs, cfg.UploadPartTTL, turnstileSiteKey,
			verifier, cfg.WelcomeChannel, turnstileSignInEnabled, cfg.RecoveryEmailMode,
			cfg.SignUpTermsOfService, stickerSets, cfg.StickerImportMode, cfg.UserInviteQuota, cfg.UserInviteMinAccountAge, cfg.UploadsDisabled, cfg.PreviousPublicLinkPrefixes, cfg.FragmentLinkHost, cfg.DemoGeneralChatEnabled, notifyMetrics,
		)
	}
	if cfg.LogLoginCodes {
		log.Warn("TG_LOG_LOGIN_CODES is on: login codes are written to the log in cleartext")
	}
	cfg.WarnClientAddrTrust(log)

	server, publicHandler := newListenerScopedServer(cfg, exchange.PrivateKey{RSA: key}, st, log, newHandler)
	if err := server.SetTCPListenerPath(cfg.ListenPath); err != nil {
		return err
	}
	if err := server.SetWebSocketListenerPath(cfg.WebSocketListenPath); err != nil {
		return err
	}
	server.SetWebSocketOriginPatterns(cfg.WebSocketOriginPatterns)
	if err := server.SetWebSocketBrowserOnly(cfg.WebSocketBrowserOnly); err != nil {
		return fmt.Errorf("set WebSocket browser-only policy: %w", err)
	}
	if err := server.SetClientDiscoveryDocument(clientDiscovery); err != nil {
		return fmt.Errorf("set client discovery document: %w", err)
	}
	if err := trustClientAddr(server, cfg, log); err != nil {
		return err
	}
	if err := server.SetPreAuthLimits(cfg.PreAuth); err != nil {
		return err
	}
	if err := server.SetExchangeLimits(cfg.KeyExchangeLimits); err != nil {
		return err
	}
	if err := server.SetDiscoveryLimits(cfg.DiscoveryLimits); err != nil {
		return err
	}
	if err := server.SetMaxConnsPerUnboundKey(cfg.MaxConnsPerUnboundKey); err != nil {
		return err
	}
	if err := server.SetMaxPendingLoginConns(cfg.MaxPendingLoginConns); err != nil {
		return err
	}
	if err := server.SetReplicaCount(cfg.ReplicaCount); err != nil {
		return err
	}
	if err := server.SetRPCDeadline(cfg.RPCDeadline); err != nil {
		return err
	}
	cfg.WarnPreAuthLifetime(log)

	// Each session bind or last disconnect records one users status transition.
	// In SQLite, SetUserStatus shares account.updateStatus's high-frequency buffer.
	server.OnStatusChange(func(ctx context.Context, userID int64, online bool) {
		if err := st.SetUserStatus(ctx, userID, online); err != nil {
			log.Error("set user status", "user_id", userID, "online", online, "err", err)
			return
		}
		if err := st.Notify(ctx, store.ChannelStatus, store.StatusPayload(userID, online)); err != nil {
			log.Error("notify status", "user_id", userID, "err", err)
		}
	})

	// Cross-replica real-time delivery: the listener wakes on NOTIFY and pushes
	// each user's pending updates to their live conns in this process. Drained
	// before the store pool closes (defer registered after st.Close, runs first).
	updater := api.NewUpdaterWithDialogFilterSyncAndStickerCatalog(st, cfg.DCID, server.Registry(), log, peers, dialogFilterSync, stickerSets, notifyMetrics)
	var botAPIHandler http.Handler
	var botAPIUpdateNotifier botUpdateNotifier
	if cfg.BotAPIListenAddr != "" || cfg.BotAPIPublicListenAddr != "" || cfg.BotAPITailnetListenAddr != "" {
		handler := botapi.NewHandler(st, log, cfg.RateLimits.MessageSend)
		botAPIHandler = handler
		botAPIUpdateNotifier = handler
	}
	deliverUpdates := updater.Deliver
	if botAPIUpdateNotifier != nil {
		deliverUpdates = func(ctx context.Context, ownerID int64) {
			deliverWithBotAPINotify(ctx, botAPIUpdateNotifier, updater.Deliver, ownerID)
		}
	}
	stopDialogFilterRecovery := updater.StartDialogFilterRecovery(serviceCtx)
	defer stopDialogFilterRecovery()
	_, stopListener, err := store.StartListenerWithDialogPinsAndStickerSets(serviceCtx, cfg.PostgresDSN, deliverUpdates, updater.DeliverTyping, updater.Evict, updater.DeliverChannelPost, updater.DeliverEncryption, updater.DeliverStatus, updater.DeliverEncryptedMsg, updater.DeliverReactions, updater.DeliverPinned, updater.MarkDialogFilters, updater.DeliverDialogPins, updater.DeliverStickerSets, updater.DialogFilterListenerReconnected, log, notifyMetrics)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := stopListener(); cerr != nil {
			log.Error("listener stop", "err", cerr)
		}
	}()
	fleetPublisher := fleet.NewPublisher(
		st, server.Registry(), processIdentity.Generation, processIdentity.ReplicaID, fleet.BuildVersion(),
	)
	stopFleetPublisher := fleetPublisher.Start(ctx)
	defer func() {
		if err := stopFleetPublisher(); err != nil {
			log.Error("fleet telemetry shutdown", "err", err)
		}
	}()

	// Every HTTP server that admits clients, for the erasure tripwire to close.
	var httpServers []*http.Server

	// Start the admin HTTP server on a separate listener with login, logout,
	// CSRF protection, rate limiting, and security headers.
	if cfg.AdminListenAddr != "" {
		// One shared sampler feeds every dashboard stream; it idles while
		// nobody is connected. Delivery lag state is shared with JSON and the
		// dashboard so all authenticated surfaces retain the same complete
		// sample after a partial attempt.
		deliveryLag := admin.NewDeliveryLagSampler()
		metricsCache := admin.NewMetricsSnapshotCache(server.Registry(), st, processIdentity, deliveryLag, notifyMetrics)
		events := admin.NewBroadcaster(admin.BroadcasterConfig{
			Store:  st,
			Sample: metricsCache.Snapshot,
			Logger: log,
			Render: admin.DashboardFragmentRenderer,
		})
		var eventsWG sync.WaitGroup
		eventsCtx, stopEvents := context.WithCancel(serviceCtx)
		defer stopEvents()
		eventsWG.Go(func() { events.Run(eventsCtx) })

		adminRouter := admin.AdminRouter(admin.LoginHandlerConfig{
			Store:         st,
			TokenHash:     cfg.AdminTokenHash,
			Logger:        log,
			AdminOrigin:   cfg.AdminOrigin,
			Events:        events,
			NotifyMetrics: notifyMetrics,
			DeliveryLag:   deliveryLag,
			Metrics:       metricsCache,
		}, server.Registry())
		adminSrv := &http.Server{
			Addr:              cfg.AdminListenAddr,
			Handler:           adminRouter,
			ReadHeaderTimeout: 5 * time.Second,
			MaxHeaderBytes:    8192,
		}
		var adminLC net.ListenConfig
		adminLn, err := adminLC.Listen(ctx, "tcp", cfg.AdminListenAddr)
		if err != nil {
			return fmt.Errorf("admin listen: %w", err)
		}
		httpServers = append(httpServers, adminSrv)
		log.Info("admin server listening", "addr", cfg.AdminListenAddr)
		go func() {
			if err := adminSrv.Serve(adminLn); err != nil && err != http.ErrServerClosed {
				log.Error("admin server", "err", err)
			}
		}()
		defer func() {
			// Stop the broadcaster first: it closes every open SSE stream, and
			// Shutdown waits on in-flight requests, which a live stream is.
			stopEvents()
			eventsWG.Wait()

			shutdownCtx, cancel := context.WithTimeout(context.Background(), adminShutdownTimeout)
			defer cancel()
			if err := adminSrv.Shutdown(shutdownCtx); err != nil {
				log.Error("admin server shutdown", "err", err)
			}
		}()
	}

	botAPIErrors := make(chan error, 3)
	if cfg.BotAPIListenAddr != "" {
		botAPIServer := botapi.NewServerWithHandler(cfg.BotAPIListenAddr, botAPIHandler, log)
		var botAPILC net.ListenConfig
		botAPILn, err := botAPILC.Listen(ctx, "tcp", cfg.BotAPIListenAddr)
		if err != nil {
			return fmt.Errorf("bot API listen: %w", err)
		}
		botAPILn = botapi.LimitConnectionsPerIP(botAPILn, botapi.DefaultMaxConnectionsPerIP)
		log.Info("Bot API server listening", "addr", cfg.BotAPIListenAddr)
		httpServers = append(httpServers, botAPIServer)
		serveBotAPIServer(botAPIServer, botAPILn, "loopback", log, nil)
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), botAPIShutdownTimeout)
			defer cancel()
			if err := botAPIServer.Shutdown(shutdownCtx); err != nil {
				log.Error("Bot API server shutdown", "err", err)
			}
		}()
	}

	if cfg.BotAPIPublicListenAddr != "" {
		publicHandler := botapi.WithPublicPath(botAPIHandler, cfg.BotAPIPublicProxyCIDRs)
		botAPIServer := botapi.NewServerWithHandler(cfg.BotAPIPublicListenAddr, publicHandler, log)
		var botAPILC net.ListenConfig
		botAPILn, err := botAPILC.Listen(ctx, "tcp", cfg.BotAPIPublicListenAddr)
		if err != nil {
			return fmt.Errorf("public Bot API listen: %w", err)
		}
		botAPILn = newPublicBotAPIListener(botAPILn, cfg.BotAPIPublicMaxConnections)
		log.Info("public Bot API server listening", "addr", cfg.BotAPIPublicListenAddr)
		httpServers = append(httpServers, botAPIServer)
		serveBotAPIServer(botAPIServer, botAPILn, "public", log, botAPIErrors)
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), botAPIShutdownTimeout)
			defer cancel()
			if err := botAPIServer.Shutdown(shutdownCtx); err != nil {
				log.Error("public Bot API server shutdown", "err", err)
			}
		}()
	}

	if cfg.BotAPITailnetListenAddr != "" {
		tailnetHandler := botapi.WithTailnetPath(botAPIHandler)
		botAPIServer := botapi.NewServerWithHandler(cfg.BotAPITailnetListenAddr, tailnetHandler, log)
		var botAPILC net.ListenConfig
		botAPILn, err := botAPILC.Listen(ctx, "tcp", cfg.BotAPITailnetListenAddr)
		if err != nil {
			return fmt.Errorf("tailnet Bot API listen: %w", err)
		}
		botAPILn = newTailnetBotAPIListener(botAPILn, log)
		log.Info("tailnet Bot API server listening", "addr", cfg.BotAPITailnetListenAddr)
		httpServers = append(httpServers, botAPIServer)
		serveBotAPIServer(botAPIServer, botAPILn, "tailnet", log, botAPIErrors)
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), botAPIShutdownTimeout)
			defer cancel()
			if err := botAPIServer.Shutdown(shutdownCtx); err != nil {
				log.Error("tailnet Bot API server shutdown", "err", err)
			}
		}()
	}

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", cfg.ListenAddr)
	if err != nil {
		return err
	}
	log.Info("listening", "addr", cfg.ListenAddr, "advertise", advertise, "dc", cfg.DCID)
	var websocketLn net.Listener
	if cfg.WebSocketListenAddr != "" {
		websocketLn, err = lc.Listen(ctx, "tcp", cfg.WebSocketListenAddr)
		if err != nil {
			return errors.Join(fmt.Errorf("websocket listen: %w", err), closeListener(ln))
		}
		log.Info("WebSocket MTProto listening",
			"addr", cfg.WebSocketListenAddr,
			"browser_only", cfg.WebSocketBrowserOnly,
			"native_mtproto_endpoint_must_be_unreachable", cfg.WebSocketBrowserOnly,
		)
	}

	var publicWebSocket *publicWebSocketListener
	if cfg.PublicWebSocketListenAddr != "" {
		publicLn, listenErr := lc.Listen(ctx, "tcp", cfg.PublicWebSocketListenAddr)
		if listenErr != nil {
			closeErr := errors.Join(closeListener(websocketLn), closeListener(ln))
			return errors.Join(fmt.Errorf("public websocket listen: %w", listenErr), closeErr)
		}
		log.Info("Public WebSocket MTProto listening",
			"addr", cfg.PublicWebSocketListenAddr,
			"browser_only", cfg.PublicWebSocketBrowserOnly,
			"native_mtproto_endpoint_must_be_unreachable", cfg.PublicWebSocketBrowserOnly,
		)
		publicWebSocket = newPublicWebSocketListener(cfg, publicLn, publicHandler, publicClientDiscovery)
	}

	halt := haltAdmission(log, armTripwireDeadline, httpServers)
	go forwardErasureFailure(serviceCtx, erasures.Failed(), halt, botAPIErrors)

	return serveUntilBotAPIError(ctx, botAPIErrors, func(ctx context.Context) error {
		return serveMTProto(ctx, server, ln, websocketLn, publicWebSocket)
	})
}

// forwardErasureFailure makes the erasure tripwire end serving like a failed
// listener does, after halt: the process exits non-zero.
func forwardErasureFailure(ctx context.Context, failed <-chan error, halt func(), failures chan<- error) {
	select {
	case err := <-failed:
		halt()
		failures <- err
	case <-ctx.Done():
	}
}

// haltAdmission returns a function that starts the shutdown deadline and closes
// the HTTP servers, listeners and connections alike, without waiting for any
// drain. The MTProto listeners close when serving is cancelled.
func haltAdmission(log *slog.Logger, armDeadline func(), servers []*http.Server) func() {
	return func() {
		armDeadline()
		for _, server := range servers {
			if err := server.Close(); err != nil {
				log.Error("close HTTP server after the erasure tripwire", "err", err)
			}
		}
	}
}

func closeStoreOnReturn(log *slog.Logger, closeStore func() error, runErr *error) {
	if closeErr := closeStore(); closeErr != nil {
		log.Error("store close", "err", closeErr)
		*runErr = errors.Join(*runErr, fmt.Errorf("store close: %w", closeErr))
	}
}

func listenerDiscoveryDocuments(cfg config.Config, pub *rsa.PublicKey, wipeGeneration string) (discovery.Document, discovery.Document, error) {
	advertise := net.JoinHostPort(cfg.AdvertiseHost, strconv.Itoa(cfg.AdvertisePort))
	clientDiscovery, err := discovery.NewDocumentWithWebSocketAdvertiseAddr(
		advertise,
		advertise,
		cfg.DCID,
		pub,
		cfg.AdvertiseDemoGuestSignUp,
		wipeGeneration,
		cfg.WebSocketBrowserOnly,
	)
	if err != nil {
		return discovery.Document{}, discovery.Document{}, fmt.Errorf("validate discovery identity: %w", err)
	}
	if cfg.PublicWebSocketListenAddr == "" {
		if cfg.Turnstile.Enabled() {
			clientDiscovery.Turnstile = &discovery.Turnstile{SiteKey: cfg.Turnstile.SiteKey}
		}
		return clientDiscovery, clientDiscovery, nil
	}

	publicAdvertise := advertise
	if cfg.PublicWebSocketAdvertiseHost != "" {
		publicAdvertise = net.JoinHostPort(cfg.PublicWebSocketAdvertiseHost, strconv.Itoa(cfg.PublicWebSocketAdvertisePort))
	}
	publicClientDiscovery, err := discovery.NewDocumentWithWebSocketAdvertiseAddr(
		advertise,
		publicAdvertise,
		cfg.DCID,
		pub,
		cfg.AdvertiseDemoGuestSignUp,
		wipeGeneration,
		cfg.PublicWebSocketBrowserOnly,
	)
	if err != nil {
		return discovery.Document{}, discovery.Document{}, fmt.Errorf("validate public WebSocket discovery identity: %w", err)
	}
	if cfg.Turnstile.Enabled() {
		publicClientDiscovery.Turnstile = &discovery.Turnstile{SiteKey: cfg.Turnstile.SiteKey}
	}
	return clientDiscovery, publicClientDiscovery, nil
}

func closeListener(listener net.Listener) error {
	if listener == nil {
		return nil
	}
	if err := listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		return err
	}
	return nil
}

func newBlobStore(ctx context.Context, cfg config.Config, log *slog.Logger) (blob.Store, error) {
	return newBlobStoreWithAuthority(ctx, cfg, log, blobmode.Authority{})
}

func newBlobStoreWithAuthority(ctx context.Context, cfg config.Config, log *slog.Logger, authority blobmode.Authority) (blob.Store, error) {
	if cfg.BlobS3 == nil {
		return blob.NewLocal(cfg.BlobDir)
	}
	acceptedPlaintext := authority.Present && authority.Outcome == blobmode.OutcomeS3Accepted
	encryptedMigration := authority.Present && authority.Outcome == blobmode.OutcomeEncrypted
	if authority.Present && !acceptedPlaintext && !encryptedMigration {
		return nil, errors.New("blob-mode authority is not valid for the configured S3 backend")
	}
	if acceptedPlaintext {
		log.Warn("S3 media encryption remains disabled for accepted plaintext cutover", "mode", authority.Outcome)
	} else if cfg.MediaKeys == nil {
		return nil, errors.New("S3 media encryption requires TG_MEDIA_KEY_DIR and TG_MEDIA_KEY_CURRENT")
	}
	s3cfg := *cfg.BlobS3
	// NewS3 emits the plaintext warning while it constructs the client, so
	// the logger must be selected before construction rather than after it.
	s3cfg.Logger = log
	if encryptedMigration {
		return blob.NewMigratedS3Store(ctx, s3cfg, cfg.MediaKeys)
	}
	blobs, _, err := blob.NewS3Store(ctx, s3cfg, cfg.MediaKeys, !acceptedPlaintext)
	if err != nil {
		return nil, err
	}
	return blobs, nil
}

// trustClientAddr applies the configured client-address source to the server.
//
// The switch is exhaustive on purpose and has no permissive default: config
// validation already rejects any other value, and a fallback to socket keying
// added here would be the silent collapse into one global bucket that the mode
// exists to prevent.
func trustClientAddr(server *mtproto.Server, cfg config.Config, log *slog.Logger) error {
	switch cfg.ClientAddrTrust {
	case config.ClientAddrSocket:
		return nil
	case config.ClientAddrProxyV2:
		log.Info("client addresses are read from PROXY protocol v2 headers",
			"trust", string(cfg.ClientAddrTrust),
			"balancers", cfg.ClientAddrProxies)
		server.TrustProxyV2Headers(cfg.ClientAddrProxies)
		return nil
	case config.ClientAddrCFConnectingIP:
		log.Info("public WebSocket client addresses are read from CF-Connecting-IP",
			"trust", string(cfg.ClientAddrTrust),
			"forwarders", cfg.CFConnectingIPProxies,
			"other_listeners", "socket")
		server.TrustCFConnectingIPProxies(cfg.CFConnectingIPProxies)
		return nil
	default:
		return fmt.Errorf("unsupported client address trust mode %q", cfg.ClientAddrTrust)
	}
}

// sweepExpiredCodes periodically deletes expired login codes until ctx is
// canceled.
//
// ponytail: naive full-table DELETE on a plain ticker. Fine at login-code
// volumes; if phone_codes gets hot, add an index on expires_at, partition by
// time, or move the sweep to an external cron/job scheduler.
func sweepExpiredCodes(ctx context.Context, st *store.Store, log *slog.Logger) {
	ticker := time.NewTicker(sweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			n, err := st.DeleteExpiredCodes(ctx)
			if err != nil {
				log.Error("sweep expired codes", "err", err)
				continue
			}
			log.Info("swept expired codes", "deleted", n)
		}
	}
}

// sweepExpiredAuthorizations periodically revokes sessions whose last
// authenticated activity is older than their account's configured TTL.
func sweepExpiredAuthorizations(ctx context.Context, st *store.Store, log *slog.Logger) {
	ticker := time.NewTicker(sweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			revoked, err := st.SweepExpiredAuthorizations(ctx, store.ExpiredAuthorizationSweepBatch)
			if err != nil {
				log.Error("sweep expired authorizations", "deleted", len(revoked), "err", err)
				continue
			}
			log.Info("swept expired authorizations", "deleted", len(revoked))
		}
	}
}

// sweepNeverBoundAuthKeys periodically removes keys that have never been bound
// to an account and have no live pending login, when both retention windows are
// positive. Each tick also deletes expired temporary keys regardless of those
// windows. Deletion happens on the next tick after expiry, so a temporary key's
// material can remain up to sweepInterval past its expires_at; reads stop
// resolving the key at expires_at either way.
func sweepNeverBoundAuthKeys(ctx context.Context, st *store.Store, idleWindow, maxAge, pendingLifetime time.Duration, log *slog.Logger) {
	ticker := time.NewTicker(sweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sweepAuthKeysOnce(ctx, st, idleWindow, maxAge, pendingLifetime, log)
		}
	}
}

// sweepAuthKeysOnce runs one tick of the auth-key sweep. The never-bound pass
// runs only when both retention windows are positive; the expired temporary key
// pass runs on every tick regardless of those windows.
func sweepAuthKeysOnce(ctx context.Context, st *store.Store, idleWindow, maxAge, pendingLifetime time.Duration, log *slog.Logger) {
	if idleWindow > 0 && maxAge > 0 {
		deleted, err := st.SweepNeverBoundAuthKeys(ctx, idleWindow, maxAge, pendingLifetime, store.NeverBoundAuthKeySweepBatch)
		if err != nil {
			log.Error("sweep never-bound auth keys", "deleted", deleted, "err", err)
		} else {
			log.Info("swept never-bound auth keys", "deleted", deleted)
		}
	}
	expired, err := st.SweepExpiredTemporaryAuthKeys(ctx, store.TemporaryAuthKeySweepBatch)
	if err != nil {
		log.Error("sweep expired temporary auth keys", "deleted", expired, "err", err)
		return
	}
	log.Info("swept expired temporary auth keys", "deleted", expired)
}

// sweepExpiredUploadParts periodically deletes unassembled upload parts older
// than ttl until ctx is canceled.
//
// The interval is derived from the TTL rather than being a constant: this sweep
// is what bounds worst-case retained bytes, and an interval no greater than a
// quarter of the TTL keeps the overshoot past expiry small relative to the
// window itself.
func sweepExpiredUploadParts(ctx context.Context, st *store.Store, ttl time.Duration, log *slog.Logger) {
	// Floored at a second: NewTicker panics on a non-positive interval, and the
	// config only rejects a non-positive TTL, so a tiny-but-valid TTL would
	// otherwise crash the server at boot rather than sweep aggressively.
	ticker := time.NewTicker(max(ttl/4, time.Second))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// One sweep is as many bounded passes as it takes: the batch bounds
			// each statement, not how much a tick may retire, so a backlog left
			// by a long outage clears here rather than one batch per tick.
			n, err := st.SweepExpiredUploadParts(ctx, time.Now().Add(-ttl), store.ExpiredPartSweepBatch)
			if err != nil {
				log.Error("sweep expired upload parts", "deleted", n, "err", err)
				continue
			}
			log.Info("swept expired upload parts", "deleted", n)
		}
	}
}

// sweepExpiredChatReadReceipts periodically removes only expired derived
// receipt rows. Store performs each delete in bounded batches and drains the
// expired backlog before the next tick.
func sweepExpiredChatReadReceipts(ctx context.Context, st *store.Store, log *slog.Logger) {
	ticker := time.NewTicker(sweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			n, err := st.SweepExpiredChatReadReceipts(ctx)
			if err != nil {
				log.Error("sweep expired chat read receipts", "deleted", n, "err", err)
				continue
			}
			log.Info("swept expired chat read receipts", "deleted", n)
		}
	}
}

// reclaimOrphanedPartBytes periodically walks the parts prefix and reclaims
// objects no row names, older than the part TTL plus a margin. It is the
// mechanism that bounds the MAIN-341 crash window: a row committed and its
// bytes lost, or a best-effort cleanup that dropped rows and failed on
// objects. Without it those bytes are permanent, uncapped, and on a
// deployment with no backup.
//
// The interval matches the row-driven sweep's: the two passes complement
// each other (rows vs objects) and share the same cadence, so an operator
// tuning one tunes both.
func reclaimOrphanedPartBytes(ctx context.Context, st *store.Store, ttl time.Duration, log *slog.Logger) {
	ticker := time.NewTicker(max(ttl/4, time.Second))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			margin := store.PartOrphanMargin(ttl)
			cutoff := time.Now().Add(-(ttl + margin))
			res, err := st.ReclaimOrphanedPartBytes(ctx, cutoff, ttl)
			if err != nil {
				log.Error("reclaim orphaned part bytes", "objects", res.Objects, "bytes", res.Bytes, "err", err)
				continue
			}
			if res.Objects > 0 {
				log.Info("reclaimed orphaned part bytes", "objects", res.Objects, "bytes", res.Bytes)
			}
		}
	}
}

// reportMediaErasureCandidates periodically counts what a media erase could
// reclaim and what is holding the rest back, until ctx is canceled.
//
// It is named a report rather than a sweep because it removes nothing: no row,
// no blob, no quota. The eraser is a later stage of M17 and lands with its own
// human decision to enable destruction; this pass exists so an operator can see
// the size of the reclaim before anything is allowed to perform it, and it is
// safe to leave running indefinitely.
//
// It logs aggregates and never a file's access hash. That value is the
// unguessable half of a download credential, so it must not reach log
// aggregation for every file a report names — which is why store's candidate
// type does not carry it at all rather than this line choosing not to print it.
//
// Off unless an operator sets an interval, and that default is why: the
// reference predicate is a SubPlan the planner cannot lift into a semi-join,
// and past roughly 300k media messages it stops being hashable and runs once
// per files row. See MediaErasureReportInterval for the measurement. An index
// on messages (file_id) is what makes it cheap, and that belongs with the
// ticket that decides how often a reclaim runs — it buys a write on every send,
// which is not a cost a report should be quietly incurring.
func reportMediaErasureCandidates(ctx context.Context, st *store.Store, minAge, tempMinAge, interval time.Duration, log *slog.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// The cutoff is read per pass, not per batch: what a report holds
			// back is decided once, at its start, the same way a sweep's is.
			now := time.Now()
			olderThan := now.Add(-minAge)
			tempOlderThan := now.Add(-tempMinAge)
			c, err := st.MediaErasureSummary(ctx, olderThan, store.ErasureScanBatch)
			if err != nil {
				log.Error("media erasure report", "err", err)
			}
			b, blobErr := st.BlobErasureSummary(ctx, tempOlderThan)
			if blobErr != nil {
				log.Error("blob erasure report", "err", blobErr)
			}
			if err != nil || blobErr != nil {
				continue
			}
			log.Info("media erasure candidates",
				"scanned", c.Scanned,
				"unreferenced", c.Unreferenced,
				"unreferenced_bytes", c.UnreferencedBytes,
				"unassembled", c.Unassembled,
				"unassembled_bytes", c.UnassembledBytes,
				"skipped_message_ref", c.SkippedMessageRef,
				"skipped_channel_ref", c.SkippedChannelRef,
				"skipped_gallery_ref", c.SkippedGalleryRef,
				"skipped_chat_ref", c.SkippedChatRef,
				"skipped_too_new", c.SkippedTooNew,
				"blob_orphans", b.Orphans,
				"blob_orphan_bytes", b.OrphanBytes,
				"abandoned_temp", b.AbandonedTemps,
				"abandoned_temp_bytes", b.AbandonedTempBytes,
				"blob_accounted", b.Accounted,
				"blob_above_snapshot", b.AboveSnapshot,
				"blob_temp_in_flight", b.TempsInFlight,
				"blob_unexplained", b.Unexplained,
				"blob_unexplained_bytes", b.UnexplainedBytes)
			for _, p := range b.UnexplainedPaths {
				log.Warn("path under the assembled blob tree the layout does not explain", "path", p)
			}
		}
	}
}

// reportBlobDisk periodically classifies what is on the blob store against what
// the database accounts for, until ctx is canceled.
//
// A report, not a sweep: it removes nothing, and the pass it runs takes no lock
// and opens no transaction, so it is safe to leave running on a live server.
// The unaccounted bytes it finds are the completion mechanism a later stage
// needs — an eraser deletes a files row and unlinks afterwards, so a crash
// between the two leaves bytes nothing else will ever name — and an operator
// wants to see the size of that before anything is enabled to act on it.
//
// Paths the blob layout does not explain are logged one by one, at warn, and
// deliberately not counted alongside the reclaimable classes. Something is
// under the blob root that this server did not put there; that is a question
// for a person, and a pass that guessed at it would be how an unrelated file
// gets destroyed. Upload parts, the layout's other keyspace, are reported as
// their own class and never as unexplained.
func reportBlobDisk(ctx context.Context, blobs blob.Store, st *store.Store, tempMinAge, interval time.Duration, log *slog.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// The cutoff is read per pass, the same way a sweep's is: what a
			// report holds back is decided once, at its start.
			rep, err := blobscan.ScanStore(ctx, blobs, st, time.Now().Add(-tempMinAge))
			if err != nil {
				log.Error("blob disk report", "err", err)
				continue
			}
			log.Info("blob disk classification",
				"through_file_id", rep.Through,
				"walked", rep.Walked,
				"orphans", rep.Orphans.Count,
				"orphan_bytes", rep.Orphans.Bytes,
				"abandoned_temp", rep.Temps.Count,
				"abandoned_temp_bytes", rep.Temps.Bytes,
				"upload_parts", rep.Parts.Count,
				"upload_part_bytes", rep.Parts.Bytes,
				"unexplained", rep.Unexplained.Count,
				"unexplained_bytes", rep.Unexplained.Bytes,
				"accounted", rep.Accounted,
				"above_snapshot", rep.AboveSnapshot,
				"temp_in_flight", rep.TempsInFlight)
			for _, p := range rep.Unexplained.Paths {
				log.Warn("path under the blob root the layout does not explain", "path", p.Key, "bytes", p.Size)
			}
		}
	}
}

// sweepMediaErasure periodically reclaims the media nothing live references,
// until ctx is canceled. It is the one pass in this process that destroys user
// data, and the blob volume it unlinks from has no backup and no restore path.
//
// Two things keep that from being a default. The pass does not run at all
// unless an operator configures an interval, and even then it removes nothing
// unless they separately set TG_MEDIA_ERASURE_DESTRUCTIVE: the reporting branch
// runs the same read-only summary the candidate report runs and logs what a
// destructive pass would have freed. Enabling destruction on a real deployment
// is a decision made against that report, not a flag flipped at install.
//
// The interval is drawn fresh from the configured range before every wait,
// never a ticker. A fixed period is what makes another account's deletion
// observable to the uploader at a known time: usage is summed off the files
// table, so an uploader sitting at their quota learns that a recipient deleted
// their copy by retrying an upload, and on a fixed tick they learn when to
// within a second. The draw does not remove that channel — nothing can, short
// of not freeing quota — it blunts it to "eventually".
//
// It logs aggregates and never a file's access hash, which is the unguessable
// half of a download credential; the store's counts carry no file id and no
// hash at all, so there is nothing here to choose not to print.
func sweepMediaErasure(ctx context.Context, st *store.Store, cfg config.Config, log *slog.Logger) {
	for {
		// The wait comes first, so a restart loop cannot turn into a burst of
		// passes and so the first pass after a deploy is not synchronised
		// across replicas.
		wait := cfg.MediaErasureIntervalMin +
			rand.N(cfg.MediaErasureIntervalMax-cfg.MediaErasureIntervalMin) //nolint:gosec // scheduling jitter, not a secret
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}

		sweepMediaErasurePass(ctx, st, cfg, log)
	}
}

// sweepMediaErasurePass runs one reporting or destructive pass. Keeping the
// deployment decision at this command boundary makes it testable without
// waiting on the background interval and keeps the off-switch ahead of every
// operation that can unlink bytes.
func sweepMediaErasurePass(ctx context.Context, st *store.Store, cfg config.Config, log *slog.Logger) {
	// The cutoff is read per pass, not per batch: what one sweep reclaims is
	// decided once at its start, the same rule the upload-part sweep keeps.
	now := time.Now()
	olderThan := now.Add(-cfg.MediaErasureMinAge)
	tempOlderThan := now.Add(-cfg.BlobScanTempMinAge)
	if !cfg.MediaErasureDestructive {
		c, err := st.MediaErasureSummary(ctx, olderThan, store.ErasureScanBatch)
		if err != nil {
			log.Error("media erasure sweep report", "err", err)
		}
		b, blobErr := st.BlobErasureSummary(ctx, tempOlderThan)
		if blobErr != nil {
			log.Error("blob erasure sweep report", "err", blobErr)
		}
		if err != nil || blobErr != nil {
			return
		}
		log.Info("media erasure sweep (reporting; destruction disabled)",
			"scanned", c.Scanned,
			"would_erase", c.Unreferenced,
			"would_free_bytes", c.UnreferencedBytes,
			"would_erase_unassembled", c.Unassembled,
			"would_free_unassembled_bytes", c.UnassembledBytes,
			"skipped_message_ref", c.SkippedMessageRef,
			"skipped_channel_ref", c.SkippedChannelRef,
			"skipped_gallery_ref", c.SkippedGalleryRef,
			"skipped_chat_ref", c.SkippedChatRef,
			"skipped_too_new", c.SkippedTooNew,
			"would_erase_blob_orphans", b.Orphans,
			"would_free_blob_orphan_bytes", b.OrphanBytes,
			"would_erase_abandoned_temp", b.AbandonedTemps,
			"would_free_abandoned_temp_bytes", b.AbandonedTempBytes,
			"blob_accounted", b.Accounted,
			"blob_above_snapshot", b.AboveSnapshot,
			"blob_temp_in_flight", b.TempsInFlight,
			"blob_unexplained", b.Unexplained,
			"blob_unexplained_bytes", b.UnexplainedBytes)
		for _, p := range b.UnexplainedPaths {
			log.Warn("path under the assembled blob tree the layout does not explain", "path", p)
		}
		return
	}

	c, err := st.SweepMediaErasure(ctx, olderThan, store.ErasureScanBatch)
	// The blob sweep uses tempOlderThan only for temporary mtime; its row
	// deletion receives the media cutoff independently.
	b, blobErr := st.SweepBlobErasure(ctx, tempOlderThan, olderThan)
	// Logged before the error is handled rather than after: a sweep that
	// failed part way through has still committed everything it erased, and
	// the operator-facing question after a failure is how much went.
	log.Info("media erasure sweep",
		"considered", c.Considered,
		"erased", c.Erased,
		"erased_bytes", c.ErasedBytes,
		"contended", c.Contended,
		"retained", c.Retained,
		"unlink_failed", c.UnlinkFailed,
		"unassembled_considered", c.UnassembledConsidered,
		"unassembled_erased", c.UnassembledErased,
		"unassembled_erased_bytes", c.UnassembledErasedBytes,
		"unassembled_contended", c.UnassembledContended,
		"unassembled_retained", c.UnassembledRetained,
		"unassembled_unlink_failed", c.UnassembledUnlinkFailed,
		"blob_orphan_considered", b.OrphanConsidered,
		"blob_orphan_unlink_attempts", b.OrphanUnlinkAttempts,
		"blob_orphan_unlink_attempted_bytes", b.OrphanUnlinkAttemptedBytes,
		"blob_orphan_retained", b.OrphanRetained,
		"blob_orphan_unlink_failed", b.OrphanUnlinkFailed,
		"temp_considered", b.TempConsidered,
		"temp_unlink_attempts", b.TempUnlinkAttempts,
		"temp_unlink_attempted_bytes", b.TempUnlinkAttemptedBytes,
		"temp_in_flight", b.TempInFlight,
		"temp_contended", b.TempContended,
		"temp_retained", b.TempRetained,
		"temp_unlink_failed", b.TempUnlinkFailed,
		"above_snapshot", b.AboveSnapshot,
		"unexplained", b.Unexplained,
		"unexplained_bytes", b.UnexplainedBytes)
	if err != nil {
		log.Error("media erasure sweep", "err", err)
	}
	if blobErr != nil {
		log.Error("blob erasure sweep", "err", blobErr)
	}
	for _, p := range b.UnexplainedPaths {
		log.Warn("path under the assembled blob tree the layout does not explain", "path", p)
	}
}

// sweepExpiredRateLimits periodically deletes expired rate-limit counters and
// concurrent-limit leases. Rate-limit rows are only created by the limiter,
// not on every request; leases are reclaimed here after their owners disappear.
func sweepExpiredRateLimits(ctx context.Context, st *store.Store, log *slog.Logger) {
	ticker := time.NewTicker(sweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			n, err := st.SweepExpiredRateLimits(ctx)
			if err != nil {
				log.Error("sweep expired server limits", "err", err)
				continue
			}
			log.Info("swept expired server limits", "deleted", n)
		}
	}
}

// sweepExpiredSendCodeIPLimits periodically deletes per-IP sendCode rows past
// their deadline. A network that keeps calling prunes its own rows on write;
// this is what clears the ones that go quiet, and it is what holds retention of
// the network-to-number rows to the limit window rather than forever.
func sweepExpiredSendCodeIPLimits(ctx context.Context, st *store.Store, log *slog.Logger) {
	ticker := time.NewTicker(sweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			n, err := st.SweepExpiredSendCodeIPLimits(ctx)
			if err != nil {
				log.Error("sweep expired send code ip limits", "err", err)
				continue
			}
			log.Info("swept expired send code ip limits", "deleted", n)
		}
	}
}

// sweepExpiredSignInFailLimits periodically deletes per-IP signIn-failure rows
// past their deadline. Unlike sendCode IP limits there is no prune-on-write
// (signIn is not idempotent), so the sweep is the sole cleanup path.
func sweepExpiredSignInFailLimits(ctx context.Context, st *store.Store, log *slog.Logger) {
	ticker := time.NewTicker(sweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			n, err := st.SweepExpiredSignInFailCalls(ctx)
			if err != nil {
				log.Error("sweep expired sign in fail limits", "err", err)
				continue
			}
			log.Info("swept expired sign in fail limits", "deleted", n)
		}
	}
}

// sweepExpiredAdminSessions periodically deletes admin session rows whose
// absolute expiry deadline has passed. This is what bounds the admin_sessions
// table: sessions are only created by the login handler and only deleted by
// this sweep.
func sweepExpiredAdminSessions(ctx context.Context, st *store.Store, log *slog.Logger) {
	ticker := time.NewTicker(sweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			n, err := st.SweepExpiredAdminSessions(ctx)
			if err != nil {
				log.Error("sweep expired admin sessions", "err", err)
				continue
			}
			log.Info("swept expired admin sessions", "deleted", n)
		}
	}
}

// sweepExpiredUserStickerSetReports purges dismissed or actioned reports after
// their 180-day retention window. The store deletes in bounded batches.
func sweepExpiredUserStickerSetReports(ctx context.Context, st *store.Store, log *slog.Logger) {
	ticker := time.NewTicker(sweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			deleted, err := st.SweepExpiredUserStickerSetReports(ctx)
			if err != nil {
				log.Error("sweep expired user sticker-set reports", "deleted", deleted, "err", err)
				continue
			}
			log.Info("swept expired user sticker-set reports", "deleted", deleted)
		}
	}
}

// sweepExpiredSRPChallenges periodically deletes expired two-factor login
// challenges so abandoned logins do not retain encrypted secrets indefinitely.
func sweepExpiredSRPChallenges(ctx context.Context, st *store.Store, log *slog.Logger) {
	ticker := time.NewTicker(sweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			n, err := st.SweepExpiredSRPChallenges(ctx)
			if err != nil {
				log.Error("sweep expired SRP challenges", "err", err)
				continue
			}
			log.Info("swept expired SRP challenges", "deleted", n)
		}
	}
}

// sweepExpiredHistoryMessages deletes stamped message copies and channel posts
// in bounded transactions. The row stamps are the resume point, so a process
// restart simply discovers any remaining expired rows on its next interval.
func sweepExpiredHistoryMessages(ctx context.Context, st *store.Store, log *slog.Logger) {
	ticker := time.NewTicker(sweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			var copies, channelPosts int
			for {
				deleted, more, err := st.SweepExpiredMessageCopies(ctx, store.HistoryTTLSweepBatchSize)
				if err != nil {
					if ctx.Err() == nil {
						log.Error("sweep expired message copies", "deleted", copies, "err", err)
					}
					break
				}
				copies += deleted
				if !more {
					break
				}
			}
			for {
				deleted, more, err := st.SweepExpiredChannelPosts(ctx, store.HistoryTTLSweepBatchSize)
				if err != nil {
					if ctx.Err() == nil {
						log.Error("sweep expired channel posts", "deleted", channelPosts, "err", err)
					}
					break
				}
				channelPosts += deleted
				if !more {
					break
				}
			}
			if ctx.Err() != nil {
				return
			}
			if copies > 0 || channelPosts > 0 {
				log.Info("swept expired history", "message_copies", copies, "channel_posts", channelPosts)
			}
		}
	}
}

// sweepDeletedChannelPosts drains resumable batches of already-inaccessible
// channel posts. Each batch commits its cursor, so shutdown or a failed
// transaction resumes safely on the next process start.
func sweepDeletedChannelPosts(ctx context.Context, st *store.Store, log *slog.Logger) {
	ticker := time.NewTicker(sweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			var total int
			for {
				n, worked, err := st.SweepDeletedChannelPosts(ctx)
				if err != nil {
					if ctx.Err() == nil {
						log.Error("sweep deleted channel posts", "tombstoned", total, "err", err)
					}
					break
				}
				total += n
				if !worked {
					if total > 0 {
						log.Info("swept deleted channel posts", "tombstoned", total)
					}
					break
				}
			}
		}
	}
}
