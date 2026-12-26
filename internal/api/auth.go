package api

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/teagramhq/teagram-server/internal/config"
	"github.com/teagramhq/teagram-server/internal/demo"
	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/store"
)

var (
	phoneRE    = regexp.MustCompile(`^\+?[0-9]{5,15}$`)
	usernameRE = regexp.MustCompile(usernamePattern)
)

const (
	usernameMinLength       = 2
	usernameMaxLength       = 32
	usernamePattern         = `^[a-zA-Z][a-zA-Z0-9_]{1,31}$`
	maxPhoneCodeBytes       = 256
	maxSignUpNameCodePoints = 64
)

func turnstileCheckRequiredError(action, siteKey string) *tgerr.Error {
	return tgerr.New(403, "RECAPTCHA_CHECK_"+action+"__"+siteKey)
}

func (h *handlers) verifyTurnstile(r *mtproto.Request, action string) error {
	if action == "signin" && !h.turnstileSignInEnabled {
		return nil
	}
	_, err := h.verifyTurnstileActions(r, action, []string{action})
	if errors.Is(err, ErrTurnstileBusy) {
		return FloodWaitError(1)
	}
	return err
}

func (h *handlers) verifyTurnstileActions(r *mtproto.Request, errorAction string, allowedActions []string) (string, error) {
	verifiedAction, err := h.verifyTurnstileActionsRaw(r, allowedActions)
	if errors.Is(err, ErrTurnstileBusy) {
		return "", ErrTurnstileBusy
	}
	if err != nil {
		return "", turnstileCheckRequiredError(errorAction, h.turnstileSiteKey)
	}
	return verifiedAction, nil
}

func (h *handlers) verifyTurnstileActionsRaw(r *mtproto.Request, allowedActions []string) (string, error) {
	if h.turnstileVerifier == nil {
		return "", errTurnstileUnavailable
	}
	if r.ReCaptchaToken == "" || len(r.ReCaptchaToken) > turnstileMaxTokenBytes {
		return "", errTurnstileRejected
	}
	remoteIP := ""
	if r.ClientAddrFromProxyV2 && r.ClientAddr.IsValid() {
		remoteIP = r.ClientAddr.Unmap().String()
	}
	verifiedAction, err := h.turnstileVerifier.Verify(r.Ctx, r.ReCaptchaToken, allowedActions, remoteIP)
	if err != nil {
		return "", err
	}
	if !turnstileActionAllowed(allowedActions, verifiedAction) {
		return "", errTurnstileRejected
	}
	return verifiedAction, nil
}

func authorizationMetadata(r *mtproto.Request) store.AuthorizationMetadata {
	ip := ""
	if r.ClientAddr.IsValid() {
		ip = r.ClientAddr.Unmap().String()
	}
	return store.AuthorizationMetadata{
		DeviceModel:   r.AuthorizationMetadata.DeviceModel,
		Platform:      r.AuthorizationMetadata.Platform,
		SystemVersion: r.AuthorizationMetadata.SystemVersion,
		APIID:         authorizationAPIID(r.AuthorizationMetadata.APIID),
		AppVersion:    r.AuthorizationMetadata.AppVersion,
		IP:            ip,
	}
}

func authorizationAPIID(value int) int32 {
	if value < -(1<<31) || value > (1<<31)-1 {
		return 0
	}
	return int32(value)
}

func validatePhone(phone string) error {
	if !phoneRE.MatchString(phone) {
		return errPhoneInvalid
	}
	return nil
}

func validateUsername(username string) bool {
	return len(username) >= usernameMinLength && len(username) <= usernameMaxLength && usernameRE.MatchString(username)
}

func validateSignUpName(name string) bool {
	return utf8.ValidString(name) &&
		!strings.ContainsRune(name, '\x00') &&
		utf8.RuneCountInString(name) <= maxSignUpNameCodePoints
}

func capPhoneCode(code string) string {
	if len(code) <= maxPhoneCodeBytes {
		return code
	}
	end := maxPhoneCodeBytes
	for end > 0 && !utf8.RuneStart(code[end]) {
		end--
	}
	return code[:end]
}

func isGeneratedCode(code string) bool {
	if len(code) != 5 {
		return false
	}
	for i := range code {
		if code[i] < '0' || code[i] > '9' {
			return false
		}
	}
	return true
}

