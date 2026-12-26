package api

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/teagramhq/teagram-server/internal/config"
	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/srp"
	"github.com/teagramhq/teagram-server/internal/store"
)

// saltLen is the length of each server-generated KDF salt half.
const saltLen = 32

// handleRequestPasswordRecovery gives clients the standard response when no
// automated recovery flow is available. It deliberately does not look up the
// pending account or its stored recovery email.
func (*handlers) handleRequestPasswordRecovery(_ *mtproto.Request) (bin.Encoder, error) {
	return nil, errPasswordRecoveryNotAvailable
}

// handleRecoveryCodeInvalid rejects both validation and use of recovery codes.
// The server never issues these codes, so neither request needs to inspect its
// fields or touch password state.
func (*handlers) handleRecoveryCodeInvalid(_ *mtproto.Request) (bin.Encoder, error) {
	return nil, errRecoveryCodeInvalid
}

// passwordAlgo builds the SRP KDF algo descriptor advertised to clients: the
// canonical Telegram group plus the given salts.
func passwordAlgo(salt1, salt2 []byte) tg.PasswordKdfAlgoClass {
	return &tg.PasswordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow{
		Salt1: salt1,
		Salt2: salt2,
		G:     srp.G,
		P:     srp.PBytes(),
	}
}

func randBytes(n int) ([]byte, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return nil, fmt.Errorf("rand: %w", err)
	}
	return b, nil
}

// userTL maps the signed-in account into its authorization response.
func (h *handlers) userTL(u store.User) *tg.User {
	return h.userToTL(u, u.ID, true, store.Contact{}, store.LastSeenVisibility{})
}

// handleGetPassword serves account.getPassword. It advertises the KDF params and
// an SRP challenge for the target user: the bound user when the key is already
// authorized (setting/changing a password), otherwise the half-authorized
// pending user mid-login. It always includes new_algo so a client can set a new
// password, and adds current_algo + srp_B + srp_id only when a password exists.
//
// For unauthenticated callers (pending state), a per-IP rate limit applies:
// the server runs a 2048-bit modexp on every call, and unlimited calls from
// one sendCode+signIn sequence are an unmetered CPU sink.
// For fully authorized callers (r.UserID != 0 && hasPw), a per-account rate
// limit applies to bound modexp + SRP challenge issuance.
// Provisional accounts (hasPw == false) are not subject to any limit.
func (h *handlers) handleGetPassword(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.AccountGetPasswordRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}

	// Resolve the target user before rate limiting, so an anonymous key or an
	// expired pending login fails with AUTH_KEY_UNREGISTERED before burning
	// shared IP budget.
	target, rpc := h.resolvePasswordUser(r)
	if rpc != nil {
		return nil, rpc
	}

	// Look up password state early so the rate limit only fires when a
	// modexp will actually run.
	pw, hasPw, err := h.store.PasswordForAuthenticationByUser(r.Ctx, target)
	if err != nil {
		h.log.Error("get password: lookup", "user_id", target, "err", err)
		return nil, errInternal
	}

	// Per-IP rate limit for unauthenticated callers only. Uses atomic
	// check-and-charge to prevent concurrent bursts. Only applies when the
	// caller is in pending state (r.UserID == 0) and the target has a password
	// (so a modexp will actually run).
	if r.UserID == 0 && hasPw {
		if err := h.checkAndChargeRateLimitIP(r, "get_password_ip", h.rateLimitGetPasswordIP); err != nil {
			return nil, err
		}
	}

	// Per-account rate limit for fully authorized callers. Keyed on r.UserID
	// (not the resolved pending target). Only applies when the caller is
	// fully authorized and the account has a password.
	if r.UserID != 0 && hasPw {
		if err := h.checkRateLimit(r, "get_password", h.rateLimitGetPassword); err != nil {
			return nil, err
		}
	}

	newSalt1, err := randBytes(saltLen)
	if err != nil {
		return nil, errInternal
	}
	newSalt2, err := randBytes(saltLen)
	if err != nil {
		return nil, errInternal
	}
	secureRandom, err := randBytes(256)
	if err != nil {
		return nil, errInternal
	}

	resp := &tg.AccountPassword{
		NewAlgo:       passwordAlgo(newSalt1, newSalt2),
		NewSecureAlgo: &tg.SecurePasswordKdfAlgoUnknown{},
		SecureRandom:  secureRandom,
	}
	resp.HasPassword = hasPw
	if hasPw {
		srpB, srpSecret, ierr := srp.Challenge(pw.Verifier)
		if ierr != nil {
			h.log.Error("get password: generate challenge", "user_id", target, "err", ierr)
			return nil, errInternal
		}
		srpID, ierr := h.store.IssueSRPChallenge(r.Ctx, mtproto.AuthKeyIDInt64(r.AuthKeyID), store.SRPChallenge{
			UserID: target, BSecret: srpSecret, BPublic: srpB,
		}, srp.DefaultTTL)
		if ierr != nil {
			h.log.Error("get password: issue challenge", "user_id", target, "err", ierr)
			return nil, errInternal
		}
		resp.SetCurrentAlgo(passwordAlgo(pw.Salt1, pw.Salt2))
		resp.SetSRPB(srpB)
		resp.SetSRPID(srpID)
		resp.SetHint(pw.Hint)
	}
	return resp, nil
}

