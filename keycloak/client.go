// Package keycloak is a small client for the Keycloak admin REST API.
//
// It authenticates with the client-credentials grant of a confidential client that has a service account
// (for example `meeting-service-admin` with the realm-management roles manage-users, view-users and query-groups)
// and covers what the services need: looking up, creating and deleting groups and managing group membership.
// Written against Keycloak 22; it only uses endpoints that exist there.
package keycloak

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

var (
	// ErrNotFound is returned when Keycloak answers 404.
	ErrNotFound = errors.New("keycloak: not found")
	// ErrConflict is returned when Keycloak answers 409, e.g. when a group with that name already exists.
	ErrConflict = errors.New("keycloak: conflict")
	// ErrNotConfigured is returned by ConfigFromEnv when a required variable is missing.
	ErrNotConfigured = errors.New("keycloak: not configured")
)

// tokenExpiryMargin renews the access token this long before it expires.
const tokenExpiryMargin = 30 * time.Second

// Config holds the connection settings of the admin client.
type Config struct {
	BaseURL      string // e.g. https://auth.swimresults.de (no /realms, no trailing slash needed)
	Realm        string // e.g. swimresults
	ClientID     string
	ClientSecret string
	HTTPClient   *http.Client // optional, defaults to a client with a 10 s timeout
}

// ConfigFromEnv reads <prefix>_URL, <prefix>_REALM, <prefix>_CLIENT_ID and <prefix>_CLIENT_SECRET,
// e.g. prefix "SR_MEETING_KEYCLOAK". It returns ErrNotConfigured (wrapped, naming the missing variables)
// when any of them is empty.
func ConfigFromEnv(prefix string) (Config, error) {
	cfg := Config{
		BaseURL:      strings.TrimSpace(os.Getenv(prefix + "_URL")),
		Realm:        strings.TrimSpace(os.Getenv(prefix + "_REALM")),
		ClientID:     strings.TrimSpace(os.Getenv(prefix + "_CLIENT_ID")),
		ClientSecret: strings.TrimSpace(os.Getenv(prefix + "_CLIENT_SECRET")),
	}

	var missing []string
	for name, value := range map[string]string{
		"_URL": cfg.BaseURL, "_REALM": cfg.Realm, "_CLIENT_ID": cfg.ClientID, "_CLIENT_SECRET": cfg.ClientSecret,
	} {
		if value == "" {
			missing = append(missing, prefix+name)
		}
	}
	if len(missing) > 0 {
		return Config{}, fmt.Errorf("%w: missing %s", ErrNotConfigured, strings.Join(missing, ", "))
	}
	return cfg, nil
}

// Group is the part of Keycloak's GroupRepresentation the services use.
type Group struct {
	ID         string              `json:"id,omitempty"`
	Name       string              `json:"name,omitempty"`
	Path       string              `json:"path,omitempty"`
	Attributes map[string][]string `json:"attributes,omitempty"`
	SubGroups  []Group             `json:"subGroups,omitempty"`
}

// Client talks to the Keycloak admin API. It is safe for concurrent use.
type Client struct {
	cfg  Config
	http *http.Client

	mu          sync.Mutex
	token       string
	tokenExpiry time.Time
}