func newSentCode(hash string) *tg.AuthSentCode {
	return &tg.AuthSentCode{
		Type:          &tg.AuthSentCodeTypeSMS{Length: 5},
		PhoneCodeHash: hash,
	}
}

func (h *handlers) signUpRequired() *tg.AuthAuthorizationSignUpRequired {
	terms := tg.HelpTermsOfService{
		ID:   tg.DataJSON{Data: `{"id":"teagram-self-hosted-signup-v1"}`},
		Text: h.signUpTermsOfService,
	}
	terms.SetPopup(true)

	required := &tg.AuthAuthorizationSignUpRequired{}
	required.SetTermsOfService(terms)
	return required
}

func verifyToRPC(err error) *tgerr.Error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, store.ErrCodeInvalid):
		return errCodeInvalid
	case errors.Is(err, store.ErrCodeExpired):
		return errCodeExpired
	// An exhausted code maps to the generic invalid error so the attempt cap is
	// not observable to the client.
	case errors.Is(err, store.ErrCodeExhausted):
		return errCodeInvalid
	default:
		return errInternal
	}
}

// signUpAdmitted reports whether mode can admit an account. Unknown modes fail
// closed if a handler is constructed without startup validation.
func signUpAdmitted(mode config.RegistrationMode) bool {
	return mode == config.RegistrationInvite || mode == config.RegistrationOpen
}

// handleSignUp serves auth.signUp. Account creation is admitted when the
// configured mode is invite or open and the store can commit the complete
// admission transaction.
func (h *handlers) handleSignUp(r *mtproto.Request) (bin.Encoder, error) {
	return h.handleSignUpWithConn(nil, r)
}