// resolvePasswordUser picks the user a password operation targets: the bound
// user if the key is authorized, else the pending user staged by signIn. It
// fails with AUTH_KEY_UNREGISTERED when the key is neither authorized nor
// mid-login, so an anonymous key cannot probe password state.
func (h *handlers) resolvePasswordUser(r *mtproto.Request) (int64, *tgerr.Error) {
	pending, rpc := h.resolvePendingLogin(r)
	if rpc != nil {
		return 0, rpc
	}
	return pending.UserID, nil
}

// handleCheckPassword serves auth.checkPassword: the SRP password step of a 2FA
// login. On a valid proof it promotes the key's pending user to a full binding
// (the authorization signIn deferred) and returns auth.Authorization.
//
// Rate limits are checked before SRP verification so the (N+1)th guess is
// blocked without the cost of evaluating the proof. Both per-account and
// per-IP limits use a reserve-then-refund pattern: a token is atomically
// consumed before SRP verification, and refunded on a valid proof. This
// prevents concurrent bursts from bypassing the limit.
func (h *handlers) handleCheckPassword(r *mtproto.Request) (bin.Encoder, error) {
	return h.handleCheckPasswordWithConn(nil, r)
}

func (h *handlers) handleCheckPasswordWithConn(c *mtproto.Conn, r *mtproto.Request) (bin.Encoder, error) {
	var req tg.AuthCheckPasswordRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if err := h.verifyTurnstile(r, "signin"); err != nil {
		return nil, err
	}
	proof, ok := req.Password.(*tg.InputCheckPasswordSRP)
	if !ok {
		return nil, errPasswordHashInvalid
	}

	// Resolve the pending user so rate limits can key on the user id.
	pending, rpc := h.resolvePendingLogin(r)
	if rpc != nil {
		return nil, rpc
	}
	pendingUserID := pending.UserID
	userKind, found, err := h.store.UserKind(r.Ctx, pendingUserID)
	if err != nil {
		h.log.Error("check password: load account kind", "user_id", pendingUserID, "err", err)
		return nil, errInternal
	}
	if found && userKind == store.UserKindBot {
		return nil, errBotAccount
	}

	// Reserve tokens atomically before SRP verification. If over limit,
	// FLOOD_WAIT is returned without evaluating the proof.
	accountReserve, rl, err := h.store.ReserveRateLimit(r.Ctx, pendingUserID, "check_password", h.rateLimitCheckPassword)
	if err != nil {
		h.log.Error("check password: rate limit reserve", "err", err)
		return nil, errInternal
	}
	if rl != nil {
		h.recordRateLimitDenial("check_password")
		h.logCheckPasswordRateLimited(r, pendingUserID, rejectLimiterAccount, rl.Deadline, h.rateLimitCheckPassword.Window, rl.Wait)
		return nil, FloodWaitError(int(rl.Wait / time.Second))
	}

	ipReserve, rl, err := h.reserveRateLimitIP(r, "check_password_ip", h.rateLimitCheckPasswordIP)
	if err != nil {
		// Refund the account token since we're not proceeding to SRP.
		if err := h.store.RefundRateLimit(r.Ctx, pendingUserID, "check_password", accountReserve); err != nil {
			h.log.Error("check password: refund account reserve", "err", err)
		}
		// An unbucketable client address is refused here as FLOOD_WAIT, not as a
		// denial, so it is logged on this branch.
		if wait, ok := tgerr.AsFloodWait(err); ok {
			// No store window backs this exit, so its window end is the next
			// boundary of the configured window. Every denial in the same window
			// then shares one deadline, as store-backed denials do.
			window := h.rateLimitCheckPasswordIP.Window
			until := time.Now().Truncate(window).Add(window)
			h.logCheckPasswordRateLimited(r, pendingUserID, rejectLimiterIP, until, window, wait)
		}
		return nil, err
	}
	if rl != nil {
		// Refund the account token since we're denying.
		if err := h.store.RefundRateLimit(r.Ctx, pendingUserID, "check_password", accountReserve); err != nil {
			h.log.Error("check password: refund account reserve", "err", err)
		}
		h.recordRateLimitDenial("check_password_ip")
		h.logCheckPasswordRateLimited(r, pendingUserID, rejectLimiterIP, rl.Deadline, h.rateLimitCheckPasswordIP.Window, rl.Wait)
		return nil, FloodWaitError(int(rl.Wait / time.Second))
	}

	userID, outcome, rpc := h.consumeProof(r.Ctx, mtproto.AuthKeyIDInt64(r.AuthKeyID), proof)
	if rpc != nil {
		// Failed proof: tokens remain consumed (no refund).
		if outcome != "" {
			h.logCheckPasswordRejected(r, pendingUserID, outcome)
		}
		return nil, rpc
	}

	// Valid proof: refund both reserved tokens.
	if err := h.store.RefundRateLimit(r.Ctx, pendingUserID, "check_password", accountReserve); err != nil {
		h.log.Error("check password: refund account reserve", "err", err)
		return nil, errInternal
	}
	if err := h.refundRateLimitIP(r, "check_password_ip", ipReserve); err != nil {
		h.log.Error("check password: refund IP reserve", "err", err)
		return nil, errInternal
	}

	// Build the answer before authorizing the key, so that a failed read
	// refuses the sign-in and leaves the pending login as it was.
	user, found, err := h.store.UserByID(r.Ctx, userID)
	if err != nil || !found {
		h.log.Error("check password: load user", "user_id", userID, "ok", found, "err", err)
		return nil, errInternal
	}
	self := h.userTL(user)
	if err := h.attachCurrentProfilePhotos(r.Ctx, userID, []*tg.User{self}); err != nil {
		h.log.Error("check password: load profile photo", "user_id", userID, "err", err)
		return nil, errInternal
	}

	keyID := mtproto.AuthKeyIDInt64(r.AuthKeyID)
	if pending.StartedAt.IsZero() {
		// An already-authorized key can repeat checkPassword only for its own
		// user. Pending logins always take the atomic promotion path below.
		key, found, gerr := h.store.AuthKeyByID(r.Ctx, keyID)
		if gerr != nil {
			h.log.Error("check password: verify binding", "err", gerr)
			return nil, errInternal
		}
		if !found || key.UserID != userID {
			return nil, errPasswordHashInvalid
		}
	} else if err := h.store.PromotePendingUserWithMetadata(r.Ctx, keyID, userID, pending.StartedAt, mtproto.DefaultPendingLoginLifetime, authorizationMetadata(r)); err != nil {
		if !errors.Is(err, store.ErrAuthKeyNotFound) {
			h.log.Error("check password: promote", "user_id", userID, "err", err)
			return nil, errInternal
		}
		if err := h.store.ClearExpiredPendingUser(r.Ctx, keyID, pending.UserID, pending.StartedAt, mtproto.DefaultPendingLoginLifetime); err != nil {
			h.log.Error("check password: clear expired pending", "user_id", pending.UserID, "err", err)
			return nil, errInternal
		}
		return nil, errPasswordHashInvalid
	}
	r.RecordSignedInUser(userID)
	if !pending.StartedAt.IsZero() && c != nil {
		c.RecordAuthorizationBinding(userID)
	}

	return &tg.AuthAuthorization{User: self}, nil
}

