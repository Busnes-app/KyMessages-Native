package sso

import (
	"context"
	"net/http"
	"time"
)

func (k *KyIdentityClient) SignInConfigured() bool {
	if !k.config.Enabled || k.EffectiveIssuer() == "" {
		return false
	}
	if m := k.config.Installer; m != nil && m.IssuerURL != "" {
		return m.ClientID != ""
	}
	return k.config.KyIdentityClientID != ""
}

// SuiteEmailDomains is advisory. A missing or unreadable list must not block manual sign-in.
func (k *KyIdentityClient) SuiteEmailDomains(ctx context.Context) []string {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var result struct {
		Domains []string `json:"domains"`
	}
	if err := k.SuiteRequest(ctx, http.MethodGet, "email-domains", nil, nil, &result, 16<<10); err != nil || len(result.Domains) > 50 {
		return nil
	}
	return result.Domains
}
