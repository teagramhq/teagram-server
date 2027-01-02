package api

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/config"
	"github.com/teagramhq/teagram-server/internal/mtproto"
	"github.com/teagramhq/teagram-server/internal/store"
)

const (
	appConfigHash       = 8
	emptyWallPapersHash = 1
	emptyChatThemesHash = 1
)

// newsFeed turns the News feed off: Desktop shows it when the key is absent. It
// is a hint to clients; the feed methods are not served.
const newsFeed = "disabled"

func (h *handlers) handleGetContentSettings(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.AccountGetContentSettingsRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	return &tg.AccountContentSettings{}, nil
}

func (h *handlers) handleGetGlobalPrivacySettings(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.AccountGetGlobalPrivacySettingsRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	return &tg.GlobalPrivacySettings{}, nil
}

func (h *handlers) handleGetThemes(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.AccountGetThemesRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	return &tg.AccountThemes{Themes: []tg.Theme{}}, nil
}

func (h *handlers) handleGetWallPapers(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.AccountGetWallPapersRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	if req.Hash == emptyWallPapersHash {
		return &tg.AccountWallPapersNotModified{}, nil
	}
	return &tg.AccountWallPapers{
		Hash:       emptyWallPapersHash,
		Wallpapers: []tg.WallPaperClass{},
	}, nil
}

func (h *handlers) handleGetChatThemes(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.AccountGetChatThemesRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	if r.UserID == 0 {
		return nil, errAuthKeyUnreg
	}
	if req.Hash == emptyChatThemesHash {
		return &tg.AccountThemesNotModified{}, nil
	}
	return &tg.AccountThemes{
		Hash:   emptyChatThemesHash,
		Themes: []tg.Theme{},
	}, nil
}

func (h *handlers) handleGetAppConfig(r *mtproto.Request) (bin.Encoder, error) {
	var req tg.HelpGetAppConfigRequest
	if err := req.Decode(r.BodyBuffer()); err != nil {
		return nil, errMethodNotImpl
	}
	// help.appConfig carries an extensible JSON object, so the registration mode
	// does not change the fixed TL response shape that stock clients decode.
	values := []tg.JSONObjectValue{{
		Key:   "chat_read_mark_expire_period",
		Value: &tg.JSONNumber{Value: store.ChatReadMarkExpirePeriod},
	}, {
		Key:   "chat_read_mark_size_threshold",
		Value: &tg.JSONNumber{Value: store.ChatReadMarkSizeThreshold},
	}, {
		Key:   "username_min_length",
		Value: &tg.JSONNumber{Value: usernameMinLength},
	}, {
		Key:   "username_max_length",
		Value: &tg.JSONNumber{Value: usernameMaxLength},
	}, {
		Key:   "username_pattern",
		Value: &tg.JSONString{Value: usernamePattern},
	}, {
		Key:   "display_name_max_length",
		Value: &tg.JSONNumber{Value: maxSignUpNameCodePoints},
	}, {
		Key:   "bio_max_length",
		Value: &tg.JSONNumber{Value: maxProfileAboutRunes},
	}, {
		Key:   "group_title_min_length",
		Value: &tg.JSONNumber{Value: minChatTitle},
	}, {
		Key:   "group_title_max_length",
		Value: &tg.JSONNumber{Value: maxChatTitle},
	}, {
		Key:   "group_about_max_length",
		Value: &tg.JSONNumber{Value: maxChatAbout},
	}, {
		Key:   "channel_title_min_length",
		Value: &tg.JSONNumber{Value: minChatTitle},
	}, {
		Key:   "channel_title_max_length",
		Value: &tg.JSONNumber{Value: maxChatTitle},
	}, {
		Key:   "channel_about_max_length",
		Value: &tg.JSONNumber{Value: maxChannelAbout},
	}, {
		Key:   "message_max_length",
		Value: &tg.JSONNumber{Value: messageLengthMax},
	}, {
		Key:   "caption_max_length",
		Value: &tg.JSONNumber{Value: captionLengthMax},
	}, {
		Key:   "upload_max_part_bytes",
		Value: &tg.JSONNumber{Value: store.MaxPartBytes},
	}, {
		Key:   "upload_max_file_bytes",
		Value: &tg.JSONNumber{Value: float64(h.maxFileBytes)},
	}, {
		Key:   "upload_max_fileparts_default",
		Value: &tg.JSONNumber{Value: float64(h.maxFileParts())},
	}, {
		Key:   "upload_max_fileparts_premium",
		Value: &tg.JSONNumber{Value: float64(h.maxFileParts())},
	}, {
		Key:   "dialog_filters_chats_limit_default",
		Value: &tg.JSONNumber{Value: 100},
	}, {
		Key:   "dialog_filters_enabled",
		Value: &tg.JSONBool{Value: true},
	}, {
		Key:   "dialog_filters_limit_default",
		Value: &tg.JSONNumber{Value: 10},
	}, {
		Key:   "dialog_filters_tooltip",
		Value: &tg.JSONBool{Value: false},
	}, {
		Key:   "dialogs_folder_pinned_limit_default",
		Value: &tg.JSONNumber{Value: 100},
	}, {
		Key:   "dialogs_pinned_limit_default",
		Value: &tg.JSONNumber{Value: 5},
	}, {
		Key:   "registration_mode",
		Value: &tg.JSONString{Value: string(h.registrationMode)},
	}, {
		Key:   "user_invites_enabled",
		Value: &tg.JSONBool{Value: h.registrationMode == config.RegistrationInvite && h.userInviteQuota > 0},
	}, {
		Key:   "user_invite_quota",
		Value: &tg.JSONNumber{Value: float64(h.userInviteQuota)},
	}, {
		Key:   "sticker_import_mode",
		Value: &tg.JSONString{Value: string(h.stickerImportMode)},
	}, {
		Key:   "news_feed",
		Value: &tg.JSONString{Value: newsFeed},
	}, {
		Key:   "reactions_uniq_max",
		Value: &tg.JSONNumber{Value: 11},
	}, {
		Key:   "reactions_user_max_default",
		Value: &tg.JSONNumber{Value: 1},
	}, {
		Key:   "reactions_user_max_premium",
		Value: &tg.JSONNumber{Value: 1},
	}}
	if h.turnstileSiteKey != "" && h.turnstileVerifier != nil {
		values = append(values, tg.JSONObjectValue{
			Key: "turnstile",
			Value: &tg.JSONObject{Value: []tg.JSONObjectValue{{
				Key:   "site_key",
				Value: &tg.JSONString{Value: h.turnstileSiteKey},
			}}},
		})
	}
	return &tg.HelpAppConfig{
		Hash:   appConfigHashForListenerSettings(h.maxFileBytes, h.registrationMode, h.userInviteQuota),
		Config: &tg.JSONObject{Value: values},
	}, nil
}

func appConfigHashForListenerSettings(maxFileBytes int64, mode config.RegistrationMode, userInviteQuota int) int {
	if maxFileBytes <= 0 {
		maxFileBytes = 0
	}
	var encoded [8]byte
	binary.LittleEndian.PutUint64(encoded[:], uint64(maxFileBytes))
	input := fmt.Sprintf("%x\x00%s\x00%d\x00%s", encoded, mode, userInviteQuota, newsFeed)
	hash := crc32.ChecksumIEEE([]byte(input)) & 0x7fffffff
	if int(hash) == appConfigHash {
		hash++
	}
	return int(hash)
}