func (h *handlers) handleSignUpWithConn(c *mtproto.Conn, r *mtproto.Request) (bin.Encoder, error) {
	var req tg.AuthSignUpRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		h.logSignUpRejection(signUpMalformedRequest)
		return nil, errMethodNotImpl
	}

	// Keep the closed gate before validation and storage work.
	if !signUpAdmitted(h.registrationMode) {
		h.logSignUpRejection(signUpRegistrationModeUnavailable)
		return nil, errInputRequestInvalid
	}
	challengeViaCode := false
	if h.turnstileVerifier != nil {
		switch {
		case r.ReCaptchaToken != "":
			if _, err := h.verifyTurnstileActions(r, "signup", []string{"signup"}); err != nil {
				if errors.Is(err, ErrTurnstileBusy) {
					h.logSignUpRejection(signUpVerifierBusy)
					return nil, FloodWaitError(1)
				}
				h.logSignUpRejection(signUpChallengeRequired)
				return nil, err
			}
		case validateUsername(req.PhoneNumber) && !isReservedAccountUsername(strings.ToLower(req.PhoneNumber)) && len(req.PhoneCodeHash) == 32:
			var err error
			challengeViaCode, err = h.store.CheckSignUpTurnstileCode(
				r.Ctx,
				strings.ToLower(req.PhoneNumber),
				req.PhoneCodeHash,
				mtproto.AuthKeyIDInt64(r.AuthKeyID),
			)
			if err != nil {
				h.log.Error("sign up: check sendCode challenge", "err", err)
				h.logSignUpRejection(signUpInternal)
				return nil, errInternal
			}
			if !challengeViaCode {
				h.logSignUpRejection(signUpChallengeRequired)
				return nil, turnstileCheckRequiredError("signup", h.turnstileSiteKey)
			}
		default:
			h.logSignUpRejection(signUpChallengeRequired)
			return nil, turnstileCheckRequiredError("signup", h.turnstileSiteKey)
		}
	}
	// Charge every active-mode attempt before any identifier, name, invite, or
	// code-dependent decision. A solved challenge reaches this point; unsolved
	// attempts never spend the sign-up budget.
	if err := h.checkAndChargeRateLimitIP(r, "sign_up_ip", h.rateLimitSignUpIP); err != nil {
		class := signUpInternal
		var rpcErr *tgerr.Error
		if errors.As(err, &rpcErr) && rpcErr.Code == 420 {
			class = signUpRateLimited
		}
		h.logSignUpRejection(class)
		return nil, err
	}
	key, found, err := h.store.AuthKeyByID(r.Ctx, mtproto.AuthKeyIDInt64(r.AuthKeyID))
	if err != nil {
		h.log.Error("sign up: inspect auth key", "err", err)
		h.logSignUpRejection(signUpInternal)
		return nil, errInternal
	}
	// A pending password challenge still has no user binding and may be
	// replaced by signup. AdmitUsername takes the authoritative row lock and
	// repeats this condition before any account-side write.
	if !found || key.UserID != 0 {
		h.logSignUpRejection(signUpSessionStateInvalid)
		return nil, errSessionStateInvalid
	}
	if !validateUsername(req.PhoneNumber) {
		h.logSignUpRejection(signUpHandleInvalid)
		return nil, errUsernameInvalid
	}
	username := strings.ToLower(req.PhoneNumber)
	if isReservedAccountUsername(username) ||
		(h.demoGeneralChatEnabled && demo.IsReservedGeneralChatUsername(username)) {
		h.logSignUpRejection(signUpHandleInvalid)
		return nil, errUsernameInvalid
	}
	if !validateSignUpName(req.FirstName) {
		h.logSignUpRejection(signUpFirstNameInvalid)
		return nil, errFirstNameInvalid
	}
	if !validateSignUpName(req.LastName) {
		h.logSignUpRejection(signUpLastNameInvalid)
		return nil, errLastNameInvalid
	}

	user, err := h.store.AdmitUsernameWithInvitePolicy(
		r.Ctx,
		username,
		req.PhoneCodeHash,
		mtproto.AuthKeyIDInt64(r.AuthKeyID),
		req.FirstName,
		req.LastName,
		store.InviteAdmissionPolicy{
			RequireInvite:        h.registrationMode == config.RegistrationInvite,
			UserInviteQuota:      h.userInviteQuota,
			AllowUserInvites:     h.registrationMode == config.RegistrationInvite,
			RequireTurnstileCode: challengeViaCode,
		},
		authorizationMetadata(r),
	)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrCodeInvalid),
			errors.Is(err, store.ErrCodeExpired),
			errors.Is(err, store.ErrCodeExhausted):
			h.logSignUpRejection(signUpCodeInvalid)
			return nil, errCodeInvalid
		case errors.Is(err, store.ErrInviteInvalid):
			h.logSignUpRejection(signUpInviteInvalid)
			return nil, errInviteHashInvalid
		case errors.Is(err, store.ErrUsernameOccupied):
			h.logSignUpRejection(signUpHandleOccupied)
			return nil, errUsernameOccupied
		case errors.Is(err, store.ErrBotAccount):
			h.logSignUpRejection(signUpHandleOccupied)
			return nil, errBotAccount
		case errors.Is(err, store.ErrAuthKeyNotFound):
			h.logSignUpRejection(signUpSessionStateInvalid)
			return nil, errSessionStateInvalid
		default:
			h.log.Error("sign up: admit username", "err", err)
			h.logSignUpRejection(signUpInternal)
			return nil, errInternal
		}
	}
	r.RecordSignedInUser(user.ID)
	if c != nil {
		c.RecordAuthorizationBinding(user.ID)
	}
	h.joinWelcomeChannel(r.Ctx, user.ID)
	h.joinDemoGeneralChat(r.Ctx, user.ID)
	return &tg.AuthAuthorization{User: h.userTL(user)}, nil
}

const welcomeChannelJoinTimeout = 3 * time.Second

func (h *handlers) joinWelcomeChannel(ctx context.Context, userID int64) {
	handle := h.welcomeChannel
	if handle == "" {
		h.warnWelcomeChannel(handle, "not configured")
		return
	}

	ctx, cancel := context.WithTimeout(ctx, welcomeChannelJoinTimeout)
	defer cancel()

	resolved, found, err := h.store.UsernameByHandle(ctx, handle)
	if err != nil {
		h.log.Warn("welcome channel auto-join failed", "handle", handle, "reason", "lookup failed", "err", err)
		return
	}
	if !found || resolved.Kind != store.UsernameKindChannel {
		h.warnWelcomeChannel(handle, "not a public broadcast channel")
		return
	}
	channel := resolved.Channel
	if channel.Megagroup || channel.Username == nil || *channel.Username == "" {
		h.warnWelcomeChannel(handle, "not a public broadcast channel")
		return
	}
	if _, _, err := h.store.JoinChannelByUsername(ctx, channel.ID, userID); err != nil {
		h.log.Warn("welcome channel auto-join failed", "handle", handle, "reason", "join failed", "err", err)
	}
}

