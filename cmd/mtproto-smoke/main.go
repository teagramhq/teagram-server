package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"time"

	"github.com/coder/websocket"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/mtproxy"
	"github.com/gotd/td/mtproxy/obfuscator"
	"github.com/gotd/td/proto/codec"
	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/transport"

	"github.com/teagramhq/teagram-server/internal/clientrun"
	"github.com/teagramhq/teagram-server/internal/discovery"
)

const (
	liveMTProtoEndpoint   = "100.124.236.66:2443"
	liveDiscoveryURL      = "https://teagram.tailaa4918.ts.net/.well-known/teagramd/client"
	maxDiscoveryBodyBytes = 16 * 1024
	discoveryTimeout      = 10 * time.Second
	dialTimeout           = 10 * time.Second
	exchangeTimeout       = 15 * time.Second
	probeTimeout          = 30 * time.Second
	profilePhotoTimeout   = 2 * time.Minute
	tempKeyLifetime       = 60
	maxSmokeCredential    = 1024
)

var smokeUsernamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{1,31}$`)

type serverIdentity struct {
	dcID      int
	port      int
	publicKey *rsa.PublicKey
}

func main() {
	endpoint := flag.String("endpoint", liveMTProtoEndpoint, "MTProto host:port to probe")
	websocketEndpoint := flag.String("websocket-endpoint", "", "call help.getAppConfig through this MTProto WebSocket URL")
	websocketOrigin := flag.String("websocket-origin", "", "Origin header required by the MTProto WebSocket listener")
	discoveryURL := flag.String("discovery-url", liveDiscoveryURL, "HTTPS client discovery URL")
	discoveryFile := flag.String("discovery-file", "", "read client discovery JSON from a local file")
	usernameFile := flag.String("username-file", "", "sign in using the username in this protected file")
	passwordFile := flag.String("password-file", "", "sign in using the password in this protected file")
	mediaUploadFile := flag.String("media-upload-file", "", "upload a document after sign-in and save its reference to --media-manifest-file")
	mediaDownloadFile := flag.String("media-download-file", "", "download the document in --media-manifest-file after sign-in")
	mediaPhotoUploadFile := flag.String("media-photo-upload-file", "", "send an uploaded JPEG photo after sign-in")
	mediaPhotoRequireThumbnails := flag.Bool("media-photo-require-thumbnails", false, "require m and stripped thumbnails in the uploaded photo response")
	mediaPhotoStartGateFile := flag.String("media-photo-start-gate-file", "", "wait for this file before sending the uploaded photo")
	profilePhotoUploadFile := flag.String("profile-photo-upload-file", "", "upload a profile photo after sign-in")
	profilePhotoStartGateFile := flag.String("profile-photo-start-gate-file", "", "wait for this file before submitting the profile photo RPC")
	mediaManifestFile := flag.String("media-manifest-file", "", "read or write the protected media reference used by a cutover smoke")
	expectedInviteQuota := flag.Int("expect-user-invite-quota", -1, "require help.getAppConfig to advertise the given invite quota")
	expectedRegistrationMode := flag.String("expect-registration-mode", "", "require help.getAppConfig to advertise the given registration mode")
	flag.Parse()
	quotaExpectationSet := false
	registrationModeExpectationSet := false
	endpointSet := false
	flag.Visit(func(value *flag.Flag) {
		switch value.Name {
		case "expect-user-invite-quota":
			quotaExpectationSet = true
		case "expect-registration-mode":
			registrationModeExpectationSet = true
		case "endpoint":
			endpointSet = true
		}
	})
	if quotaExpectationSet && *expectedInviteQuota < 0 {
		log.Fatal("expected user invite quota must be non-negative")
	}
	if registrationModeExpectationSet && *expectedRegistrationMode != "closed" &&
		*expectedRegistrationMode != "invite" && *expectedRegistrationMode != "open" {
		log.Fatal("expected registration mode must be closed, invite, or open")
	}
	if *websocketEndpoint != "" {
		if endpointSet {
			log.Fatal("--endpoint cannot be used with --websocket-endpoint")
		}
		if !quotaExpectationSet && !registrationModeExpectationSet {
			log.Fatal("--websocket-endpoint requires an app-config expectation")
		}
		if *websocketOrigin == "" {
			log.Fatal("--websocket-origin is required with --websocket-endpoint")
		}
		if *usernameFile != "" || *passwordFile != "" || *mediaUploadFile != "" || *mediaDownloadFile != "" ||
			*mediaPhotoUploadFile != "" || *mediaPhotoRequireThumbnails || *mediaPhotoStartGateFile != "" || *profilePhotoUploadFile != "" ||
			*profilePhotoStartGateFile != "" || *mediaManifestFile != "" {
			log.Fatal("--websocket-endpoint cannot be used with credential or media smoke options")
		}
	} else if *websocketOrigin != "" {
		log.Fatal("--websocket-origin requires --websocket-endpoint")
	}
	if flag.NArg() != 0 {
		log.Fatal("unexpected arguments")
	}
	if (*usernameFile == "") != (*passwordFile == "") {
		log.Fatal("--username-file and --password-file must be used together")
	}
	if (*mediaUploadFile != "" && *mediaDownloadFile != "") ||
		((*mediaUploadFile != "" || *mediaDownloadFile != "") != (*mediaManifestFile != "")) {
		log.Fatal("use exactly one of --media-upload-file or --media-download-file with --media-manifest-file")
	}
	if *mediaPhotoUploadFile != "" && (*mediaUploadFile != "" || *mediaDownloadFile != "" ||
		*mediaManifestFile != "" || *profilePhotoUploadFile != "") {
		log.Fatal("--media-photo-upload-file cannot be combined with other media upload smoke options")
	}
	if *profilePhotoUploadFile != "" && (*mediaUploadFile != "" || *mediaDownloadFile != "" || *mediaManifestFile != "") {
		log.Fatal("--profile-photo-upload-file cannot be combined with media manifest smoke options")
	}
	if *mediaPhotoStartGateFile != "" && *mediaPhotoUploadFile == "" {
		log.Fatal("--media-photo-start-gate-file requires --media-photo-upload-file")
	}
	if *mediaPhotoRequireThumbnails && *mediaPhotoUploadFile == "" {
		log.Fatal("--media-photo-require-thumbnails requires --media-photo-upload-file")
	}
	if *profilePhotoStartGateFile != "" && *profilePhotoUploadFile == "" {
		log.Fatal("--profile-photo-start-gate-file requires --profile-photo-upload-file")
	}
	if *usernameFile != "" && (*discoveryFile == "" || quotaExpectationSet || registrationModeExpectationSet) {
		log.Fatal("credential sign-in requires --discovery-file and cannot use app-config expectations")
	}
	if (*mediaUploadFile != "" || *mediaDownloadFile != "" || *mediaPhotoUploadFile != "" ||
		*profilePhotoUploadFile != "") && *usernameFile == "" {
		log.Fatal("upload smoke requires --username-file and --password-file")
	}
	if err := run(*endpoint, *websocketEndpoint, *websocketOrigin, *discoveryURL, *discoveryFile,
		*expectedInviteQuota, *expectedRegistrationMode,
		*usernameFile, *passwordFile, *mediaUploadFile, *mediaDownloadFile, *mediaPhotoUploadFile,
		*mediaPhotoStartGateFile, *mediaPhotoRequireThumbnails, *profilePhotoUploadFile,
		*profilePhotoStartGateFile, *mediaManifestFile); err != nil {
		log.Fatal(err)
	}
}

func run(endpoint, websocketEndpoint, websocketOrigin, discoveryURL, discoveryFile string,
	expectedInviteQuota int, expectedRegistrationMode string,
	usernameFile, passwordFile, mediaUploadFile, mediaDownloadFile, mediaPhotoUploadFile,
	mediaPhotoStartGateFile string, mediaPhotoRequireThumbnails bool,
	profilePhotoUploadFile, profilePhotoStartGateFile, mediaManifestFile string) error {
	if expectedInviteQuota < -1 {
		return errors.New("expected user invite quota must be non-negative")
	}
	timeout := probeTimeout
	if profilePhotoUploadFile != "" || mediaPhotoUploadFile != "" {
		timeout = profilePhotoTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if usernameFile != "" {
		var action func(context.Context, *telegram.Client, *tg.User) error
		switch {
		case mediaUploadFile != "":
			action = func(ctx context.Context, client *telegram.Client, _ *tg.User) error {
				return uploadMediaSmoke(ctx, client.API(), mediaUploadFile, mediaManifestFile)
			}
		case mediaDownloadFile != "":
			action = func(ctx context.Context, client *telegram.Client, _ *tg.User) error {
				return downloadMediaSmoke(ctx, client.API(), mediaManifestFile, mediaDownloadFile)
			}
		case mediaPhotoUploadFile != "":
			action = func(ctx context.Context, client *telegram.Client, _ *tg.User) error {
				return uploadMediaPhotoSmoke(ctx, client.API(), mediaPhotoUploadFile, mediaPhotoStartGateFile, mediaPhotoRequireThumbnails)
			}
		case profilePhotoUploadFile != "":
			action = func(ctx context.Context, client *telegram.Client, user *tg.User) error {
				return uploadProfilePhotoSmoke(ctx, client.API(), user.Username, profilePhotoUploadFile, profilePhotoStartGateFile)
			}
		}
		if err := probeSignInFile(ctx, endpoint, discoveryFile, usernameFile, passwordFile, action); err != nil {
			return fmt.Errorf("MTProto username/password sign-in on %s failed: %w", endpoint, err)
		}
		result := "MTProto username/password sign-in passed"
		if mediaPhotoUploadFile != "" {
			result = "MTProto media photo upload passed"
		} else if profilePhotoUploadFile != "" {
			result = "MTProto profile photo upload passed"
		}
		if _, err := fmt.Printf("%s on %s\n", result, endpoint); err != nil {
			return fmt.Errorf("write sign-in smoke result: %w", err)
		}
		return nil
	}

	client := &http.Client{
		Timeout: discoveryTimeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	if expectedInviteQuota >= 0 || expectedRegistrationMode != "" {
		appConfigEndpoint := endpoint
		var settings inviteAppConfig
		var err error
		if websocketEndpoint != "" {
			appConfigEndpoint = websocketEndpoint
			settings, err = probeWebsocketAppConfig(ctx, websocketEndpoint, websocketOrigin,
				discoveryURL, discoveryFile, client)
		} else {
			settings, err = probeAppConfig(ctx, endpoint, discoveryURL, discoveryFile, client)
		}
		if err != nil {
			return fmt.Errorf("MTProto app-config smoke on %s: %w", appConfigEndpoint, err)
		}
		if err := validateAppConfig(settings, expectedRegistrationMode, expectedInviteQuota); err != nil {
			return err
		}
		if _, err := fmt.Printf("help.getAppConfig passed on %s registration_mode=%s user_invites_enabled=%t user_invite_quota=%d\n",
			appConfigEndpoint, settings.registrationMode, settings.userInvitesEnabled, settings.userInviteQuota); err != nil {
			return fmt.Errorf("write app-config smoke result: %w", err)
		}
		return nil
	}
	var err error
	if discoveryFile != "" {
		err = probeFile(ctx, endpoint, discoveryFile)
	} else {
		err = probe(ctx, endpoint, discoveryURL, client)
	}
	if err != nil {
		return fmt.Errorf("MTProto smoke on %s: %w", endpoint, err)
	}
	if _, err := fmt.Printf("MTProto auth-key exchange passed on %s\n", endpoint); err != nil {
		return fmt.Errorf("write smoke result: %w", err)
	}
	return nil
}

type inviteAppConfig struct {
	registrationMode   string
	userInvitesEnabled bool
	userInviteQuota    int
}

func probeAppConfig(ctx context.Context, endpoint, discoveryURL, discoveryFile string, httpClient *http.Client) (inviteAppConfig, error) {
	if err := discovery.ValidateEndpoint(endpoint); err != nil {
		return inviteAppConfig{}, fmt.Errorf("validate target endpoint: %w", err)
	}
	identity, err := loadServerIdentity(ctx, discoveryURL, discoveryFile, httpClient)
	if err != nil {
		return inviteAppConfig{}, err
	}
	host, portText, err := net.SplitHostPort(endpoint)
	if err != nil {
		return inviteAppConfig{}, fmt.Errorf("split target endpoint: %w", err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		return inviteAppConfig{}, fmt.Errorf("parse target port: %w", err)
	}
	if port != identity.port {
		return inviteAppConfig{}, fmt.Errorf("target port %d does not match discovery port %d", port, identity.port)
	}

	client := telegram.NewClient(1, "hash", telegram.Options{
		DC:             identity.dcID,
		PublicKeys:     []telegram.PublicKey{{RSA: identity.publicKey}},
		SessionStorage: &session.StorageMemory{},
		DCList: dcs.List{Options: []tg.DCOption{{
			ID: identity.dcID, IPAddress: host, Port: port,
		}}},
		Resolver: dcs.Plain(dcs.PlainOptions{}),
	})
	return readAppConfig(ctx, client)
}

func probeWebsocketAppConfig(ctx context.Context, endpoint, origin, discoveryURL, discoveryFile string,
	httpClient *http.Client) (inviteAppConfig, error) {
	target, err := parseWebsocketTarget(endpoint, origin)
	if err != nil {
		return inviteAppConfig{}, err
	}
	identity, err := loadServerIdentity(ctx, discoveryURL, discoveryFile, httpClient)
	if err != nil {
		return inviteAppConfig{}, err
	}
	client := telegram.NewClient(1, "hash", telegram.Options{
		DC: identity.dcID,
		DCList: dcs.List{
			Options: []tg.DCOption{{ID: identity.dcID, IPAddress: target.host, Port: target.port}},
			Domains: map[int]string{identity.dcID: target.endpoint},
		},
		PublicKeys:     []telegram.PublicKey{{RSA: identity.publicKey}},
		SessionStorage: &session.StorageMemory{},
		Resolver: dcs.Websocket(dcs.WebsocketOptions{DialOptions: &websocket.DialOptions{
			HTTPHeader:   http.Header{"Origin": []string{origin}},
			Subprotocols: []string{"binary"},
		}}),
	})
	return readAppConfig(ctx, client)
}

func loadServerIdentity(ctx context.Context, discoveryURL, discoveryFile string,
	httpClient *http.Client) (serverIdentity, error) {
	if discoveryFile != "" {
		return readIdentityFile(discoveryFile)
	}
	return fetchIdentity(ctx, discoveryURL, httpClient)
}

func readAppConfig(ctx context.Context, client *telegram.Client) (inviteAppConfig, error) {
	var settings inviteAppConfig
	if err := clientrun.Run(ctx, client, func(ctx context.Context) error {
		appConfig, err := client.API().HelpGetAppConfig(ctx, 0)
		if err != nil {
			return fmt.Errorf("help.getAppConfig: %w", err)
		}
		settings, err = parseInviteAppConfig(appConfig)
		return err
	}); err != nil {
		return inviteAppConfig{}, err
	}
	return settings, nil
}

type websocketTarget struct {
	endpoint string
	host     string
	port     int
}

func parseWebsocketTarget(endpoint, origin string) (websocketTarget, error) {
	parsed, err := url.Parse(endpoint)
	if err != nil || (parsed.Scheme != "ws" && parsed.Scheme != "wss") ||
		parsed.Hostname() == "" || parsed.User != nil || parsed.Path != "/apiws" ||
		parsed.RawQuery != "" || parsed.Fragment != "" {
		return websocketTarget{}, errors.New("MTProto WebSocket endpoint must be ws(s)://host:port/apiws")
	}
	port := 80
	if parsed.Scheme == "wss" {
		port = 443
	}
	if portText := parsed.Port(); portText != "" {
		port, err = strconv.Atoi(portText)
		if err != nil || port < 1 || port > 65535 {
			return websocketTarget{}, errors.New("MTProto WebSocket endpoint has an invalid port")
		}
	}
	originURL, err := url.Parse(origin)
	if err != nil || (originURL.Scheme != "http" && originURL.Scheme != "https") ||
		originURL.Hostname() == "" || originURL.User != nil ||
		(originURL.Path != "" && originURL.Path != "/") || originURL.RawQuery != "" || originURL.Fragment != "" {
		return websocketTarget{}, errors.New("MTProto WebSocket origin must be an HTTP(S) origin")
	}
	return websocketTarget{endpoint: parsed.String(), host: parsed.Hostname(), port: port}, nil
}

func validateAppConfig(settings inviteAppConfig, expectedRegistrationMode string, expectedInviteQuota int) error {
	if expectedRegistrationMode != "" && settings.registrationMode != expectedRegistrationMode {
		return fmt.Errorf("help.getAppConfig registration_mode=%q; want %q",
			settings.registrationMode, expectedRegistrationMode)
	}
	if expectedInviteQuota >= 0 && (settings.registrationMode != "invite" ||
		!settings.userInvitesEnabled || settings.userInviteQuota != expectedInviteQuota) {
		return fmt.Errorf("help.getAppConfig registration_mode=%q user_invites_enabled=%t user_invite_quota=%d; want invite, true, %d",
			settings.registrationMode, settings.userInvitesEnabled, settings.userInviteQuota, expectedInviteQuota)
	}
	return nil
}

func parseInviteAppConfig(appConfig tg.HelpAppConfigClass) (inviteAppConfig, error) {
	full, ok := appConfig.(*tg.HelpAppConfig)
	if !ok {
		return inviteAppConfig{}, fmt.Errorf("help.getAppConfig response is %T, want *tg.HelpAppConfig", appConfig)
	}
	values, ok := full.Config.(*tg.JSONObject)
	if !ok {
		return inviteAppConfig{}, fmt.Errorf("help.getAppConfig config is %T, want *tg.JSONObject", full.Config)
	}
	var settings inviteAppConfig
	var gotMode, gotEnabled, gotQuota bool
	for _, value := range values.Value {
		switch value.Key {
		case "registration_mode":
			item, ok := value.Value.(*tg.JSONString)
			if !ok {
				return inviteAppConfig{}, errors.New("help.getAppConfig registration_mode is not a string")
			}
			settings.registrationMode = item.Value
			gotMode = true
		case "user_invites_enabled":
			item, ok := value.Value.(*tg.JSONBool)
			if !ok {
				return inviteAppConfig{}, errors.New("help.getAppConfig user_invites_enabled is not a boolean")
			}
			settings.userInvitesEnabled = item.Value
			gotEnabled = true
		case "user_invite_quota":
			item, ok := value.Value.(*tg.JSONNumber)
			maxInt := float64(int(^uint(0) >> 1))
			if !ok || math.Trunc(item.Value) != item.Value || item.Value < 0 ||
				item.Value > maxInt || (strconv.IntSize == 64 && item.Value == maxInt) {
				return inviteAppConfig{}, errors.New("help.getAppConfig user_invite_quota is not a non-negative integer")
			}
			settings.userInviteQuota = int(item.Value)
			gotQuota = true
		}
	}
	if !gotMode || !gotEnabled || !gotQuota {
		return inviteAppConfig{}, errors.New("help.getAppConfig omitted user invite settings")
	}
	return settings, nil
}

func probe(ctx context.Context, endpoint, discoveryURL string, client *http.Client) error {
	if err := discovery.ValidateEndpoint(endpoint); err != nil {
		return fmt.Errorf("validate target endpoint: %w", err)
	}
	identity, err := fetchIdentity(ctx, discoveryURL, client)
	if err != nil {
		return err
	}
	return probeIdentity(ctx, endpoint, identity)
}

func probeFile(ctx context.Context, endpoint, path string) error {
	if err := discovery.ValidateEndpoint(endpoint); err != nil {
		return fmt.Errorf("validate target endpoint: %w", err)
	}
	identity, err := readIdentityFile(path)
	if err != nil {
		return err
	}
	return probeIdentity(ctx, endpoint, identity)
}

func readIdentityFile(path string) (identity serverIdentity, returnErr error) {
	file, err := os.Open(path) // #nosec G304 -- the operator selects a local discovery file; its contents are size-limited and parsed below.
	if err != nil {
		return serverIdentity{}, fmt.Errorf("open client discovery file: %w", err)
	}
	defer func() {
		if err := file.Close(); err != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close client discovery file: %w", err))
		}
	}()
	body, err := io.ReadAll(io.LimitReader(file, maxDiscoveryBodyBytes+1))
	if err != nil {
		return serverIdentity{}, fmt.Errorf("read client discovery file: %w", err)
	}
	if len(body) > maxDiscoveryBodyBytes {
		return serverIdentity{}, fmt.Errorf("client discovery exceeds %d bytes", maxDiscoveryBodyBytes)
	}
	return parseIdentity(body)
}

func probeSignInFile(ctx context.Context, endpoint, discoveryFile, usernameFile, passwordFile string,
	action func(context.Context, *telegram.Client, *tg.User) error) error {
	if err := discovery.ValidateEndpoint(endpoint); err != nil {
		return fmt.Errorf("validate target endpoint: %w", err)
	}
	identity, err := readIdentityFile(discoveryFile)
	if err != nil {
		return err
	}
	targetPort, err := endpointPort(endpoint)
	if err != nil {
		return fmt.Errorf("read target port: %w", err)
	}
	if targetPort != identity.port {
		return fmt.Errorf("target port %d does not match discovery port %d", targetPort, identity.port)
	}
	username, err := readSmokeCredential(usernameFile, "username")
	if err != nil {
		return err
	}
	if !smokeUsernamePattern.Match(username) {
		clear(username)
		return errors.New("username file does not contain a lowercase account handle")
	}
	password, err := readSmokeCredential(passwordFile, "password")
	if err != nil {
		clear(username)
		return err
	}
	defer clear(username)
	defer clear(password)
	return signIn(ctx, endpoint, identity, string(username), password, action)
}

func readSmokeCredential(path, name string) (value []byte, returnErr error) {
	file, err := os.Open(path) // #nosec G304 -- CI supplies run-owned credential files with restrictive permissions.
	if err != nil {
		return nil, fmt.Errorf("open %s file: %w", name, err)
	}
	defer func() {
		if err := file.Close(); err != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close %s file: %w", name, err))
		}
	}()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("inspect %s file: %w", name, err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s file must be a regular file without group or other permissions", name)
	}
	value, err = io.ReadAll(io.LimitReader(file, maxSmokeCredential+2))
	if err != nil {
		return nil, fmt.Errorf("read %s file: %w", name, err)
	}
	if len(value) > maxSmokeCredential+1 {
		clear(value)
		return nil, fmt.Errorf("%s file exceeds %d bytes", name, maxSmokeCredential)
	}
	if len(value) > 0 && value[len(value)-1] == '\n' {
		value[len(value)-1] = 0
		value = value[:len(value)-1]
	}
	if len(value) > maxSmokeCredential {
		clear(value)
		return nil, fmt.Errorf("%s file exceeds %d bytes", name, maxSmokeCredential)
	}
	if len(value) == 0 || bytes.ContainsAny(value, "\r\n\x00") {
		clear(value)
		return nil, fmt.Errorf("%s file must contain exactly one non-empty line", name)
	}
	return value, nil
}

func smokeRPCError(operation string, err error) error {
	if rpcErr, ok := errors.AsType[*tgerr.Error](err); ok {
		return fmt.Errorf("%s failed: %w", operation, rpcErr)
	}
	return fmt.Errorf("%s transport failed: %w", operation, err)
}

func expectPasswordChallenge(err error) error {
	if err == nil {
		return errors.New("auth.signIn did not require the account password")
	}
	var rpcErr *tgerr.Error
	if !errors.As(err, &rpcErr) {
		return fmt.Errorf("auth.signIn transport failed: %w", err)
	}
	if rpcErr.Message != "SESSION_PASSWORD_NEEDED" {
		return fmt.Errorf("auth.signIn failed: %w", rpcErr)
	}
	return nil
}

func signIn(ctx context.Context, endpoint string, identity serverIdentity, username string,
	password []byte, action func(context.Context, *telegram.Client, *tg.User) error) error {
	host, portText, err := net.SplitHostPort(endpoint)
	if err != nil {
		return errors.New("split sign-in endpoint")
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		return errors.New("parse sign-in endpoint")
	}
	client := telegram.NewClient(1, "hash", telegram.Options{
		DC:             identity.dcID,
		DCList:         dcs.List{Options: []tg.DCOption{{ID: identity.dcID, IPAddress: host, Port: port}}},
		PublicKeys:     []telegram.PublicKey{{RSA: identity.publicKey}},
		Resolver:       dcs.Plain(dcs.PlainOptions{}),
		SessionStorage: &session.StorageMemory{},
	})
	return clientrun.Run(ctx, client, func(ctx context.Context) error {
		api := client.API()
		sent, err := api.AuthSendCode(ctx, &tg.AuthSendCodeRequest{
			PhoneNumber: username,
			APIID:       1,
			APIHash:     "hash",
		})
		if err != nil {
			return smokeRPCError("auth.sendCode", err)
		}
		code, ok := sent.(*tg.AuthSentCode)
		if !ok {
			return errors.New("auth.sendCode returned an unexpected response")
		}
		_, err = api.AuthSignIn(ctx, &tg.AuthSignInRequest{PhoneNumber: username, PhoneCodeHash: code.PhoneCodeHash})
		if err := expectPasswordChallenge(err); err != nil {
			return err
		}
		settings, err := api.AccountGetPassword(ctx)
		if err != nil {
			return smokeRPCError("account.getPassword", err)
		}
		proof, err := auth.PasswordHash(password, settings.SRPID, settings.SRPB, settings.SecureRandom, settings.CurrentAlgo)
		if err != nil {
			return errors.New("calculate account password proof")
		}
		defer clear(proof.A)
		defer clear(proof.M1)
		response, err := api.AuthCheckPassword(ctx, proof)
		if err != nil {
			return smokeRPCError("auth.checkPassword", err)
		}
		authorization, ok := response.(*tg.AuthAuthorization)
		if !ok {
			return errors.New("auth.checkPassword returned an unexpected response")
		}
		user, ok := authorization.User.(*tg.User)
		if !ok || user.Username != username {
			return errors.New("auth.checkPassword authorized a different account")
		}
		status, err := client.Auth().Status(ctx)
		if err != nil || !status.Authorized {
			return errors.New("client did not retain the restored account authorization")
		}
		if action != nil {
			if err := action(ctx, client, user); err != nil {
				return err
			}
		}
		return nil
	})
}

func probeIdentity(ctx context.Context, endpoint string, identity serverIdentity) error {
	targetPort, err := endpointPort(endpoint)
	if err != nil {
		return fmt.Errorf("read target port: %w", err)
	}
	if targetPort != identity.port {
		return fmt.Errorf("target port %d does not match discovery port %d", targetPort, identity.port)
	}
	return exchangeAuthKey(ctx, endpoint, identity)
}

func fetchIdentity(ctx context.Context, discoveryURL string, client *http.Client) (identity serverIdentity, returnErr error) {
	parsedURL, err := url.Parse(discoveryURL)
	if err != nil || parsedURL.Scheme != "https" || parsedURL.Host == "" {
		return serverIdentity{}, errors.New("discovery URL must be an HTTPS URL with a host")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, parsedURL.String(), nil)
	if err != nil {
		return serverIdentity{}, fmt.Errorf("build discovery request: %w", err)
	}
	response, err := client.Do(request)
	if err != nil {
		return serverIdentity{}, fmt.Errorf("fetch client discovery: %w", err)
	}
	defer func() {
		if err := response.Body.Close(); err != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close discovery response: %w", err))
		}
	}()
	if response.StatusCode != http.StatusOK {
		return serverIdentity{}, fmt.Errorf("client discovery returned HTTP %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxDiscoveryBodyBytes+1))
	if err != nil {
		return serverIdentity{}, fmt.Errorf("read client discovery: %w", err)
	}
	if len(body) > maxDiscoveryBodyBytes {
		return serverIdentity{}, fmt.Errorf("client discovery exceeds %d bytes", maxDiscoveryBodyBytes)
	}
	return parseIdentity(body)
}

func parseIdentity(body []byte) (serverIdentity, error) {
	var document discovery.Document
	if err := json.Unmarshal(body, &document); err != nil {
		return serverIdentity{}, fmt.Errorf("decode client discovery: %w", err)
	}
	if document.Version != discovery.Version {
		return serverIdentity{}, fmt.Errorf("unsupported client discovery version %d", document.Version)
	}
	if err := discovery.ValidateEndpoint(document.MTProto.Endpoint); err != nil {
		return serverIdentity{}, fmt.Errorf("validate discovered endpoint: %w", err)
	}
	if err := discovery.ValidateDCID(document.MTProto.DCID); err != nil {
		return serverIdentity{}, fmt.Errorf("validate discovered DC id: %w", err)
	}
	der, err := base64.StdEncoding.Strict().DecodeString(document.MTProto.RSASPKI)
	if err != nil {
		return serverIdentity{}, fmt.Errorf("decode discovered RSA key: %w", err)
	}
	if base64.StdEncoding.EncodeToString(der) != document.MTProto.RSASPKI {
		return serverIdentity{}, errors.New("discovered RSA key is not canonical base64")
	}
	publicKey, err := discovery.ParseSPKI(der)
	if err != nil {
		return serverIdentity{}, fmt.Errorf("parse discovered RSA key: %w", err)
	}
	port, err := endpointPort(document.MTProto.Endpoint)
	if err != nil {
		return serverIdentity{}, fmt.Errorf("read discovered port: %w", err)
	}
	return serverIdentity{dcID: document.MTProto.DCID, port: port, publicKey: publicKey}, nil
}

func endpointPort(endpoint string) (int, error) {
	_, portText, err := net.SplitHostPort(endpoint)
	if err != nil {
		return 0, fmt.Errorf("split endpoint %q: %w", endpoint, err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		return 0, fmt.Errorf("parse endpoint port %q: %w", portText, err)
	}
	return port, nil
}

func exchangeAuthKey(ctx context.Context, endpoint string, identity serverIdentity) (returnErr error) {
	dialer := net.Dialer{Timeout: dialTimeout}
	raw, err := dialer.DialContext(ctx, "tcp", endpoint)
	if err != nil {
		return fmt.Errorf("dial target: %w", err)
	}
	defer func() {
		if err := raw.Close(); err != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close MTProto socket: %w", err))
		}
	}()
	if deadline, ok := ctx.Deadline(); ok {
		if err := raw.SetDeadline(deadline); err != nil {
			return fmt.Errorf("set MTProto deadline: %w", err)
		}
	}
	obfuscated := obfuscator.Obfuscated2(rand.Reader, raw)
	if err := obfuscated.Handshake(codec.Abridged{}.ObfuscatedTag(), identity.dcID, mtproxy.Secret{}); err != nil {
		return fmt.Errorf("start obfuscated abridged transport: %w", err)
	}
	protocol := transport.NewProtocol(func() transport.Codec {
		return codec.NoHeader{Codec: codec.Abridged{}}
	})
	client, err := protocol.Handshake(obfuscated)
	if err != nil {
		return fmt.Errorf("initialize abridged transport: %w", err)
	}
	// The 60-second temporary mode is a client request, not a server-side
	// cleanup guarantee; see this command's security model.
	_, err = exchange.NewExchanger(client, identity.dcID).
		WithTimeout(exchangeTimeout).
		WithTempMode(tempKeyLifetime).
		Client([]exchange.PublicKey{{RSA: identity.publicKey}}).
		Run(ctx)
	if err != nil {
		return fmt.Errorf("complete temporary auth-key exchange: %w", err)
	}
	return nil
}
