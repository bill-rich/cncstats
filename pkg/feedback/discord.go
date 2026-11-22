package feedback

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// User is the part of a Discord account we keep.
type User struct {
	ID         string `json:"id"`
	Username   string `json:"username"`
	GlobalName string `json:"global_name"`
}

// DisplayName is the global display name, else the username.
func (u User) DisplayName() string {
	if u.GlobalName != "" {
		return u.GlobalName
	}
	return u.Username
}

type discordClient struct {
	cfg  Config
	http *http.Client
}

func newDiscordClient(cfg Config) *discordClient {
	return &discordClient{cfg: cfg, http: &http.Client{Timeout: 10 * time.Second}}
}

// AuthorizeURL builds the Discord authorize URL for the identify scope.
func (d *discordClient) AuthorizeURL(state string) string {
	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", d.cfg.DiscordClientID)
	q.Set("scope", "identify")
	q.Set("redirect_uri", d.cfg.DiscordRedirectURL)
	q.Set("state", state)
	q.Set("prompt", "none")
	sep := "?"
	if strings.Contains(d.cfg.DiscordAuthorizeURL, "?") {
		sep = "&"
	}
	return d.cfg.DiscordAuthorizeURL + sep + q.Encode()
}

// Exchange trades an authorization code for an access token. The token is not
// persisted anywhere.
func (d *discordClient) Exchange(ctx context.Context, code string) (string, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", d.cfg.DiscordRedirectURL)
	form.Set("client_id", d.cfg.DiscordClientID)
	form.Set("client_secret", d.cfg.DiscordClientSecret)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(d.cfg.DiscordAPIBase, "/")+"/oauth2/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := d.http.Do(req)
	if err != nil {
		return "", errors.New("discord token request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("discord token endpoint returned status %d", resp.StatusCode)
	}
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return "", errors.New("discord token response unreadable")
	}
	if out.AccessToken == "" {
		return "", errors.New("discord token response had no access token")
	}
	return out.AccessToken, nil
}

// Me fetches the signed in user.
func (d *discordClient) Me(ctx context.Context, token string) (User, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		strings.TrimRight(d.cfg.DiscordAPIBase, "/")+"/users/@me", nil)
	if err != nil {
		return User{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := d.http.Do(req)
	if err != nil {
		return User{}, errors.New("discord user request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return User{}, fmt.Errorf("discord users/@me returned status %d", resp.StatusCode)
	}
	var u User
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&u); err != nil {
		return User{}, errors.New("discord user response unreadable")
	}
	if !idPattern.MatchString(u.ID) {
		return User{}, errors.New("discord user response had an invalid id")
	}
	return u, nil
}
