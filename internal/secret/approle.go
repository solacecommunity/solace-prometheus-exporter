package secret

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"strings"
	"sync"
	"time"

	vaultapi "github.com/hashicorp/vault/api"
)

// AppRole auth, enabled by VAULT_ROLE_ID: an orphan token fetches secret IDs to log in for the client token.
// Both tokens are replaced at half their lease, so the exporter never needs a restart.
const (
	envRoleID            = "VAULT_ROLE_ID"
	envAppRoleRoleName   = "VAULT_APPROLE_ROLE_NAME"
	envAppRoleMount      = "VAULT_APPROLE_MOUNT"
	envSecretIDPath      = "VAULT_SECRET_ID_PATH"
	envFetchToken        = "VAULT_SECRET_ID_FETCH_TOKEN"
	envFetchTokenFile    = "VAULT_SECRET_ID_FETCH_TOKEN_FILE"
	envOrphanRequest     = "VAULT_ORPHAN_TOKEN_REQUEST"
	envOrphanRequestFile = "VAULT_ORPHAN_TOKEN_REQUEST_FILE"

	defaultAppRoleMount = "approle"
	createOrphanPath    = "auth/token/create-orphan"

	// approleLoginFallback / orphanRotateFallback pace the next login / rotation when Vault reports no lease.
	approleLoginFallback = 30 * time.Minute
	orphanRotateFallback = 12 * time.Hour
)

// approleMinSleep is the shortest wait between two logins or rotations. A variable so tests can shrink it.
var approleMinSleep = minRenewSlack

// appRoleConfigured reports whether AppRole auth is requested.
func appRoleConfigured() bool {
	return strings.TrimSpace(os.Getenv(envRoleID)) != ""
}

type appRoleConfig struct {
	roleID        string
	loginPath     string
	secretIDPath  string
	initialToken  string                 // orphan token to start with
	tokenFile     string                 // where rotated orphan tokens are persisted ("" = memory only)
	orphanRequest map[string]interface{} // body for create-orphan; nil = derive from the current orphan token
}

// loadAppRoleConfig reads and validates the AppRole env vars.
func loadAppRoleConfig() (*appRoleConfig, error) {
	cfg := &appRoleConfig{roleID: strings.TrimSpace(os.Getenv(envRoleID))}

	mount := strings.Trim(strings.TrimSpace(os.Getenv(envAppRoleMount)), "/")
	if mount == "" {
		mount = defaultAppRoleMount
	}
	cfg.loginPath = "auth/" + mount + "/login"

	cfg.secretIDPath = strings.Trim(strings.TrimSpace(os.Getenv(envSecretIDPath)), "/")
	if cfg.secretIDPath == "" {
		role := strings.TrimSpace(os.Getenv(envAppRoleRoleName))
		if role == "" {
			return nil, fmt.Errorf("%s (or %s) must be set when %s is set", envAppRoleRoleName, envSecretIDPath, envRoleID)
		}
		cfg.secretIDPath = fmt.Sprintf("auth/%s/role/%s/secret-id", mount, role)
	}

	// The token file holds the most recently rotated token, so it wins over the env var, which only seeds it.
	cfg.tokenFile = strings.TrimSpace(os.Getenv(envFetchTokenFile))
	if cfg.tokenFile != "" {
		data, err := os.ReadFile(cfg.tokenFile)
		switch {
		case err == nil:
			cfg.initialToken = strings.TrimSpace(string(data))
		case !os.IsNotExist(err):
			return nil, fmt.Errorf("reading %s %q: %w", envFetchTokenFile, cfg.tokenFile, err)
		}
	}
	if cfg.initialToken == "" {
		cfg.initialToken = strings.TrimSpace(os.Getenv(envFetchToken))
	}
	if cfg.initialToken == "" {
		return nil, fmt.Errorf("no secret-id fetch token: set %s or %s", envFetchToken, envFetchTokenFile)
	}

	req, err := loadOrphanRequest()
	if err != nil {
		return nil, err
	}
	cfg.orphanRequest = req

	return cfg, nil
}

// loadOrphanRequest returns the configured create-orphan body (inline JSON or a JSON file), or nil if neither is set.
func loadOrphanRequest() (map[string]interface{}, error) {
	raw := strings.TrimSpace(os.Getenv(envOrphanRequest))
	src := envOrphanRequest
	if file := strings.TrimSpace(os.Getenv(envOrphanRequestFile)); file != "" {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("reading %s %q: %w", envOrphanRequestFile, file, err)
		}
		raw, src = strings.TrimSpace(string(data)), envOrphanRequestFile
	}
	if raw == "" {
		return nil, nil
	}

	var req map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		return nil, fmt.Errorf("%s is not a valid JSON object: %w", src, err)
	}
	if len(req) == 0 {
		return nil, fmt.Errorf("%s must not be empty", src)
	}
	return req, nil
}

