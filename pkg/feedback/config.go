// Package feedback lets players sign in with Discord, file bug reports and
// feature requests as Linear issues in a dedicated outside requests state, and
// follow their status. It touches nothing the game simulation reads.
package feedback

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/bill-rich/cncstats/pkg/logfile"
)

// Config holds the feedback settings, read once at startup.
type Config struct {
	DiscordClientID     string
	DiscordClientSecret string
	DiscordRedirectURL  string
	SessionKey          string
	LinearAPIKey        string
	LinearTeamID        string
	LinearStateID       string
	LinearLabelID       string // optional
	Dir                 string

	// Overridable so tests can point at httptest servers.
	DiscordAPIBase      string
	DiscordAuthorizeURL string
	LinearAPIURL        string
}

const (
	defaultDiscordAPIBase  = "https://discord.com/api"
	defaultDiscordAuthURL  = "https://discord.com/oauth2/authorize"
	defaultLinearAPIURL    = "https://api.linear.app/graphql"
	minSessionKeyBytes     = 32
	disabledMessage        = "Feedback is not configured on this server"
	sessionKeyEnv          = "FEEDBACK_SESSION_KEY"
	feedbackDirEnvVariable = "FEEDBACK_DIR"
)

// LoadConfig reads the environment. The second result lists the names of the
// required variables that are missing (or, for the session key, too short).
// Values are never reported.
func LoadConfig() (Config, []string) {
	cfg := Config{
		DiscordAPIBase:      defaultDiscordAPIBase,
		DiscordAuthorizeURL: defaultDiscordAuthURL,
		LinearAPIURL:        defaultLinearAPIURL,
	}
	var missing []string
	req := func(name string, dst *string) {
		v := strings.TrimSpace(os.Getenv(name))
		if v == "" {
			missing = append(missing, name)
			return
		}
		*dst = v
	}
	req("DISCORD_CLIENT_ID", &cfg.DiscordClientID)
	req("DISCORD_CLIENT_SECRET", &cfg.DiscordClientSecret)
	req("DISCORD_REDIRECT_URL", &cfg.DiscordRedirectURL)
	// The key is used as is (not trimmed) so its byte length is what the
	// operator configured.
	cfg.SessionKey = os.Getenv(sessionKeyEnv)
	if len(cfg.SessionKey) < minSessionKeyBytes {
		missing = append(missing, sessionKeyEnv)
		cfg.SessionKey = ""
	}
	req("LINEAR_API_KEY", &cfg.LinearAPIKey)
	req("LINEAR_REQUEST_TEAM_ID", &cfg.LinearTeamID)
	req("LINEAR_REQUEST_STATE_ID", &cfg.LinearStateID)
	cfg.LinearLabelID = strings.TrimSpace(os.Getenv("LINEAR_REQUEST_LABEL_ID"))

	cfg.Dir = strings.TrimSpace(os.Getenv(feedbackDirEnvVariable))
	if cfg.Dir == "" {
		cfg.Dir = filepath.Join(logfile.LogsDir, "feedback")
	}
	return cfg, missing
}
