package secret

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	vaultapi "github.com/hashicorp/vault/api"
)

// fakeVault is a minimal Vault: create-orphan, lookup-self, secret-id generation and AppRole login.
type fakeVault struct {
	mu sync.Mutex

	leaseSeconds int
	failCreate   bool
	failLogin    bool
	failSecretID bool
	lookupData   map[string]interface{}

	orphanSeq, loginSeq, secretIDSeq int
	createTokens                     []string // X-Vault-Token seen on create-orphan
	createBodies                     []map[string]interface{}
	secretIDTokens                   []string // X-Vault-Token seen on secret-id calls
	loginBodies                      []map[string]interface{}
	paths                            []string
	namespaces                       []string
}

func (f *fakeVault) snapshot() (loginSeq int, secretIDTokens []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.loginSeq, append([]string(nil), f.secretIDTokens...)
}

func (f *fakeVault) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.paths = append(f.paths, r.URL.Path)
	f.namespaces = append(f.namespaces, r.Header.Get("X-Vault-Namespace"))

	var body map[string]interface{}
	if b, _ := io.ReadAll(r.Body); len(b) > 0 {
		_ = json.Unmarshal(b, &body)
	}

	deny := func() {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"errors":["permission denied"]}`))
	}
	reply := func(v interface{}) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}

	switch {
	case strings.HasSuffix(r.URL.Path, "/create-orphan"):
		f.createTokens = append(f.createTokens, r.Header.Get("X-Vault-Token"))
		f.createBodies = append(f.createBodies, body)
		if f.failCreate {
			deny()
			return
		}
		f.orphanSeq++
		reply(map[string]interface{}{"auth": map[string]interface{}{
			"client_token": "orphan-" + itoa(f.orphanSeq), "lease_duration": f.leaseSeconds,
		}})
	case strings.HasSuffix(r.URL.Path, "/lookup-self"):
		reply(map[string]interface{}{"data": f.lookupData})
	case strings.HasSuffix(r.URL.Path, "/secret-id"):
		f.secretIDTokens = append(f.secretIDTokens, r.Header.Get("X-Vault-Token"))
		if f.failSecretID {
			deny()
			return
		}
		f.secretIDSeq++
		reply(map[string]interface{}{"data": map[string]interface{}{"secret_id": "sid-" + itoa(f.secretIDSeq)}})
	case strings.HasSuffix(r.URL.Path, "/login"):
		f.loginBodies = append(f.loginBodies, body)
		if f.failLogin {
			deny()
			return
		}
		f.loginSeq++
		reply(map[string]interface{}{"auth": map[string]interface{}{
			"client_token": "client-" + itoa(f.loginSeq), "lease_duration": f.leaseSeconds, "renewable": true,
		}})
	default:
		http.NotFound(w, r)
	}
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// setupApprole starts a fake Vault and points the AppRole env vars at it.
func setupApprole(t *testing.T) (*fakeVault, string, *vaultapi.Client) {
	t.Helper()

	f := &fakeVault{leaseSeconds: 3600}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)

	for _, k := range []string{"VAULT_TOKEN", "VAULT_TOKEN_FILE", envAppRoleMount, envSecretIDPath,
		envOrphanRequest, envOrphanRequestFile, envFetchTokenFile, "VAULT_NAMESPACE"} {
		t.Setenv(k, "")
	}
	t.Setenv("VAULT_ADDR", srv.URL)
	t.Setenv(envRoleID, "role-123")
	t.Setenv(envAppRoleRoleName, "myrole")
	t.Setenv(envFetchToken, "orphan-0")

	tokenFile := filepath.Join(t.TempDir(), "orphan.token")
	t.Setenv(envFetchTokenFile, tokenFile)

	main, err := vaultapi.NewClient(vaultapi.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	main.ClearToken()
	return f, tokenFile, main
}

func testLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// startCtx returns a context that is canceled (stopping the loops) before the fake server closes.
func startCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return ctx
}

func TestAppRoleStartupRotatesThenLogsIn(t *testing.T) {
	f, tokenFile, _ := setupApprole(t)
	t.Setenv("VAULT_NAMESPACE", "team/ns")
	t.Setenv(envOrphanRequest, `{"policies":["secret_id_pol"],"meta":{"reason":"test"},"ttl":"60m"}`)

	// main must be built after VAULT_NAMESPACE so it picks the namespace up too.
	main, _ := vaultapi.NewClient(vaultapi.DefaultConfig())
	main.ClearToken()

	if err := startAppRole(startCtx(t), main, testLogger()); err != nil {
		t.Fatalf("startAppRole: %v", err)
	}

	if got := main.Token(); got != "client-1" {
		t.Errorf("client token = %q, want client-1", got)
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if !reflect.DeepEqual(f.createTokens, []string{"orphan-0"}) {
		t.Errorf("create-orphan called with tokens %v, want [orphan-0]", f.createTokens)
	}
	wantBody := map[string]interface{}{
		"policies": []interface{}{"secret_id_pol"}, "meta": map[string]interface{}{"reason": "test"}, "ttl": "60m",
	}
	if !reflect.DeepEqual(f.createBodies[0], wantBody) {
		t.Errorf("create-orphan body = %v, want %v", f.createBodies[0], wantBody)
	}
	if !reflect.DeepEqual(f.secretIDTokens, []string{"orphan-1"}) {
		t.Errorf("secret-id fetched with %v, want the rotated token [orphan-1]", f.secretIDTokens)
	}
	wantLogin := map[string]interface{}{"role_id": "role-123", "secret_id": "sid-1"}
	if !reflect.DeepEqual(f.loginBodies[0], wantLogin) {
		t.Errorf("login body = %v, want %v", f.loginBodies[0], wantLogin)
	}
	if !reflect.DeepEqual(f.paths[:1], []string{"/v1/auth/token/create-orphan"}) ||
		f.paths[1] != "/v1/auth/approle/role/myrole/secret-id" || f.paths[2] != "/v1/auth/approle/login" {
		t.Errorf("unexpected request paths %v", f.paths)
	}
	for _, ns := range f.namespaces {
		if ns != "team/ns" {
			t.Errorf("X-Vault-Namespace = %q, want team/ns", ns)
		}
	}

	data, err := os.ReadFile(tokenFile)
	if err != nil || strings.TrimSpace(string(data)) != "orphan-1" {
		t.Errorf("token file = %q (err %v), want orphan-1", data, err)
	}
}

func TestAppRoleCustomPaths(t *testing.T) {
	f, _, main := setupApprole(t)
	// Leading and trailing slashes are trimmed. The fake routes on path suffix, so the custom path ends in /secret-id.
	t.Setenv(envSecretIDPath, "/auth/corp/role/x/secret-id/")
	t.Setenv(envAppRoleMount, "corp")
	t.Setenv(envOrphanRequest, `{"policies":["p"]}`)

	if err := startAppRole(startCtx(t), main, testLogger()); err != nil {
		t.Fatalf("startAppRole: %v", err)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.paths[1] != "/v1/auth/corp/role/x/secret-id" {
		t.Errorf("secret-id path = %q, want /v1/auth/corp/role/x/secret-id", f.paths[1])
	}
	if f.paths[2] != "/v1/auth/corp/login" {
		t.Errorf("login path = %q, want /v1/auth/corp/login", f.paths[2])
	}
}

func TestAppRoleDerivesOrphanRequestFromLookupSelf(t *testing.T) {
	f, _, main := setupApprole(t)
	f.lookupData = map[string]interface{}{
		"policies":     []interface{}{"default", "approle_secret_id_pol"},
		"creation_ttl": 259200,
		"meta":         map[string]interface{}{"creation_user": "u1"},
	}

	if err := startAppRole(startCtx(t), main, testLogger()); err != nil {
		t.Fatalf("startAppRole: %v", err)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	want := map[string]interface{}{
		"policies": []interface{}{"default", "approle_secret_id_pol"},
		"ttl":      "259200s",
		"meta":     map[string]interface{}{"creation_user": "u1"},
	}
	if !reflect.DeepEqual(f.createBodies[0], want) {
		t.Errorf("derived create-orphan body = %v, want %v", f.createBodies[0], want)
	}
}

func TestAppRoleReloginBeforeLeaseEnds(t *testing.T) {
	old := approleMinSleep
	approleMinSleep = 10 * time.Millisecond
	t.Cleanup(func() { approleMinSleep = old })

	f, _, main := setupApprole(t)
	t.Setenv(envOrphanRequest, `{"policies":["p"]}`)
	f.leaseSeconds = 1 // half = 500ms

	if err := startAppRole(startCtx(t), main, testLogger()); err != nil {
		t.Fatalf("startAppRole: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		logins, tokens := f.snapshot()
		if logins >= 2 && len(tokens) >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no second login within 5s (logins=%d)", logins)
		}
		time.Sleep(20 * time.Millisecond)
	}

	if tok := main.Token(); !strings.HasPrefix(tok, "client-") || tok == "client-1" {
		t.Errorf("client token = %q, want a token from a later login", tok)
	}
}

func TestAppRoleOrphanRotationFailureIsNotFatal(t *testing.T) {
	f, _, main := setupApprole(t)
	t.Setenv(envOrphanRequest, `{"policies":["p"]}`)
	f.failCreate = true

	if err := startAppRole(startCtx(t), main, testLogger()); err != nil {
		t.Fatalf("startAppRole should survive a failed rotation: %v", err)
	}
	if main.Token() != "client-1" {
		t.Errorf("client token = %q, want client-1", main.Token())
	}
	if _, tokens := f.snapshot(); !reflect.DeepEqual(tokens, []string{"orphan-0"}) {
		t.Errorf("secret-id fetched with %v, want the supplied token [orphan-0]", tokens)
	}
}

func TestAppRoleLoginFailureIsFatal(t *testing.T) {
	f, _, main := setupApprole(t)
	t.Setenv(envOrphanRequest, `{"policies":["p"]}`)
	f.failLogin = true

	if err := startAppRole(startCtx(t), main, testLogger()); err == nil {
		t.Fatal("startAppRole succeeded although login was denied")
	}
}

func TestAppRoleSecretIDFailureIsFatal(t *testing.T) {
	f, _, main := setupApprole(t)
	t.Setenv(envOrphanRequest, `{"policies":["p"]}`)
	f.failSecretID = true

	if err := startAppRole(startCtx(t), main, testLogger()); err == nil {
		t.Fatal("startAppRole succeeded although the secret-id fetch was denied")
	}
}

func TestAppRoleWithoutTokenFileKeepsTokenInMemory(t *testing.T) {
	f, _, main := setupApprole(t)
	t.Setenv(envFetchTokenFile, "")
	t.Setenv(envOrphanRequest, `{"policies":["p"]}`)

	if err := startAppRole(startCtx(t), main, testLogger()); err != nil {
		t.Fatalf("startAppRole: %v", err)
	}
	if _, tokens := f.snapshot(); !reflect.DeepEqual(tokens, []string{"orphan-1"}) {
		t.Errorf("secret-id fetched with %v, want [orphan-1]", tokens)
	}
}

func TestLoadAppRoleConfig(t *testing.T) {
	clear := func(t *testing.T) {
		for _, k := range []string{envRoleID, envAppRoleRoleName, envAppRoleMount, envSecretIDPath, envFetchToken,
			envFetchTokenFile, envOrphanRequest, envOrphanRequestFile} {
			t.Setenv(k, "")
		}
		t.Setenv(envRoleID, "r")
	}

	t.Run("missing role name", func(t *testing.T) {
		clear(t)
		t.Setenv(envFetchToken, "t")
		if _, err := loadAppRoleConfig(); err == nil {
			t.Error("expected an error without a role name or secret-id path")
		}
	})

	t.Run("missing token", func(t *testing.T) {
		clear(t)
		t.Setenv(envAppRoleRoleName, "role")
		if _, err := loadAppRoleConfig(); err == nil {
			t.Error("expected an error without a fetch token")
		}
	})

	t.Run("defaults", func(t *testing.T) {
		clear(t)
		t.Setenv(envAppRoleRoleName, "role")
		t.Setenv(envFetchToken, "t")
		cfg, err := loadAppRoleConfig()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.secretIDPath != "auth/approle/role/role/secret-id" || cfg.loginPath != "auth/approle/login" {
			t.Errorf("paths = %q / %q", cfg.secretIDPath, cfg.loginPath)
		}
		if cfg.orphanRequest != nil {
			t.Errorf("orphanRequest = %v, want nil (derived later)", cfg.orphanRequest)
		}
	})

	t.Run("token file beats env, missing file falls back", func(t *testing.T) {
		clear(t)
		t.Setenv(envAppRoleRoleName, "role")
		t.Setenv(envFetchToken, "from-env")
		file := filepath.Join(t.TempDir(), "tok")
		t.Setenv(envFetchTokenFile, file)

		cfg, err := loadAppRoleConfig()
		if err != nil || cfg.initialToken != "from-env" {
			t.Fatalf("missing file: token %q, err %v; want from-env", cfg.initialToken, err)
		}

		if err := os.WriteFile(file, []byte("from-file\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if cfg, err = loadAppRoleConfig(); err != nil || cfg.initialToken != "from-file" {
			t.Fatalf("with file: token %q, err %v; want from-file", cfg.initialToken, err)
		}
	})

	t.Run("invalid request json", func(t *testing.T) {
		clear(t)
		t.Setenv(envAppRoleRoleName, "role")
		t.Setenv(envFetchToken, "t")
		t.Setenv(envOrphanRequest, `{not json`)
		if _, err := loadAppRoleConfig(); err == nil {
			t.Error("expected an error for invalid request JSON")
		}
	})

	t.Run("request from file", func(t *testing.T) {
		clear(t)
		t.Setenv(envAppRoleRoleName, "role")
		t.Setenv(envFetchToken, "t")
		file := filepath.Join(t.TempDir(), "req.json")
		if err := os.WriteFile(file, []byte(`{"policies":["a"],"ttl":"60m"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv(envOrphanRequestFile, file)
		cfg, err := loadAppRoleConfig()
		if err != nil || cfg.orphanRequest["ttl"] != "60m" {
			t.Fatalf("request = %v, err %v", cfg.orphanRequest, err)
		}
	})
}

func TestDeriveOrphanRequest(t *testing.T) {
	got, err := deriveOrphanRequest(map[string]interface{}{
		"policies":     []interface{}{"default", "p"},
		"creation_ttl": json.Number("3600"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if got["ttl"] != "3600s" || !reflect.DeepEqual(got["policies"], []string{"default", "p"}) {
		t.Errorf("got %v", got)
	}
	if _, hasMeta := got["meta"]; hasMeta {
		t.Error("meta should be omitted when the token has none")
	}

	if _, err := deriveOrphanRequest(map[string]interface{}{}); err == nil {
		t.Error("expected an error when lookup-self has no policies")
	}
}

func TestHalfLease(t *testing.T) {
	const minSleep = 5 * time.Second

	tests := []struct {
		lease, fallback, want time.Duration
	}{
		{60 * time.Minute, time.Hour, 30 * time.Minute},
		{0, 7 * time.Minute, 7 * time.Minute},
		{2 * time.Second, time.Hour, 5 * time.Second},
	}
	for _, tc := range tests {
		if got := halfLease(tc.lease, tc.fallback, minSleep); got != tc.want {
			t.Errorf("halfLease(%v, %v) = %v, want %v", tc.lease, tc.fallback, got, tc.want)
		}
	}
}
