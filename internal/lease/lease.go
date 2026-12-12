package lease

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

const (
	TargetCodexAuth       = "codex_auth"
	TargetAntigravityAuth = "antigravity_auth"
	TargetEphemeral       = "ephemeral"
)

const (
	StatusOK                 = "ok"
	StatusExpiredRefreshable = "expired_refreshable"
	StatusLoginRequired      = "login_required"
	StatusMisconfigured      = "misconfigured"
	StatusError              = "error"
)

// File describes a credential file to materialize on the client machine.
// The server specifies a logical Target and a basename Name; the client resolves
// the final local path so the server cannot direct arbitrary filesystem writes.
type File struct {
	Target  string `json:"target"`
	Name    string `json:"name"`
	Content string `json:"content"`
}

// Validate checks that a LeaseFile uses an allowed logical target and a safe filename.
func (f File) Validate() error {
	switch f.Target {
	case TargetCodexAuth, TargetAntigravityAuth, TargetEphemeral:
	default:
		return fmt.Errorf("unsupported lease file target %q", f.Target)
	}
	if f.Name == "" || f.Name == "." || f.Name == ".." {
		return fmt.Errorf("invalid lease file name %q", f.Name)
	}
	if strings.ContainsAny(f.Name, `/\`) || filepath.Base(f.Name) != f.Name {
		return fmt.Errorf("lease file name must be a plain filename, got %q", f.Name)
	}
	return nil
}

// Lease is the short-lived credential bundle issued by the central server to a client.
type Lease struct {
	Provider     string            `json:"provider"`
	Env          map[string]string `json:"env,omitempty"`
	UnsetEnv     []string          `json:"unset_env,omitempty"`
	Files        []File            `json:"files,omitempty"`
	IssuedAt     time.Time         `json:"issued_at"`
	ExpiresAt    *time.Time        `json:"expires_at,omitempty"`
	Source       string            `json:"source,omitempty"`
	AuthMethod   string            `json:"auth_method,omitempty"`
	AccountEmail string            `json:"account_email,omitempty"`
	PlanType     string            `json:"plan_type,omitempty"`
	StatusReason string            `json:"status_reason,omitempty"`
}

// Validate checks the structural invariants of a lease.
func (l Lease) Validate() error {
	if strings.TrimSpace(l.Provider) == "" {
		return fmt.Errorf("lease missing provider")
	}
	for _, f := range l.Files {
		if err := f.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// LeaseRequest is the optional request body for POST /v1/lease/{provider}.
type LeaseRequest struct {
	ForceRefresh bool `json:"force_refresh,omitempty"`
}

// ProviderStatus summarizes a provider's authentication health without exposing secrets.
type ProviderStatus struct {
	Provider     string     `json:"provider"`
	Type         string     `json:"type"`
	Mode         string     `json:"mode"`
	Healthy      bool       `json:"healthy"`
	ExpiresAt    *time.Time `json:"expires_at,omitempty"`
	Error        string     `json:"error,omitempty"`
	AuthMethod   string     `json:"auth_method,omitempty"`
	AccountEmail string     `json:"account_email,omitempty"`
	PlanType     string     `json:"plan_type,omitempty"`
	StatusReason string     `json:"status_reason,omitempty"`
}

// StatusResponse is returned by GET /v1/status.
type StatusResponse struct {
	Time      time.Time        `json:"time"`
	Providers []ProviderStatus `json:"providers"`
}

// RequestEvent records one incoming HTTP request handled by the broker.
// It intentionally excludes credentials, tokens, and lease contents.
type RequestEvent struct {
	ID           uint64     `json:"id"`
	Time         time.Time  `json:"time"`
	Method       string     `json:"method"`
	Path         string     `json:"path"`
	Provider     string     `json:"provider,omitempty"`
	RemoteAddr   string     `json:"remote_addr"`
	Status       int        `json:"status"`
	DurationMs   int64      `json:"duration_ms"`
	ForceRefresh bool       `json:"force_refresh,omitempty"`
	Source       string     `json:"source,omitempty"`
	ExpiresAt    *time.Time `json:"expires_at,omitempty"`
	Error        string     `json:"error,omitempty"`
}