func (h *handlers) joinDemoGeneralChat(ctx context.Context, userID int64) {
	if !h.demoGeneralChatEnabled {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, welcomeChannelJoinTimeout)
	defer cancel()

	owner, ownerFound, err := h.store.UsernameByHandle(ctx, demo.SeedOwnerUsername)
	if err != nil {
		h.log.Warn("demo General chat auto-join failed", "handle", demoGeneralChatUsername, "reason", "owner lookup failed", "err", err)
		return
	}
	if !ownerFound || owner.Kind != store.UsernameKindUser || owner.User.ID <= 0 {
		h.logDemoGeneralChatResolutionError("seed owner is missing", 0)
		return
	}
	for _, handle := range demo.GeneralChatHandles() {
		resolved, found, err := h.store.UsernameByHandle(ctx, handle)
		if err != nil {
			h.log.Warn("demo General chat auto-join failed", "handle", handle, "reason", "lookup failed", "err", err)
			return
		}
		if !found || resolved.Kind != store.UsernameKindChannel || !resolved.Channel.Megagroup ||
			resolved.Channel.Username == nil || *resolved.Channel.Username != handle ||
			resolved.Channel.Title != "General" || resolved.Channel.CreatorID != owner.User.ID {
			continue
		}
		if _, _, err := h.store.JoinChannelByUsername(ctx, resolved.Channel.ID, userID); err != nil {
			h.log.Warn("demo General chat auto-join failed", "handle", handle, "reason", "join failed", "err", err)
		}
		return
	}
	h.logDemoGeneralChatResolutionError("no General supergroup is owned by the seed account", 0)
}

func (h *handlers) warnWelcomeChannel(handle, reason string) {
	if !h.welcomeChannelWarning.CompareAndSwap(false, true) {
		return
	}
	h.log.Warn("welcome channel auto-join skipped", "handle", handle, "reason", reason)
}

func (h *handlers) handleSendCode(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.AuthSendCodeRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	verifiedAction := store.TurnstileAction("")
	if h.turnstileSignInEnabled {
		verifiedActionString, err := h.verifyTurnstileActions(r, "signin", []string{"signin", "signup"})
		if err != nil {
			if errors.Is(err, ErrTurnstileBusy) {
				return nil, FloodWaitError(1)
			}
			return nil, err
		}
		verifiedAction = store.TurnstileAction(verifiedActionString)
	} else if r.ReCaptchaToken != "" {
		verifiedActionString, err := h.verifyTurnstileActionsRaw(r, []string{"signin", "signup"})
		if err != nil {
			if errors.Is(err, ErrTurnstileBusy) || errors.Is(err, errTurnstileUnavailable) {
				h.log.Warn("send code: optional Turnstile token not bound", "err", err)
			} else {
				h.log.Info("send code: optional Turnstile token not bound", "err", err)
			}
		} else {
			verifiedAction = store.TurnstileAction(verifiedActionString)
		}
	}

	// Phone-shaped identifiers are unsupported. Refuse them before applying
	// rate limits or touching the code store.
	input := req.PhoneNumber
	switch {
	case validatePhone(input) == nil:
		return nil, errPhoneInvalid
	case validateUsername(input):
		// Username path — normalise to lowercase.
		input = strings.ToLower(input)
	default:
		return nil, errPhoneInvalid
	}

	// The per-IP limits run before any identifier-dependent work: nothing is
	// read or written about the account, so a denial cannot vary with whether
	// the identifier is registered or already holds a live code.
	if err := h.checkSendCodeIP(r, input); err != nil {
		return nil, err
	}

	hash, code, err := h.store.IssueCodeForUsernameWithTurnstileAction(
		r.Ctx, input, verifiedAction, mtproto.AuthKeyIDInt64(r.AuthKeyID),
	)
	if err != nil {
		h.log.Error("issue code", "err", err)
		return nil, errInternal
	}
	h.logIssuedCode(input, code)
	return newSentCode(hash), nil
}

