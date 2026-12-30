package inboxslack

import (
	"encoding/json"
	"net/url"
	"strings"
)

// Manifest is the Slack app this package needs, for Slack's "create an app
// from a manifest": a bot with direct messages and a Home tab, and Socket
// Mode, so Slack calls no address of the gateway. The app-level token
// (scope connections:write) is made by hand; a manifest cannot hold it.
func Manifest() map[string]any {
	return map[string]any{
		"display_information": map[string]any{
			"name": "Toolyard", "description": "Your toolyard Inbox: agents ask, you answer here.", "background_color": "#1f2430",
		},
		"features": map[string]any{
			"app_home": map[string]any{"home_tab_enabled": true, "messages_tab_enabled": true, "messages_tab_read_only_enabled": true},
			"bot_user": map[string]any{"display_name": "Toolyard", "always_online": true},
		},
		"oauth_config": map[string]any{"scopes": map[string]any{"bot": Scopes}},
		"settings": map[string]any{
			"event_subscriptions":    map[string]any{"bot_events": []string{"app_home_opened"}},
			"interactivity":          map[string]any{"is_enabled": true},
			"org_deploy_enabled":     false,
			"socket_mode_enabled":    true,
			"token_rotation_enabled": false,
		},
	}
}

// ManifestURL opens Slack's page to create the app, filled in.
func ManifestURL() string {
	b, _ := json.Marshal(Manifest())
	q := url.Values{"new_app": {"1"}, "manifest_json": {string(b)}}.Encode()
	// "%20" is a space for every reader of a link; "+" only for some.
	return "https://api.slack.com/apps?" + strings.ReplaceAll(q, "+", "%20")
}
