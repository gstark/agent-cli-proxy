package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gstark/agent-cli-proxy/internal/config"
	"github.com/gstark/agent-cli-proxy/internal/lease"
)

// AntigravityProvider leases credentials for Antigravity (agy / antigravity acp):
//   - "oauth_file": file-backed Google OAuth / Gemini Enterprise token under $GEMINI_HOME/antigravity-acp/
//   - "adc": GCP Application Default Credentials (AGY_ADC_AUTH=true + GOOGLE_APPLICATION_CREDENTIALS)
//   - "api_key": GEMINI_API_KEY (+ optional GOOGLE_GEMINI_BASE_URL)
//   - "agent_platform": Vertex / Agent Platform via GOOGLE_API_KEY or ADC + GCP project/location
//   - "command": pluggable command returning a Lease JSON payload
type AntigravityProvider struct {
	name                        string
	mode                        string
	authMethod                  string
	tokenPath                   string
	adcPath                     string
	token                       string
	tokenEnv                    string
	tokenFile                   string
	allowRefreshTokenForwarding bool
	unsetAPIKey                 bool
	baseURL                     string
	cloudProject                string
	cloudLocation               string
	refreshCmd                  []string
	refreshMargin               time.Duration
	refreshTimeout              time.Duration
	cmdProvider                 *CommandProvider

	mu  sync.Mutex
	now func() time.Time
}

func NewAntigravity(name string, cfg config.ProviderConfig) (*AntigravityProvider, error) {
	authMethod := strings.TrimSpace(cfg.AuthMethod)
	mode := strings.TrimSpace(cfg.Mode)
	if mode == "" {
		switch {
		case len(cfg.Command) > 0:
			mode = "command"
		case cfg.TokenPath != "" || authMethod == "oauth-personal" || authMethod == "oauth-business":
			mode = "oauth_file"
		case authMethod == "agent-platform":
			mode = "agent_platform"
		case cfg.Token != "" || cfg.TokenEnv != "" || cfg.TokenFile != "":
			mode = "api_key"
		default:
			mode = "adc"
		}
	}

	switch mode {
	case "oauth_file":
		if authMethod == "" {
			authMethod = "oauth-personal"
		}
		if authMethod != "oauth-personal" && authMethod != "oauth-business" {
			return nil, fmt.Errorf("unsupported antigravity oauth_file auth_method %q (expected oauth-personal or oauth-business)", authMethod)
		}
	case "api_key":
		if authMethod == "" {
			authMethod = "gemini-api-key"
		}
	case "agent_platform":
		if authMethod == "" {
			authMethod = "agent-platform"
		}
	case "adc":
		if authMethod == "" {
			authMethod = "adc"
		}
	case "command":
		// authMethod is optional; command output may supply it.
	default:
		return nil, fmt.Errorf("unsupported antigravity mode %q (expected oauth_file, adc, api_key, agent_platform, or command)", mode)
	}

	tokenPath := cfg.TokenPath
	if tokenPath == "" {
		tokenPath = "~/.gemini/antigravity-acp/antigravity-oauth-token"
	}
	adcPath := cfg.ADCPath
	if adcPath == "" && (mode == "adc" || (mode == "agent_platform" && cfg.Token == "" && cfg.TokenEnv == "" && cfg.TokenFile == "")) {
		adcPath = "~/.config/gcloud/application_default_credentials.json"
	}
	unsetAPIKey := true
	if cfg.UnsetAPIKey != nil {
		unsetAPIKey = *cfg.UnsetAPIKey
	}
	margin := cfg.RefreshMargin.Duration
	if margin <= 0 {
		margin = 10 * time.Minute
	}

	p := &AntigravityProvider{
		name:                        name,
		mode:                        mode,
		authMethod:                  authMethod,
		tokenPath:                   config.ExpandPath(tokenPath),
		adcPath:                     config.ExpandPath(adcPath),
		token:                       cfg.Token,
		tokenEnv:                    cfg.TokenEnv,
		tokenFile:                   cfg.TokenFile,
		allowRefreshTokenForwarding: cfg.AllowRefreshTokenForwarding,
		unsetAPIKey:                 unsetAPIKey,
		baseURL:                     strings.TrimSpace(cfg.BaseURL),
		cloudProject:                strings.TrimSpace(cfg.CloudProject),
		cloudLocation:               strings.TrimSpace(cfg.CloudLocation),
		refreshCmd:                  cfg.RefreshCmd,
		refreshMargin:               margin,
		refreshTimeout:              cfg.RefreshTimeout.Duration,
		now:                         time.Now,
	}

	if mode == "command" {
		cp, err := NewCommand(name, cfg)
		if err != nil {
			return nil, err
		}
		p.cmdProvider = cp
	}
	return p, nil
}