// checkSendCodeIP charges the per-IP sendCode counters for the network the
// request's connection came from. It returns nil when the call may proceed, and
// a flood wait when it may not.
//
// Every rejection is the same 420 with the wait the network's own counters
// imply, so the error tells a caller nothing except how long its own address is
// held back. Neither the address nor the phone number reaches the log here: the
// two together are exactly the join the short-lived limiter rows exist to avoid
// keeping, and a log line would outlive them by whatever the retention is.
func (h *handlers) checkSendCodeIP(r *mtproto.Request, phone string) error {
	if r.Tailnet() || !h.rateLimitSendCodeIP.Enabled() {
		return nil
	}
	res, err := h.store.CheckAndChargeSendCodeIPForListener(r.Ctx, r.ClientAddr, phone, h.rateLimitSendCodeIP, r.RateLimitListener)
	if err != nil {
		if errors.Is(err, store.ErrNoClientAddr) {
			// The connection carries no address to attribute the call to, so the
			// limit cannot hold for it, and it is refused rather than waved
			// through: an attacker who could provoke this would otherwise have
			// found the way around the limit.
			//
			// Not an error condition, though. In proxy-v2 mode a balancer states
			// that a connection has no client address — its own health check
			// does exactly that — so this is a request arriving on a connection
			// that was never meant to carry one, not a fault in the server.
			h.log.Info("send code: connection carries no client address")
			h.recordRateLimitDenial("")
			return FloodWaitError(int(h.sendCodeIPRetry() / time.Second))
		}
		h.log.Error("send code: ip rate limit", "err", err)
		return errInternal
	}
	if res != nil {
		switch res.Surface {
		case store.RateLimitResultSurfaceSendCodeIPCalls:
			h.recordRateLimitDenial("send_code_ip_calls")
		case store.RateLimitResultSurfaceSendCodeIPDistinctNumbers:
			h.recordRateLimitDenial("send_code_ip_distinct_numbers")
		default:
			h.recordRateLimitDenial("")
		}
		return FloodWaitError(int(res.Wait / time.Second))
	}
	return nil
}

// sendCodeIPRetry is the wait handed out when the limits are enforced but the
// request could not be keyed at all. It is the shortest enabled window, so an
// operator who hits this in a healthy deployment sees clients retrying rather
// than locked out for a day.
func (h *handlers) sendCodeIPRetry() time.Duration {
	var shortest time.Duration
	for _, c := range []store.RateLimitConfig{h.rateLimitSendCodeIP.Calls, h.rateLimitSendCodeIP.Phones} {
		if c.Limit > 0 && c.Window > 0 && (shortest == 0 || c.Window < shortest) {
			shortest = c.Window
		}
	}
	return max(shortest, time.Second)
}

// logIssuedCode writes a legacy diagnostic only when the operator opts in via
// TG_LOG_LOGIN_CODES. Current username/password sign-in does not use phone codes.
func (h *handlers) logIssuedCode(phone, code string) {
	if !h.logLoginCodes {
		return
	}
	h.log.Info("login code issued", "phone", phone, "code", code)
}

func (h *handlers) handleSignIn(c *mtproto.Conn, r *mtproto.Request) (bin.Encoder, error) {
	var req tg.AuthSignInRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}

	// Phone-shaped identifiers are unsupported. Refuse them before code,
	// account, or auth-key state can be read or changed.
	input := req.PhoneNumber
	switch {
	case validatePhone(input) == nil:
		return nil, errPhoneInvalid
	case validateUsername(input):
		// Username path — normalise to lowercase.
		input = strings.ToLower(input)
	default:
		return nil, errPhoneInvalid
	}

	return h.handleSignInUsername(c, r, input, req.PhoneCodeHash, req.PhoneCode)
}

