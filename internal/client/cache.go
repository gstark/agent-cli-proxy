package client

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/agent-cli-proxy/agent-cli-proxy/internal/lease"
)

type cachedLease struct {
	CachedAt time.Time   `json:"cached_at"`
	Lease    lease.Lease `json:"lease"`
}

// LeaseCache stores short-lived leases on disk with 0600 permissions so repeated
// CLI spawns by T3 Code avoid unnecessary network round-trips.
type LeaseCache struct {
	dir    string
	maxTTL time.Duration
	skew   time.Duration
	now    func() time.Time
}

func NewLeaseCache(baseDir string, maxTTL, skew time.Duration) *LeaseCache {
	return &LeaseCache{
		dir:    filepath.Join(baseDir, "leases"),
		maxTTL: maxTTL,
		skew:   skew,
		now:    time.Now,
	}
}

func (c *LeaseCache) pathFor(providerName string) (string, error) {
	if providerName == "" || strings.ContainsAny(providerName, `/\`) || providerName == "." || providerName == ".." {
		return "", fmt.Errorf("invalid provider name %q", providerName)
	}
	return filepath.Join(c.dir, providerName+".json"), nil
}

func (c *LeaseCache) Get(providerName string) (lease.Lease, bool) {
	path, err := c.pathFor(providerName)
	if err != nil {
		return lease.Lease{}, false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return lease.Lease{}, false
	}
	var entry cachedLease
	if err := json.Unmarshal(b, &entry); err != nil {
		return lease.Lease{}, false
	}
	if err := entry.Lease.Validate(); err != nil {
		return lease.Lease{}, false
	}
	now := c.now().UTC()
	if now.Sub(entry.CachedAt) >= c.maxTTL {
		return lease.Lease{}, false
	}
	if entry.Lease.ExpiresAt != nil && !now.Add(c.skew).Before(*entry.Lease.ExpiresAt) {
		return lease.Lease{}, false
	}
	return entry.Lease, true
}

func (c *LeaseCache) Put(providerName string, l lease.Lease) error {
	path, err := c.pathFor(providerName)
	if err != nil {
		return err
	}
	entry := cachedLease{
		CachedAt: c.now().UTC(),
		Lease:    l,
	}
	b, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, b, 0o600)
}

func writeFileAtomic(destPath string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(destPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create dir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, destPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}