func (p *AntigravityProvider) Name() string { return p.name }

func (p *AntigravityProvider) Lease(ctx context.Context, forceRefresh bool) (lease.Lease, error) {
	now := p.now().UTC()

	switch p.mode {
	case "command":
		l, err := p.cmdProvider.Lease(ctx, forceRefresh)
		if err != nil {
			return lease.Lease{}, err
		}
		if l.AuthMethod == "" && p.authMethod != "" {
			l.AuthMethod = p.authMethod
		}
		if l.StatusReason == "" {
			l.StatusReason = lease.StatusOK
		}
		return l, nil

	case "api_key":
		tok, err := resolveSecret(p.token, p.tokenEnv, p.tokenFile)
		if err != nil {
			return lease.Lease{}, err
		}
		env := map[string]string{
			"GEMINI_API_KEY": tok,
		}
		if p.baseURL != "" {
			env["GOOGLE_GEMINI_BASE_URL"] = p.baseURL
		}
		var unset []string
		if p.unsetAPIKey {
			// Antigravity prefers GOOGLE_API_KEY over GEMINI_API_KEY if both are set.
			unset = []string{"GOOGLE_API_KEY"}
		}
		return lease.Lease{
			Provider:     p.name,
			Env:          env,
			UnsetEnv:     unset,
			IssuedAt:     now,
			Source:       "antigravity:api_key",
			AuthMethod:   p.authMethod,
			StatusReason: lease.StatusOK,
		}, nil

	case "agent_platform":
		return p.leaseAgentPlatform(now)

	case "adc":
		return p.leaseADC(now, "antigravity:adc", p.authMethod, false)

	case "oauth_file":
		return p.leaseOAuthFile(ctx, forceRefresh, now)

	default:
		return lease.Lease{}, fmt.Errorf("unsupported antigravity mode %q", p.mode)
	}
}

func (p *AntigravityProvider) leaseAgentPlatform(now time.Time) (lease.Lease, error) {
	if p.token != "" || p.tokenEnv != "" || p.tokenFile != "" {
		tok, err := resolveSecret(p.token, p.tokenEnv, p.tokenFile)
		if err != nil {
			return lease.Lease{}, err
		}
		env := map[string]string{
			"GOOGLE_API_KEY": tok,
		}
		if p.baseURL != "" {
			env["GOOGLE_GEMINI_BASE_URL"] = p.baseURL
		}
		if p.cloudProject != "" {
			env["GOOGLE_CLOUD_PROJECT"] = p.cloudProject
			env["GOOGLE_CLOUD_QUOTA_PROJECT"] = p.cloudProject
		}
		if p.cloudLocation != "" {
			env["GOOGLE_CLOUD_LOCATION"] = p.cloudLocation
		}
		settingsJSON, err := buildAntigravitySettingsJSON("agent-platform", p.cloudProject, p.cloudLocation)
		if err != nil {
			return lease.Lease{}, err
		}
		return lease.Lease{
			Provider: p.name,
			Env:      env,
			Files: []lease.File{
				{
					Target:  lease.TargetAntigravityAuth,
					Name:    "settings.json",
					Content: settingsJSON,
				},
			},
			IssuedAt:     now,
			Source:       "antigravity:agent_platform",
			AuthMethod:   p.authMethod,
			StatusReason: lease.StatusOK,
		}, nil
	}

	return p.leaseADC(now, "antigravity:agent_platform", p.authMethod, true)
}

type adcMetadata struct {
	Raw            []byte
	Type           string
	ClientEmail    string
	QuotaProjectID string
	HasLongLived   bool
}

