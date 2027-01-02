package api_test

import (
	"testing"

	"github.com/gotd/td/tg"

	"github.com/teagramhq/teagram-server/internal/api"
	"github.com/teagramhq/teagram-server/internal/config"
)

func TestAppConfigTurnsNewsFeedOffForEveryConnection(t *testing.T) {
	t.Parallel()
	// The hash this listener's settings had before news_feed was advertised. A
	// client holding that config has to see a different one.
	const hashWithoutNewsFeed = 64028123

	for _, userID := range []int64{0, 1} {
		result, err := api.GetAppConfigForTestWithInviteSettings(userID, config.RegistrationInvite, 5)
		if err != nil {
			t.Fatalf("help.getAppConfig: %v", err)
		}
		appConfig, ok := result.(*tg.HelpAppConfig)
		if !ok {
			t.Fatalf("response = %T, want *tg.HelpAppConfig", result)
		}
		if appConfig.Hash == hashWithoutNewsFeed {
			t.Errorf("app config hash = %d, unchanged from the config without news_feed", appConfig.Hash)
		}
		object, ok := appConfig.Config.(*tg.JSONObject)
		if !ok {
			t.Fatalf("config = %T, want JSON object", appConfig.Config)
		}
		var values []tg.JSONValueClass
		for _, value := range object.Value {
			if value.Key == "news_feed" {
				values = append(values, value.Value)
			}
		}
		if len(values) != 1 {
			t.Fatalf("user %d: news_feed entries = %d, want 1", userID, len(values))
		}
		if got, ok := values[0].(*tg.JSONString); !ok || got.Value != "disabled" {
			t.Errorf("user %d: news_feed = %#v, want the string disabled", userID, values[0])
		}
	}
}