// deriveOrphanRequest builds a create-orphan body that reproduces a token from its lookup-self data: same
// policies, creation TTL and metadata. Used when no explicit request is configured.
func deriveOrphanRequest(data map[string]interface{}) (map[string]interface{}, error) {
	req := map[string]interface{}{}

	if raw, ok := data["policies"].([]interface{}); ok {
		var policies []string
		for _, p := range raw {
			if s, ok := p.(string); ok && s != "" {
				policies = append(policies, s)
			}
		}
		if len(policies) > 0 {
			req["policies"] = policies
		}
	}
	if len(req) == 0 {
		return nil, errors.New("lookup-self returned no policies; set " + envOrphanRequest + " explicitly")
	}

	var ttl int64
	switch v := data["creation_ttl"].(type) {
	case json.Number:
		ttl, _ = v.Int64()
	case float64:
		ttl = int64(v)
	}
	if ttl > 0 {
		req["ttl"] = fmt.Sprintf("%ds", ttl)
	}

	if meta, ok := data["meta"].(map[string]interface{}); ok && len(meta) > 0 {
		req["meta"] = meta
	}

	return req, nil
}

// halfLease is how long to wait before replacing a token with the given lease.
func halfLease(lease, fallback, minSleep time.Duration) time.Duration {
	if lease <= 0 {
		return fallback
	}
	return max(lease/2, minSleep)
}

type appRoleAuth struct {
	cfg    *appRoleConfig
	main   *vaultapi.Client // the client the backend reads secrets with; its token is replaced on every login
	login  *vaultapi.Client // never holds a token
	logger *slog.Logger

	// minSleep is approleMinSleep captured at start, so the background loops never read the package variable.
	minSleep time.Duration

	orphanMu      sync.Mutex // guards orphan and orphanToken, and serializes calls made with the orphan token
	orphan        *vaultapi.Client
	orphanToken   string
	persistWarned bool
}

// startAppRole logs in once (failure is fatal) and starts the background loops that keep both tokens fresh.
func startAppRole(ctx context.Context, main *vaultapi.Client, logger *slog.Logger) error {
	cfg, err := loadAppRoleConfig()
	if err != nil {
		return fmt.Errorf("approle config: %w", err)
	}

	newClient := func() (*vaultapi.Client, error) {
		c, err := vaultapi.NewClient(vaultapi.DefaultConfig())
		if err != nil {
			return nil, err
		}
		c.ClearToken()
		return c, nil
	}
	orphan, err := newClient()
	if err != nil {
		return fmt.Errorf("building vault client: %w", err)
	}
	login, err := newClient()
	if err != nil {
		return fmt.Errorf("building vault client: %w", err)
	}

	a := &appRoleAuth{cfg: cfg, main: main, login: login, orphan: orphan, orphanToken: cfg.initialToken, logger: logger,
		minSleep: approleMinSleep}

	// Rotate first so the secret ID is fetched with a freshly issued token. A failure here is not fatal: the
	// supplied token may still be valid, and the loop retries with backoff.
	orphanNext, orphanFailures := time.Duration(0), 0
	if lease, err := a.rotateOrphan(ctx); err != nil {
		orphanFailures = 1
		orphanNext = applyJitter(nextRenewalRetryDelay(orphanFailures), rand.Float64)
		logger.Warn("Vault orphan token rotation failed at startup; continuing with the supplied token",
			"err", err, "retryIn", orphanNext)
	} else {
		orphanNext = halfLease(lease, orphanRotateFallback, a.minSleep)
	}

	lease, err := a.loginOnce(ctx)
	if err != nil {
		return fmt.Errorf("approle login: %w", err)
	}

	go a.loop(ctx, "orphan token rotation", orphanNext, orphanFailures, a.rotateOrphan, orphanRotateFallback)
	go a.loop(ctx, "AppRole login", halfLease(lease, approleLoginFallback, a.minSleep), 0, a.loginOnce, approleLoginFallback)

	return nil
}

