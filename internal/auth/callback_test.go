package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/fhavrlent/wherehouse/internal/config"
	"github.com/fhavrlent/wherehouse/internal/db"
	"github.com/fhavrlent/wherehouse/internal/store"
)

// A refused sign-in ends the person's API tokens, unless their groups
// couldn't be read.
func TestRefusedSignInDeletesTokens(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// What the provider answers with: groups in the ID token, and userinfo.
	var groups []string
	userInfo := true
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		reply := func(v any) { json.NewEncoder(w).Encode(v) }
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			reply(map[string]any{"issuer": srv.URL, "authorization_endpoint": srv.URL + "/authorize",
				"token_endpoint": srv.URL + "/token", "jwks_uri": srv.URL + "/keys", "userinfo_endpoint": srv.URL + "/userinfo"})
		case "/keys":
			reply(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, Algorithm: "RS256", Use: "sig"}}})
		case "/token":
			claims := map[string]any{"iss": srv.URL, "sub": "s", "aud": "app", "nonce": "n",
				"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix()}
			if groups != nil {
				claims["groups"] = groups
			}
			payload, _ := json.Marshal(claims)
			signed, _ := signer.Sign(payload)
			idToken, _ := signed.CompactSerialize()
			reply(map[string]any{"access_token": "a", "token_type": "Bearer", "id_token": idToken})
		case "/userinfo":
			if !userInfo {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			reply(map[string]any{"sub": "s"})
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	database, err := db.Open(filepath.Join(t.TempDir(), "wherehouse.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	st := store.New(database, make([]byte, 32))
	a := New(&config.Config{AppURL: &url.URL{Scheme: "http", Host: "wherehouse.test"},
		OIDC: config.OIDC{Issuer: srv.URL, ClientID: "app", GroupsClaim: "groups", AllowedGroups: []string{"household"}}},
		st, make([]byte, 32))
	user, err := st.UpsertUser(ctx, store.UpsertUser{Issuer: srv.URL, Subject: "s"})
	if err != nil {
		t.Fatal(err)
	}
	hh, err := st.CreateHousehold(ctx, user.ID, "Home", "CZK")
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := st.CreateToken(ctx, user.ID, hh, "app")
	if err != nil {
		t.Fatal(err)
	}

	signIn := func() {
		t.Helper()
		flow, _ := json.Marshal(flowState{State: "st", Nonce: "n", Verifier: "v"})
		req := httptest.NewRequest("GET", "/auth/callback?state=st&code=c", nil)
		req.AddCookie(&http.Cookie{Name: flowCookie, Value: base64.RawURLEncoding.EncodeToString(flow)})
		rec := httptest.NewRecorder()
		a.Callback(rec, req)
		if loc := rec.Header().Get("Location"); loc != "/login?error=notAllowed" {
			t.Fatalf("redirected to %q", loc)
		}
	}

	userInfo = false
	signIn() // no groups to be seen anywhere
	if _, _, err := st.TokenUser(ctx, token); err != nil {
		t.Fatalf("token after a sign-in without groups: %v", err)
	}
	groups = []string{"other"}
	signIn()
	if _, _, err := st.TokenUser(ctx, token); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("token after a refused sign-in: %v", err)
	}
}