func (p *AntigravityProvider) readADC() (adcMetadata, string, error) {
	b, err := os.ReadFile(p.adcPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return adcMetadata{}, lease.StatusLoginRequired, fmt.Errorf("read antigravity ADC file %s: %w", p.adcPath, err)
		}
		return adcMetadata{}, lease.StatusError, fmt.Errorf("read antigravity ADC file %s: %w", p.adcPath, err)
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return adcMetadata{}, lease.StatusMisconfigured, fmt.Errorf("parse antigravity ADC file %s: %w", p.adcPath, err)
	}
	if len(raw) == 0 {
		return adcMetadata{}, lease.StatusMisconfigured, errors.New("antigravity ADC file is empty")
	}

	credType := strings.TrimSpace(stringField(raw, "type"))
	if credType == "" {
		return adcMetadata{}, lease.StatusMisconfigured, fmt.Errorf("antigravity ADC file %s missing \"type\" field", p.adcPath)
	}
	hasRefresh := strings.TrimSpace(stringField(raw, "refresh_token")) != ""
	hasPrivateKey := strings.TrimSpace(stringField(raw, "private_key")) != ""
	hasLongLived := hasRefresh || hasPrivateKey || credType == "authorized_user" || credType == "service_account"

	meta := adcMetadata{
		Raw:            b,
		Type:           credType,
		ClientEmail:    strings.TrimSpace(stringField(raw, "client_email")),
		QuotaProjectID: strings.TrimSpace(stringField(raw, "quota_project_id")),
		HasLongLived:   hasLongLived,
	}
	if meta.HasLongLived && !p.allowRefreshTokenForwarding {
		return meta, lease.StatusMisconfigured, fmt.Errorf(
			"antigravity ADC file %s contains long-lived credentials (type %q); set \"allow_refresh_token_forwarding\": true to explicitly allow forwarding raw ADC JSON",
			p.adcPath, meta.Type,
		)
	}
	return meta, lease.StatusOK, nil
}

func (p *AntigravityProvider) leaseADC(now time.Time, source, authMethod string, includeSettings bool) (lease.Lease, error) {
	meta, _, err := p.readADC()
	if err != nil {
		return lease.Lease{}, err
	}
	project := p.cloudProject
	if project == "" {
		project = meta.QuotaProjectID
	}

	env := map[string]string{
		"AGY_ADC_AUTH":                   "true",
		"GOOGLE_APPLICATION_CREDENTIALS": "{{file:antigravity-adc.json}}",
	}
	if project != "" {
		env["GOOGLE_CLOUD_PROJECT"] = project
		env["GOOGLE_CLOUD_QUOTA_PROJECT"] = project
	}
	if p.cloudLocation != "" {
		env["GOOGLE_CLOUD_LOCATION"] = p.cloudLocation
	}

	files := []lease.File{
		{
			Target:  lease.TargetEphemeral,
			Name:    "antigravity-adc.json",
			Content: string(meta.Raw),
		},
	}
	if includeSettings {
		settingsJSON, err := buildAntigravitySettingsJSON(authMethod, project, p.cloudLocation)
		if err != nil {
			return lease.Lease{}, err
		}
		files = append(files, lease.File{
			Target:  lease.TargetAntigravityAuth,
			Name:    "settings.json",
			Content: settingsJSON,
		})
	}

	return lease.Lease{
		Provider:     p.name,
		Env:          env,
		Files:        files,
		IssuedAt:     now,
		Source:       source,
		AuthMethod:   authMethod,
		AccountEmail: meta.ClientEmail,
		StatusReason: lease.StatusOK,
	}, nil
}

type antigravityOAuthMeta struct {
	Raw          []byte
	FileName     string
	AccessToken  string
	HasRefresh   bool
	ExpiresAt    *time.Time
	AccountEmail string
	ProjectID    string
}