// loop calls fn after each wait: half the returned lease on success, an exponential jittered backoff on failure.
func (a *appRoleAuth) loop(ctx context.Context, what string, wait time.Duration, failures int,
	fn func(context.Context) (time.Duration, error), fallback time.Duration) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}

		lease, err := fn(ctx)
		if err != nil {
			failures++
			wait = applyJitter(nextRenewalRetryDelay(failures), rand.Float64)
			a.logger.Error("Vault "+what+" failed, will retry", "err", err, "retryIn", wait, "consecutiveFailures", failures)
			continue
		}
		failures = 0
		wait = halfLease(lease, fallback, a.minSleep)
	}
}

// rotateOrphan creates a successor orphan token with the current one, switches to it and persists it.
func (a *appRoleAuth) rotateOrphan(ctx context.Context) (time.Duration, error) {
	a.orphanMu.Lock()
	a.orphan.SetToken(a.orphanToken)

	req := a.cfg.orphanRequest
	if req == nil {
		self, err := a.orphan.Auth().Token().LookupSelfWithContext(ctx)
		if err != nil {
			a.orphanMu.Unlock()
			return 0, fmt.Errorf("lookup-self (to derive the create-orphan request): %w", err)
		}
		if req, err = deriveOrphanRequest(self.Data); err != nil {
			a.orphanMu.Unlock()
			return 0, err
		}
	}

	secret, err := a.orphan.Logical().WriteWithContext(ctx, createOrphanPath, req)
	if err != nil {
		a.orphanMu.Unlock()
		return 0, fmt.Errorf("create-orphan: %w", err)
	}
	if secret == nil || secret.Auth == nil || secret.Auth.ClientToken == "" {
		a.orphanMu.Unlock()
		return 0, errors.New("create-orphan returned no client token")
	}
	a.orphanToken = secret.Auth.ClientToken
	newToken := a.orphanToken
	a.orphanMu.Unlock()

	a.persistOrphan(newToken)
	lease := time.Duration(secret.Auth.LeaseDuration) * time.Second
	a.logger.Info("Vault orphan token rotated", "leaseSeconds", int(lease.Seconds()))
	return lease, nil
}

// persistOrphan stores the rotated token so a restart resumes from it. Written in place (not via rename) so it
// also works when the file is a single-file bind mount.
func (a *appRoleAuth) persistOrphan(token string) {
	if a.cfg.tokenFile == "" {
		if !a.persistWarned {
			a.persistWarned = true
			a.logger.Warn("rotated Vault orphan token is kept in memory only and is lost on restart; set " +
				envFetchTokenFile + " to a writable file to persist it")
		}
		return
	}
	if err := os.WriteFile(a.cfg.tokenFile, []byte(token+"\n"), 0o600); err != nil {
		a.logger.Error("failed to persist rotated Vault orphan token; a restart will start from the old one",
			"file", a.cfg.tokenFile, "err", err)
	}
}

// loginOnce fetches a new secret ID, logs in, and installs the resulting client token. It returns the token's lease.
func (a *appRoleAuth) loginOnce(ctx context.Context) (time.Duration, error) {
	secretID, err := a.fetchSecretID(ctx)
	if err != nil {
		return 0, err
	}

	secret, err := a.login.Logical().WriteWithContext(ctx, a.cfg.loginPath, map[string]interface{}{
		"role_id":   a.cfg.roleID,
		"secret_id": secretID,
	})
	if err != nil {
		return 0, fmt.Errorf("login: %w", err)
	}
	if secret == nil || secret.Auth == nil || secret.Auth.ClientToken == "" {
		return 0, errors.New("login returned no client token")
	}

	a.main.SetToken(secret.Auth.ClientToken)
	lease := time.Duration(secret.Auth.LeaseDuration) * time.Second
	a.logger.Info("Vault AppRole login succeeded", "leaseSeconds", int(lease.Seconds()))
	return lease, nil
}

// fetchSecretID generates a secret ID using the orphan token.
func (a *appRoleAuth) fetchSecretID(ctx context.Context) (string, error) {
	a.orphanMu.Lock()
	defer a.orphanMu.Unlock()
	a.orphan.SetToken(a.orphanToken)

	secret, err := a.orphan.Logical().WriteWithContext(ctx, a.cfg.secretIDPath, map[string]interface{}{})
	if err != nil {
		return "", fmt.Errorf("fetch secret id (%s): %w", a.cfg.secretIDPath, err)
	}
	if secret == nil || secret.Data == nil {
		return "", errors.New("fetch secret id: empty response")
	}
	id, _ := secret.Data["secret_id"].(string)
	if id == "" {
		return "", errors.New("fetch secret id: response has no secret_id")
	}
	return id, nil
}