// resolvePendingLogin returns the currently authorized user or the active
// pending login. Legacy or expired pending state is cleared conditionally and
// fails closed with AUTH_KEY_UNREGISTERED.
func (h *handlers) resolvePendingLogin(r *mtproto.Request) (store.PendingLogin, *tgerr.Error) {
	if r.UserID != 0 {
		return store.PendingLogin{UserID: r.UserID}, nil
	}
	keyID := mtproto.AuthKeyIDInt64(r.AuthKeyID)
	pending, ok, err := h.store.PendingLoginByID(r.Ctx, keyID, mtproto.DefaultPendingLoginLifetime)
	if err != nil {
		h.log.Error("resolve pending login: lookup", "err", err)
		return store.PendingLogin{}, errInternal
	}
	if !ok {
		return store.PendingLogin{}, errAuthKeyUnreg
	}
	if !pending.Active {
		if err := h.store.ClearExpiredPendingUser(r.Ctx, keyID, pending.UserID, pending.StartedAt, mtproto.DefaultPendingLoginLifetime); err != nil {
			h.log.Error("resolve pending login: clear expired", "user_id", pending.UserID, "err", err)
			return store.PendingLogin{}, errInternal
		}
		return store.PendingLogin{}, errAuthKeyUnreg
	}
	return pending, nil
}