func (p *AntigravityProvider) readOAuthFile() (antigravityOAuthMeta, string, error) {
	if p.authMethod == "oauth-business" && (p.cloudProject == "" || p.cloudLocation == "") {
		return antigravityOAuthMeta{}, lease.StatusMisconfigured, errors.New("antigravity oauth-business requires cloud_project and cloud_location")
	}

	b, err := os.ReadFile(p.tokenPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return antigravityOAuthMeta{}, lease.StatusLoginRequired, fmt.Errorf("read antigravity OAuth token file %s: %w", p.tokenPath, err)
		}
		return antigravityOAuthMeta{}, lease.StatusError, fmt.Errorf("read antigravity OAuth token file %s: %w", p.tokenPath, err)
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return antigravityOAuthMeta{}, lease.StatusMisconfigured, fmt.Errorf("parse antigravity OAuth token file %s: %w", p.tokenPath, err)
	}
	if len(raw) == 0 {
		return antigravityOAuthMeta{}, lease.StatusMisconfigured, errors.New("antigravity OAuth token file is empty")
	}

	tokenObj, _ := raw["token"].(map[string]any)

	accessToken := firstNonEmpty(
		stringField(tokenObj, "access_token"),
		stringField(raw, "access_token"),
	)
	refreshToken := firstNonEmpty(
		stringField(tokenObj, "refresh_token"),
		stringField(raw, "refresh_token"),
	)
	privateKey := firstNonEmpty(
		stringField(tokenObj, "private_key"),
		stringField(raw, "private_key"),
	)
	hasRefresh := refreshToken != "" || privateKey != ""

	if !hasRefresh && accessToken == "" {
		return antigravityOAuthMeta{}, lease.StatusMisconfigured, fmt.Errorf("antigravity OAuth token file %s missing access_token and refresh_token", p.tokenPath)
	}

	email := firstNonEmpty(
		stringField(raw, "id_token_email"),
		stringField(raw, "email"),
		stringField(raw, "account_email"),
		stringField(raw, "client_email"),
		stringField(tokenObj, "id_token_email"),
		stringField(tokenObj, "email"),
		stringField(tokenObj, "account_email"),
		stringField(tokenObj, "client_email"),
	)
	projectID := firstNonEmpty(
		stringField(raw, "project_id"),
		stringField(tokenObj, "project_id"),
	)

	var exp *time.Time
	if t, ok := parseTimestampField(tokenObj, "expiry", "expires_at", "expiresAt"); ok {
		exp = &t
	} else if t, ok := parseTimestampField(raw, "expiry", "expires_at", "expiresAt"); ok {
		exp = &t
	} else if accessToken != "" {
		if t, ok := ParseJWTExpiry(accessToken); ok {
			exp = &t
		}
	}

	fileName := filepath.Base(p.tokenPath)
	if fileName == "" || fileName == "." || fileName == ".." {
		fileName = "antigravity-oauth-token"
	}

	meta := antigravityOAuthMeta{
		Raw:          b,
		FileName:     fileName,
		AccessToken:  accessToken,
		HasRefresh:   hasRefresh,
		ExpiresAt:    exp,
		AccountEmail: email,
		ProjectID:    projectID,
	}

	if meta.HasRefresh && !p.allowRefreshTokenForwarding {
		return meta, lease.StatusMisconfigured, fmt.Errorf(
			"antigravity OAuth token file %s contains a long-lived refresh_token; set \"allow_refresh_token_forwarding\": true to explicitly allow forwarding it",
			p.tokenPath,
		)
	}
	return meta, lease.StatusOK, nil
}

func (p *AntigravityProvider) leaseOAuthFile(ctx context.Context, forceRefresh bool, now time.Time) (lease.Lease, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	meta, _, err := p.readOAuthFile()
	needRefresh := forceRefresh || err != nil || (!meta.HasRefresh && meta.ExpiresAt != nil && now.Add(p.refreshMargin).After(*meta.ExpiresAt))

	if needRefresh && len(p.refreshCmd) > 0 {
		if rerr := runRefreshCommand(ctx, p.refreshCmd, p.refreshTimeout); rerr != nil {
			if err != nil || (!meta.HasRefresh && meta.ExpiresAt != nil && now.After(*meta.ExpiresAt)) {
				return lease.Lease{}, rerr
			}
		} else {
			meta, _, err = p.readOAuthFile()
		}
	}
	if err != nil {
		return lease.Lease{}, err
	}
	if !meta.HasRefresh && meta.ExpiresAt != nil && now.After(*meta.ExpiresAt) {
		return lease.Lease{}, fmt.Errorf("antigravity access_token expired at %s (re-authenticate on central server or configure refresh_cmd)", meta.ExpiresAt.Format(time.RFC3339))
	}

	project := p.cloudProject
	if project == "" {
		project = meta.ProjectID
	}

	settingsJSON, err := buildAntigravitySettingsJSON(p.authMethod, project, p.cloudLocation)
	if err != nil {
		return lease.Lease{}, err
	}

	env := map[string]string{
		"AGY_ACP_FORCE_FILE_STORAGE":       "1",
		"AGY_CLI_FORCE_FILE_TOKEN_STORAGE": "1",
	}
	if project != "" {
		env["GOOGLE_CLOUD_PROJECT"] = project
		env["GOOGLE_CLOUD_QUOTA_PROJECT"] = project
	}
	if p.cloudLocation != "" {
		env["GOOGLE_CLOUD_LOCATION"] = p.cloudLocation
	}

	var leaseExp *time.Time
	if !meta.HasRefresh {
		leaseExp = meta.ExpiresAt
	}

	return lease.Lease{
		Provider: p.name,
		Env:      env,
		Files: []lease.File{
			{
				Target:  lease.TargetAntigravityAuth,
				Name:    meta.FileName,
				Content: string(meta.Raw),
			},
			{
				Target:  lease.TargetAntigravityAuth,
				Name:    "settings.json",
				Content: settingsJSON,
			},
		},
		IssuedAt:     now,
		ExpiresAt:    leaseExp,
		Source:       "antigravity:oauth_file",
		AuthMethod:   p.authMethod,
		AccountEmail: meta.AccountEmail,
		StatusReason: lease.StatusOK,
	}, nil
}

