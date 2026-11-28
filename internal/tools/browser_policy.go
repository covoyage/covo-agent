package tools

import (
	"fmt"
	"net"
	"net/url"
	"strings"
)

// BrowserOriginPolicy controls allowed browser actions for an origin or host
// pattern. Empty values inherit from DefaultOriginPolicy (defaulting to allow).
type BrowserOriginPolicy struct {
	Access    string `yaml:"access,omitempty" json:"access,omitempty"`       // ""|"allow"|"deny"
	Downloads string `yaml:"downloads,omitempty" json:"downloads,omitempty"` // ""|"allow"|"deny"
	Uploads   string `yaml:"uploads,omitempty" json:"uploads,omitempty"`     // ""|"allow"|"deny"
}

// BrowserPolicyConfig specifies default and per-origin browser security rules.
// Keys in Origins may be:
//   - an exact normalized origin ("https://example.com", "http://localhost:8080")
//   - an exact hostname ("example.com")
//   - a wildcard host pattern ("*.example.com" or "*")
type BrowserPolicyConfig struct {
	DefaultOriginPolicy *BrowserOriginPolicy           `yaml:"default_origin_policy,omitempty" json:"default_origin_policy,omitempty"`
	Origins             map[string]BrowserOriginPolicy `yaml:"origins,omitempty" json:"origins,omitempty"`
}

func (p *BrowserPolicyConfig) CheckAccess(rawURL string) error {
	if p == nil {
		return nil
	}
	resolved := p.resolve(rawURL)
	if strings.EqualFold(strings.TrimSpace(resolved.Access), "deny") {
		return fmt.Errorf("browser policy: access to %s is denied", originSummary(rawURL))
	}
	return nil
}

func (p *BrowserPolicyConfig) CheckDownloads(rawURL string) error {
	if p == nil {
		return nil
	}
	resolved := p.resolve(rawURL)
	if strings.EqualFold(strings.TrimSpace(resolved.Downloads), "deny") {
		return fmt.Errorf("browser policy: downloads from %s are denied", originSummary(rawURL))
	}
	return nil
}

func (p *BrowserPolicyConfig) CheckUploads(rawURL string) error {
	if p == nil {
		return nil
	}
	resolved := p.resolve(rawURL)
	if strings.EqualFold(strings.TrimSpace(resolved.Uploads), "deny") {
		return fmt.Errorf("browser policy: uploads to %s are denied", originSummary(rawURL))
	}
	return nil
}

func (p *BrowserPolicyConfig) resolve(rawURL string) BrowserOriginPolicy {
	var out BrowserOriginPolicy
	if p.DefaultOriginPolicy != nil {
		out = *p.DefaultOriginPolicy
	}
	if len(p.Origins) == 0 {
		return out
	}
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Host == "" {
		return out
	}
	origin := canonicalBrowserOrigin(parsed)
	host := strings.ToLower(parsed.Hostname())

	var matched BrowserOriginPolicy
	found := false
	bestRank := -1
	for pattern, rule := range p.Origins {
		rank := matchBrowserOriginPattern(pattern, origin, host)
		if rank > bestRank {
			bestRank = rank
			matched = rule
			found = true
		}
	}
	if !found {
		return out
	}
	if matched.Access != "" {
		out.Access = matched.Access
	}
	if matched.Downloads != "" {
		out.Downloads = matched.Downloads
	}
	if matched.Uploads != "" {
		out.Uploads = matched.Uploads
	}
	return out
}

func matchBrowserOriginPattern(pattern, origin, host string) int {
	trimmed := strings.TrimSpace(pattern)
	if trimmed == "" {
		return -1
	}
	if trimmed == "*" {
		return 1
	}
	if strings.Contains(trimmed, "://") {
		if parsed, err := url.Parse(trimmed); err == nil && parsed.Host != "" {
			if canonicalBrowserOrigin(parsed) == origin {
				return 10000
			}
			return -1
		}
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "*.") {
		suffix := lower[1:] // ".example.com"
		if strings.HasSuffix(host, suffix) && len(host) > len(suffix) {
			return 100 + len(suffix)
		}
		return -1
	}
	if host == lower {
		return 5000
	}
	return -1
}

func canonicalBrowserOrigin(parsed *url.URL) string {
	scheme := strings.ToLower(parsed.Scheme)
	host := strings.ToLower(parsed.Hostname())
	port := parsed.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	if port != "" {
		return scheme + "://" + net.JoinHostPort(host, port)
	}
	if strings.Contains(host, ":") {
		return scheme + "://[" + host + "]"
	}
	return scheme + "://" + host
}

func originSummary(rawURL string) string {
	if parsed, err := url.Parse(strings.TrimSpace(rawURL)); err == nil && parsed.Host != "" {
		return canonicalBrowserOrigin(parsed)
	}
	return rawURL
}