// consumeAndVerifyWithRateLimit consumes a token from the password_proof rate
// limit, then verifies the SRP proof. It uses the reserve-then-refund pattern:
// a token is atomically consumed before SRP verification, and refunded only on
// the fully successful path (valid proof and uid matches the session user).
// SRP_ID_INVALID and uid mismatches both keep the token consumed. Any store
// error is fail-closed — a Postgres failure does not permit unlimited attempts.
func (h *handlers) consumeAndVerifyWithRateLimit(ctx context.Context, authKeyID int64, proof *tg.InputCheckPasswordSRP, userID int64) (int64, *tgerr.Error) {
	// Reserve a token atomically before SRP verification.
	reserve, rl, err := h.store.ReserveRateLimit(ctx, userID, "password_proof", h.rateLimitPasswordProof)
	if err != nil {
		h.log.Error("password proof: rate limit reserve", "err", err)
		return 0, errInternal
	}
	if rl != nil {
		h.recordRateLimitDenial("password_proof")
		return 0, FloodWaitError(int(rl.Wait / time.Second))
	}

	uid, rpc := h.consumeAndVerify(ctx, authKeyID, proof)
	if rpc != nil {
		// Failed proof: token remains consumed (no refund).
		return 0, rpc
	}
	if uid != userID {
		// uid mismatch: token remains consumed (no refund).
		return 0, errPasswordHashInvalid
	}

	// Valid proof and uid matches: refund the reserved token.
	if err := h.store.RefundRateLimit(ctx, userID, "password_proof", reserve); err != nil {
		h.log.Error("password proof: refund rate limit", "err", err)
	}

	return uid, nil
}

