package keycloak

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeKeycloak is a minimal stand-in for the Keycloak endpoints the client uses.
type fakeKeycloak struct {
	mu           sync.Mutex
	tokenCalls   int
	issued       []string
	rejectTokens map[string]bool // tokens answered with 401 by the admin API
	groups       map[string]Group
	children     map[string][]string // parent id -> child ids
	members      map[string]map[string]bool
	nextID       int
}

func newFake() *fakeKeycloak {
	f := &fakeKeycloak{
		rejectTokens: map[string]bool{},
		groups:       map[string]Group{},
		children:     map[string][]string{},
		members:      map[string]map[string]bool{},
	}
	f.groups["g-manager"] = Group{ID: "g-manager", Name: "manager", Path: "/manager"}
	f.groups["g-events"] = Group{ID: "g-events", Name: "events", Path: "/manager/events"}
	f.children["g-manager"] = []string{"g-events"}
	return f
}

func (f *fakeKeycloak) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("POST /realms/swimresults/protocol/openid-connect/token", func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		if r.Form.Get("grant_type") != "client_credentials" || r.Form.Get("client_id") != "svc" || r.Form.Get("client_secret") != "secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		f.tokenCalls++
		token := "token-" + string(rune('0'+f.tokenCalls))
		f.issued = append(f.issued, token)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": token, "expires_in": 300})
	})

	admin := http.NewServeMux()
	admin.HandleFunc("GET /admin/realms/swimresults/group-by-path/{path...}", func(w http.ResponseWriter, r *http.Request) {
		path := "/" + r.PathValue("path")
		for _, g := range f.groups {
			if g.Path == path {
				_ = json.NewEncoder(w).Encode(g)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	})
	admin.HandleFunc("POST /admin/realms/swimresults/groups/{id}/children", func(w http.ResponseWriter, r *http.Request) {
		parent, ok := f.groups[r.PathValue("id")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var g Group
		require.NoError(t, json.NewDecoder(r.Body).Decode(&g))
		for _, id := range f.children[parent.ID] {
			if f.groups[id].Name == g.Name {
				w.WriteHeader(http.StatusConflict)
				return
			}
		}
		f.nextID++
		g.ID = "new-" + string(rune('0'+f.nextID))
		g.Path = parent.Path + "/" + g.Name
		f.groups[g.ID] = g
		f.children[parent.ID] = append(f.children[parent.ID], g.ID)
		w.Header().Set("Location", "http://kc/admin/realms/swimresults/groups/"+g.ID)
		w.WriteHeader(http.StatusCreated)
	})
	admin.HandleFunc("DELETE /admin/realms/swimresults/groups/{id}", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := f.groups[r.PathValue("id")]; !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		delete(f.groups, r.PathValue("id"))
		w.WriteHeader(http.StatusNoContent)
	})
	admin.HandleFunc("PUT /admin/realms/swimresults/users/{user}/groups/{group}", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := f.groups[r.PathValue("group")]; !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if f.members[r.PathValue("group")] == nil {
			f.members[r.PathValue("group")] = map[string]bool{}
		}
		f.members[r.PathValue("group")][r.PathValue("user")] = true
		w.WriteHeader(http.StatusNoContent)
	})
	admin.HandleFunc("DELETE /admin/realms/swimresults/users/{user}/groups/{group}", func(w http.ResponseWriter, r *http.Request) {
		delete(f.members[r.PathValue("group")], r.PathValue("user"))
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("/admin/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		token := r.Header.Get("Authorization")
		valid := false
		for _, issued := range f.issued {
			if token == "Bearer "+issued && !f.rejectTokens[issued] {
				valid = true
			}
		}
		f.mu.Unlock()
		if !valid {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		admin.ServeHTTP(w, r)
	})
	return mux
}

func newTestClient(t *testing.T, f *fakeKeycloak) *Client {
	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)
	c, err := NewClient(Config{BaseURL: srv.URL + "/", Realm: "swimresults", ClientID: "svc", ClientSecret: "secret"})
	require.NoError(t, err)
	return c
}

func TestCreateGroupAndMembership(t *testing.T) {
	f := newFake()
	c := newTestClient(t, f)
	ctx := context.Background()

	parent, err := c.GroupByPath(ctx, "/manager/events")
	require.NoError(t, err)
	assert.Equal(t, "g-events", parent.ID)

	_, err = c.GroupByPath(ctx, "/manager/events/TEST26")
	assert.ErrorIs(t, err, ErrNotFound)

	created, err := c.CreateChildGroup(ctx, parent.ID, "TEST26", map[string][]string{"meeting": {"TEST26"}})
	require.NoError(t, err)
	assert.Equal(t, "new-1", created.ID)
	assert.Equal(t, "TEST26", created.Name)
	assert.Equal(t, []string{"TEST26"}, f.groups["new-1"].Attributes["meeting"])

	_, err = c.CreateChildGroup(ctx, parent.ID, "TEST26", nil)
	assert.ErrorIs(t, err, ErrConflict)

	found, err := c.GroupByPath(ctx, "manager/events/TEST26")
	require.NoError(t, err)
	assert.Equal(t, created.ID, found.ID)

	require.NoError(t, c.AddUserToGroup(ctx, "user-1", created.ID))
	assert.True(t, f.members[created.ID]["user-1"])
	require.NoError(t, c.RemoveUserFromGroup(ctx, "user-1", created.ID))
	assert.False(t, f.members[created.ID]["user-1"])

	require.NoError(t, c.DeleteGroup(ctx, created.ID))
	assert.ErrorIs(t, c.DeleteGroup(ctx, created.ID), ErrNotFound)

	assert.Equal(t, 1, f.tokenCalls, "token is cached across calls")
}

func TestInvalidNames(t *testing.T) {
	c := newTestClient(t, newFake())
	_, err := c.CreateChildGroup(context.Background(), "g-events", "A/B", nil)
	assert.Error(t, err)
	_, err = c.CreateChildGroup(context.Background(), "g-events", "", nil)
	assert.Error(t, err)
	_, err = c.GroupByPath(context.Background(), "/manager//x")
	assert.Error(t, err)
}

func TestRetriesOnceWithNewTokenAfter401(t *testing.T) {
	f := newFake()
	c := newTestClient(t, f)
	ctx := context.Background()

	_, err := c.GroupByPath(ctx, "/manager")
	require.NoError(t, err)

	f.mu.Lock()
	f.rejectTokens[f.issued[0]] = true // e.g. token revoked
	f.mu.Unlock()

	_, err = c.GroupByPath(ctx, "/manager")
	require.NoError(t, err)
	assert.Equal(t, 2, f.tokenCalls)
}

func TestWrongCredentials(t *testing.T) {
	f := newFake()
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	c, err := NewClient(Config{BaseURL: srv.URL, Realm: "swimresults", ClientID: "svc", ClientSecret: "wrong"})
	require.NoError(t, err)

	_, err = c.GroupByPath(context.Background(), "/manager")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "wrong", "secret must not leak into errors")
}

func TestConfig(t *testing.T) {
	_, err := NewClient(Config{BaseURL: "https://kc", Realm: "r", ClientID: "c"})
	assert.True(t, errors.Is(err, ErrNotConfigured))

	t.Setenv("SR_TEST_KEYCLOAK_URL", "https://kc")
	t.Setenv("SR_TEST_KEYCLOAK_REALM", "r")
	t.Setenv("SR_TEST_KEYCLOAK_CLIENT_ID", "c")
	t.Setenv("SR_TEST_KEYCLOAK_CLIENT_SECRET", "")
	_, err = ConfigFromEnv("SR_TEST_KEYCLOAK")
	assert.ErrorIs(t, err, ErrNotConfigured)
	assert.Contains(t, err.Error(), "SR_TEST_KEYCLOAK_CLIENT_SECRET")

	t.Setenv("SR_TEST_KEYCLOAK_CLIENT_SECRET", "s")
	cfg, err := ConfigFromEnv("SR_TEST_KEYCLOAK")
	require.NoError(t, err)
	assert.Equal(t, "https://kc", cfg.BaseURL)
}