// handleSignInUsername is the username-mode signIn path. It validates the code
// hash (not the code value), resolves the user from the usernames table, and
// branches on login_mode and verifier presence. For an unknown username it
// stores the caller's code on the phone-code row for the following signUp.
func (h *handlers) handleSignInUsername(c *mtproto.Conn, r *mtproto.Request, username, phoneCodeHash, phoneCode string) (bin.Encoder, error) {
	// Validate the code hash. In username mode the code field is ignored — only
	// the hash is validated.
	verifiedAction, err := h.store.CheckCodeHashWithTurnstileAction(r.Ctx, username, phoneCodeHash)
	if err != nil {
		rpc := verifyToRPC(err)
		if rpc == errCodeExpired {
			// Username path must return PHONE_CODE_INVALID for both missing and
			// expired hashes — the acceptance criteria do not distinguish them.
			rpc = errCodeInvalid
		}
		if rpc == errInternal {
			h.log.Error("sign in: check code hash", "err", err)
			return nil, errInternal
		}
		return nil, rpc
	}

	// Resolve the user by username. Only owner_type='user' matches; a channel
	// with the same handle is treated as "user does not exist".
	resolved, ok, err := h.store.UserByUsernameWithLoginMode(r.Ctx, username)
	if err != nil {
		h.log.Error("sign in: resolve username", "err", err)
		return nil, errInternal
	}

	// Unknown username: persist a non-generated caller code for invite admission,
	// then return authorizationSignUpRequired. No user is created and no auth key
	// is bound here. A row disappearing after hash validation is still reported
	// as signUpRequired to preserve the existing return behavior.
	if !ok {
		if phoneCode != "" && !isGeneratedCode(phoneCode) {
			phoneCode = capPhoneCode(phoneCode)
			if err := h.store.SetCodeForUsername(r.Ctx, username, phoneCodeHash, phoneCode); err != nil && !errors.Is(err, store.ErrCodeInvalid) {
				h.log.Error("sign in: store username code", "err", err)
				return nil, errInternal
			}
		}
		return h.signUpRequired(), nil
	}
	if h.turnstileSignInEnabled && verifiedAction != store.TurnstileActionSignIn {
		return nil, turnstileCheckRequiredError("signin", h.turnstileSiteKey)
	}
	if resolved.Kind == store.UserKindBot {
		return nil, errBotAccount
	}

	// The login_mode check and fail-closed invariant MUST precede SetPendingUser.
	// SetPendingUser sets user_id = NULL unconditionally; a check placed after
	// it would destroy the caller's existing session.
	if resolved.LoginMode != "username" {
		// This should not happen for a row matched via usernames with owner_type='user'
		// in normal operation, but fail closed if it does.
		h.log.Error("sign in: user resolved via username has unexpected login_mode", "user_id", resolved.ID, "login_mode", resolved.LoginMode)
		return nil, errInternal
	}

	// Check whether the user has a verifier (cloud password).
	_, hasVerifier, err := h.store.PasswordForAuthenticationByUser(r.Ctx, resolved.ID)
	if err != nil {
		h.log.Error("sign in: password lookup", "user_id", resolved.ID, "err", err)
		return nil, errInternal
	}

	if !hasVerifier {
		// Known user with login_mode='username' but no verifier (provisional
		// account). Fail closed — do not call SetPendingUser.
		h.log.Error("sign in: provisional account has no verifier", "user_id", resolved.ID)
		return nil, errInternal
	}

	// Known user with login_mode='username' and a verifier: stage pending and
	// require SRP password step.
	keyID := mtproto.AuthKeyIDInt64(r.AuthKeyID)
	startedAt, remaining, err := h.store.StagePendingUser(r.Ctx, keyID, resolved.ID, mtproto.DefaultPendingLoginLifetime)
	if err != nil {
		h.log.Error("sign in: set pending", "user_id", resolved.ID, "err", err)
		return nil, errInternal
	}
	if c != nil {
		c.MarkPendingLogin(startedAt, remaining)
	}
	return nil, errSessionPasswordNeeded
}

// handleLogOut serves auth.logOut. It unbinds the auth key the request arrived
// on, so the client must sign in again to regain authorization. Telegram allows
// logOut regardless of authorization state; unbinding an unbound key is a no-op,
// so no UserID check is needed. Returns auth.loggedOut on success, and
// the evict announcement to emit once that reply is on the wire: logOut always
// revokes the key the request arrived on, so it is a self-revocation by
// definition and its eviction closes the socket the reply goes out on.
func (h *handlers) handleLogOut(r *mtproto.Request) (bin.Encoder, func(), error) {
	var req tg.AuthLogOutRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, nil, errMethodNotImpl
	}
	keyID := mtproto.AuthKeyIDInt64(r.AuthKeyID)
	// The transaction returns the old binding only to address this eviction;
	// it is not retained after the request.
	userID, found, err := h.store.LogOutAuthKey(r.Ctx, keyID)
	if err != nil {
		h.log.Error("logout: unbind auth key", "err", err)
		return nil, nil, errInternal
	}
	// An unbound key is registered under nobody, so there is nothing to evict.
	if !found || userID == 0 {
		r.RecordNoUserRemoved()
		return &tg.AuthLoggedOut{}, nil, nil
	}
	return &tg.AuthLoggedOut{}, func() {
		h.notifyEvict(r.Ctx, userID, keyID)
	}, nil
}