// consumeAndVerify consumes the SRP challenge named by proof.SRPID and checks
// the client's (A, M1) against the stored verifier for the user the challenge
// was issued to. It returns that user id on success. Every failure path is
// fail-closed: a missing/expired challenge is SRP_ID_INVALID, a bad proof or
// absent password is PASSWORD_HASH_INVALID.
func (h *handlers) consumeAndVerify(ctx context.Context, authKeyID int64, proof *tg.InputCheckPasswordSRP) (int64, *tgerr.Error) {
	userID, _, rpc := h.consumeProof(ctx, authKeyID, proof)
	return userID, rpc
}

// consumeProof is consumeAndVerify that also names why a proof was refused. The
// outcome is one of the rejection outcomes for a proof the client got wrong, and
// empty for an internal storage failure or a success, so the checkPassword
// caller logs only the refusals that are the client's own. It logs nothing
// itself: the update-password path shares it and must not write these lines.
func (h *handlers) consumeProof(ctx context.Context, authKeyID int64, proof *tg.InputCheckPasswordSRP) (int64, rejectOutcome, *tgerr.Error) {
	pending, ok, err := h.store.ConsumeSRPChallenge(ctx, proof.SRPID, authKeyID)
	if err != nil {
		h.log.Error("srp verify: consume challenge", "err", err)
		return 0, "", errInternal
	}
	if !ok {
		return 0, outcomeSRPIDInvalid, errSRPIDInvalid
	}
	pw, ok, err := h.store.PasswordForAuthenticationByUser(ctx, pending.UserID)
	if err != nil {
		h.log.Error("srp verify: load password", "user_id", pending.UserID, "err", err)
		return 0, "", errInternal
	}
	if !ok {
		return 0, outcomeNoPassword, errPasswordHashInvalid
	}
	if !srp.Verify(pw.Verifier, pw.Salt1, pw.Salt2, proof.A, proof.M1, pending.BPublic, pending.BSecret) {
		return 0, outcomeFalseProof, errPasswordHashInvalid
	}
	return pending.UserID, "", nil
}