func (p *AntigravityProvider) Status(ctx context.Context) lease.ProviderStatus {
	st := lease.ProviderStatus{
		Provider:   p.name,
		Type:       "antigravity",
		Mode:       p.mode,
		AuthMethod: p.authMethod,
	}
	switch p.mode {
	case "command":
		cst := p.cmdProvider.Status(ctx)
		cst.Type = "antigravity"
		cst.Mode = "command"
		if cst.AuthMethod == "" {
			cst.AuthMethod = p.authMethod
		}
		if cst.StatusReason == "" {
			if cst.Healthy {
				cst.StatusReason = lease.StatusOK
			} else {
				cst.StatusReason = lease.StatusError
			}
		}
		return cst

	case "api_key":
		if _, err := resolveSecret(p.token, p.tokenEnv, p.tokenFile); err != nil {
			st.Error = err.Error()
			st.StatusReason = lease.StatusMisconfigured
			return st
		}
		st.Healthy = true
		st.StatusReason = lease.StatusOK
		return st

	case "agent_platform":
		if p.token != "" || p.tokenEnv != "" || p.tokenFile != "" {
			if _, err := resolveSecret(p.token, p.tokenEnv, p.tokenFile); err != nil {
				st.Error = err.Error()
				st.StatusReason = lease.StatusMisconfigured
				return st
			}
			st.Healthy = true
			st.StatusReason = lease.StatusOK
			return st
		}
		meta, reason, err := p.readADC()
		st.AccountEmail = meta.ClientEmail
		if err != nil {
			st.Error = err.Error()
			st.StatusReason = reason
			return st
		}
		st.Healthy = true
		st.StatusReason = lease.StatusOK
		return st

	case "adc":
		meta, reason, err := p.readADC()
		st.AccountEmail = meta.ClientEmail
		if err != nil {
			st.Error = err.Error()
			st.StatusReason = reason
			return st
		}
		st.Healthy = true
		st.StatusReason = lease.StatusOK
		return st

	case "oauth_file":
		p.mu.Lock()
		defer p.mu.Unlock()
		meta, reason, err := p.readOAuthFile()
		st.AccountEmail = meta.AccountEmail
		if !meta.HasRefresh {
			st.ExpiresAt = meta.ExpiresAt
		}
		if err != nil {
			st.Error = err.Error()
			st.StatusReason = reason
			return st
		}
		if !meta.HasRefresh && meta.ExpiresAt != nil && p.now().UTC().After(*meta.ExpiresAt) {
			st.Error = "access_token expired"
			if len(p.refreshCmd) > 0 {
				st.StatusReason = lease.StatusExpiredRefreshable
			} else {
				st.StatusReason = lease.StatusLoginRequired
			}
			return st
		}
		st.Healthy = true
		st.StatusReason = lease.StatusOK
		return st

	default:
		st.Error = "unsupported mode"
		st.StatusReason = lease.StatusMisconfigured
		return st
	}
}

func buildAntigravitySettingsJSON(authMethod, project, location string) (string, error) {
	doc := map[string]any{
		"auth": map[string]any{
			"type": authMethod,
		},
	}
	if project != "" || location != "" {
		gcp := map[string]any{}
		if project != "" {
			gcp["project"] = project
		}
		if location != "" {
			gcp["location"] = location
		}
		doc["gcp"] = gcp
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", err
	}
	return string(b) + "\n", nil
}

func stringField(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return s
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func parseTimestampField(m map[string]any, keys ...string) (time.Time, bool) {
	for _, k := range keys {
		v, ok := m[k]
		if !ok || v == nil {
			continue
		}
		switch tv := v.(type) {
		case string:
			s := strings.TrimSpace(tv)
			if s == "" {
				continue
			}
			if t, err := time.Parse(time.RFC3339Nano, s); err == nil && !t.IsZero() {
				return t.UTC(), true
			}
			if t, err := time.Parse(time.RFC3339, s); err == nil && !t.IsZero() {
				return t.UTC(), true
			}
		case float64:
			if tv <= 0 {
				continue
			}
			ts := int64(tv)
			if ts > 1_000_000_000_000 {
				return time.UnixMilli(ts).UTC(), true
			}
			return time.Unix(ts, 0).UTC(), true
		}
	}
	return time.Time{}, false
}