// NewClient validates the config and returns a client. No request is made until the first call.
func NewClient(cfg Config) (*Client, error) {
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if cfg.BaseURL == "" || cfg.Realm == "" || cfg.ClientID == "" || cfg.ClientSecret == "" {
		return nil, fmt.Errorf("%w: base URL, realm, client id and client secret are required", ErrNotConfigured)
	}
	if _, err := url.ParseRequestURI(cfg.BaseURL); err != nil {
		return nil, fmt.Errorf("keycloak: invalid base URL: %w", err)
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	return &Client{cfg: cfg, http: httpClient}, nil
}

// GroupByPath returns the group at a path like "/manager/events/IESC25". ErrNotFound if it doesn't exist.
func (c *Client) GroupByPath(ctx context.Context, path string) (Group, error) {
	segments := strings.Split(strings.Trim(path, "/"), "/")
	for i, s := range segments {
		if s == "" {
			return Group{}, fmt.Errorf("keycloak: invalid group path %q", path)
		}
		segments[i] = url.PathEscape(s)
	}

	var group Group
	err := c.do(ctx, http.MethodGet, "/group-by-path/"+strings.Join(segments, "/"), nil, &group, nil)
	return group, err
}

// CreateChildGroup creates a subgroup of parentID and returns it with its new id.
// ErrConflict if the parent already has a child with that name.
func (c *Client) CreateChildGroup(ctx context.Context, parentID string, name string, attributes map[string][]string) (Group, error) {
	if name == "" || strings.Contains(name, "/") {
		return Group{}, fmt.Errorf("keycloak: invalid group name %q", name)
	}

	body := Group{Name: name, Attributes: attributes}
	var created Group
	var header http.Header
	if err := c.do(ctx, http.MethodPost, "/groups/"+url.PathEscape(parentID)+"/children", body, &created, &header); err != nil {
		return Group{}, err
	}

	// Keycloak answers 201 with a Location header; some versions also return the representation.
	if created.ID == "" {
		created.ID = lastPathSegment(header.Get("Location"))
	}
	if created.ID == "" {
		return Group{}, errors.New("keycloak: group created but no id returned")
	}
	created.Name = name
	if created.Attributes == nil {
		created.Attributes = attributes
	}
	return created, nil
}

// DeleteGroup deletes a group and its subgroups.
func (c *Client) DeleteGroup(ctx context.Context, groupID string) error {
	return c.do(ctx, http.MethodDelete, "/groups/"+url.PathEscape(groupID), nil, nil, nil)
}

// AddUserToGroup makes the user (Keycloak user id = token "sub") a direct member of the group.
func (c *Client) AddUserToGroup(ctx context.Context, userID string, groupID string) error {
	return c.do(ctx, http.MethodPut, "/users/"+url.PathEscape(userID)+"/groups/"+url.PathEscape(groupID), nil, nil, nil)
}

// RemoveUserFromGroup removes a direct membership.
func (c *Client) RemoveUserFromGroup(ctx context.Context, userID string, groupID string) error {
	return c.do(ctx, http.MethodDelete, "/users/"+url.PathEscape(userID)+"/groups/"+url.PathEscape(groupID), nil, nil, nil)
}

// do sends an admin API request. On 401 it drops the cached token and retries once.
func (c *Client) do(ctx context.Context, method string, path string, in any, out any, outHeader *http.Header) error {
	var payload []byte
	if in != nil {
		var err error
		if payload, err = json.Marshal(in); err != nil {
			return err
		}
	}

	for attempt := 0; ; attempt++ {
		token, err := c.accessToken(ctx)
		if err != nil {
			return err
		}

		req, err := http.NewRequestWithContext(ctx, method, c.adminURL()+path, bytes.NewReader(payload))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if in != nil {
			req.Header.Set("Content-Type", "application/json")
		}

		res, err := c.http.Do(req)
		if err != nil {
			return fmt.Errorf("keycloak: %s %s: %w", method, path, err)
		}

		if res.StatusCode == http.StatusUnauthorized && attempt == 0 {
			drain(res)
			c.invalidateToken()
			continue
		}

		defer drain(res)
		if outHeader != nil {
			*outHeader = res.Header
		}
		if err := statusError(method, path, res); err != nil {
			return err
		}
		if out != nil && res.StatusCode != http.StatusNoContent {
			data, err := io.ReadAll(res.Body)
			if err != nil {
				return err
			}
			if len(bytes.TrimSpace(data)) > 0 {
				if err := json.Unmarshal(data, out); err != nil {
					return fmt.Errorf("keycloak: %s %s: invalid response: %w", method, path, err)
				}
			}
		}
		return nil
	}
}

func (c *Client) adminURL() string {
	return c.cfg.BaseURL + "/admin/realms/" + url.PathEscape(c.cfg.Realm)
}

func (c *Client) tokenURL() string {
	return c.cfg.BaseURL + "/realms/" + url.PathEscape(c.cfg.Realm) + "/protocol/openid-connect/token"
}

// accessToken returns the cached service-account token or fetches a new one.
func (c *Client) accessToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.token != "" && time.Now().Before(c.tokenExpiry) {
		return c.token, nil
	}

	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {c.cfg.ClientID},
		"client_secret": {c.cfg.ClientSecret},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.tokenURL(), strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	res, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("keycloak: token request: %w", err)
	}
	defer drain(res)
	if res.StatusCode != http.StatusOK {
		// The body may echo request details; only the status is reported.
		return "", fmt.Errorf("keycloak: token request failed with status %d", res.StatusCode)
	}

	var body struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		return "", fmt.Errorf("keycloak: invalid token response: %w", err)
	}
	if body.AccessToken == "" {
		return "", errors.New("keycloak: token response without access_token")
	}

	lifetime := time.Duration(body.ExpiresIn) * time.Second
	if lifetime > 2*tokenExpiryMargin {
		lifetime -= tokenExpiryMargin
	} else {
		lifetime /= 2
	}
	c.token = body.AccessToken
	c.tokenExpiry = time.Now().Add(lifetime)
	return c.token, nil
}

func (c *Client) invalidateToken() {
	c.mu.Lock()
	c.token = ""
	c.mu.Unlock()
}

func statusError(method string, path string, res *http.Response) error {
	switch {
	case res.StatusCode >= 200 && res.StatusCode < 300:
		return nil
	case res.StatusCode == http.StatusNotFound:
		return fmt.Errorf("%w: %s %s", ErrNotFound, method, path)
	case res.StatusCode == http.StatusConflict:
		return fmt.Errorf("%w: %s %s", ErrConflict, method, path)
	default:
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return fmt.Errorf("keycloak: %s %s: status %d: %s", method, path, res.StatusCode, strings.TrimSpace(string(msg)))
	}
}

func lastPathSegment(location string) string {
	location = strings.TrimRight(location, "/")
	if i := strings.LastIndex(location, "/"); i >= 0 {
		return location[i+1:]
	}
	return ""
}

func drain(res *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16))
	_ = res.Body.Close()
}