// handleUpdatePasswordSettings serves account.updatePasswordSettings: set,
// change, or remove the caller's 2FA password. A change or remove is gated by a
// valid SRP proof of the current password; an initial set has no current proof.
// An empty new_password_hash signals removal.
func (h *handlers) handleUpdatePasswordSettings(r *mtproto.Request) (bin.Encoder, error) {
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	var req tg.AccountUpdatePasswordSettingsRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}

	_, hasCur, err := h.store.PasswordForAuthenticationByUser(r.Ctx, r.UserID)
	if err != nil {
		h.log.Error("update password: lookup current", "user_id", r.UserID, "err", err)
		return nil, errInternal
	}

	ns := req.NewSettings
	// Check for removal early: for username-mode accounts, removing the verifier
	// is irreversible lockout, so we reject before requiring any SRP proof.
	// This check runs unconditionally — even when hasCur is false (provisional
	// accounts that haven't set a password yet), because PasswordKdfAlgoUnknown
	// from a provisional account would otherwise reach the switch and call
	// DeletePassword on a non-existent row (a no-op but wrong semantics).
	if _, isRemoval := ns.NewAlgo.(*tg.PasswordKdfAlgoUnknown); isRemoval {
		loginMode, err := h.store.UserLoginMode(r.Ctx, r.UserID)
		if err != nil {
			h.log.Error("update password: lookup login mode", "user_id", r.UserID, "err", err)
			return nil, errInternal
		}
		if loginMode == "username" {
			return nil, errPasswordCannotBeRemoved
		}
	}

	// Changing or removing an existing password requires proving the current one.
	if hasCur {
		proof, ok := req.Password.(*tg.InputCheckPasswordSRP)
		if !ok {
			return nil, errPasswordHashInvalid
		}
		uid, rpc := h.consumeAndVerifyWithRateLimit(r.Ctx, mtproto.AuthKeyIDInt64(r.AuthKeyID), proof, r.UserID)
		if rpc != nil {
			return nil, rpc
		}
		if uid != r.UserID {
			return nil, errPasswordHashInvalid
		}
	}

	switch algo := ns.NewAlgo.(type) {
	case *tg.PasswordKdfAlgoUnknown:
		// Explicit removal: the client signals it with the unknown algo. An empty
		// new_algo/new_password_hash alone (e.g. an email-only update) must NOT
		// delete the password. The username-mode check above already rejected
		// removal for login_mode='username' accounts before requiring proof.
		if _, derr := h.store.DeletePassword(r.Ctx, r.UserID); derr != nil {
			h.log.Error("update password: delete", "user_id", r.UserID, "err", derr)
			return nil, errInternal
		}
		return &tg.BoolTrue{}, nil

	case *tg.PasswordKdfAlgoSHA256SHA256PBKDF2HMACSHA512iter100000SHA256ModPow:
		// Set or change: the client-computed verifier and its salts must be present.
		if len(algo.Salt1) == 0 || len(algo.Salt2) == 0 {
			return nil, errNewSaltInvalid
		}
		// The verifier is v padded to 256 bytes and must be a valid group element;
		// a degenerate v (e.g. 0) would make the SRP proof forgeable.
		if len(ns.NewPasswordHash) != srp.PadLen || !srp.ValidVerifier(ns.NewPasswordHash) {
			return nil, errNewPasswordBad
		}
		recoveryEmail := ""
		if h.recoveryEmailMode == config.RecoveryEmailContact {
			recoveryEmail = ns.Email
		}
		password := store.UserPassword{
			UserID:        r.UserID,
			Salt1:         algo.Salt1,
			Salt2:         algo.Salt2,
			Verifier:      ns.NewPasswordHash,
			Hint:          ns.Hint,
			RecoveryEmail: recoveryEmail,
			HasRecovery:   false,
		}
		if hasCur {
			if err := h.store.UpsertPassword(r.Ctx, password); err != nil {
				h.log.Error("update password: upsert", "user_id", r.UserID, "err", err)
				return nil, errInternal
			}
		} else {
			inserted, err := h.store.InsertPasswordIfAbsent(r.Ctx, password)
			if err != nil {
				h.log.Error("update password: insert", "user_id", r.UserID, "err", err)
				return nil, errInternal
			}
			if !inserted {
				return nil, errPasswordHashInvalid
			}
		}
		return &tg.BoolTrue{}, nil

	default:
		// No password change requested (no/unsupported new_algo). Never destructive:
		// leave the existing password untouched. Email/hint-only passthrough updates
		// are out of scope (recovery is Non-Goal), so this is an accepted no-op.
		return &tg.BoolTrue{}, nil
	}
}

// handleGetPasswordSettings serves account.getPasswordSettings: the stored
// recovery settings, gated behind a valid SRP proof of the current password.
func (h *handlers) handleGetPasswordSettings(r *mtproto.Request) (bin.Encoder, error) {
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	var req tg.AccountGetPasswordSettingsRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	proof, ok := req.Password.(*tg.InputCheckPasswordSRP)
	if !ok {
		return nil, errPasswordHashInvalid
	}
	uid, rpc := h.consumeAndVerifyWithRateLimit(r.Ctx, mtproto.AuthKeyIDInt64(r.AuthKeyID), proof, r.UserID)
	if rpc != nil {
		return nil, rpc
	}
	if uid != r.UserID {
		return nil, errPasswordHashInvalid
	}
	settings := &tg.AccountPasswordSettings{}
	if h.recoveryEmailMode == config.RecoveryEmailContact {
		pw, hasPw, err := h.store.PasswordByUser(r.Ctx, r.UserID)
		if err != nil {
			h.log.Error("get password settings: lookup", "user_id", r.UserID, "err", err)
			return nil, errInternal
		}
		if hasPw && pw.RecoveryEmail != "" {
			settings.SetEmail(pw.RecoveryEmail)
		}
	}
	return settings, nil
}
