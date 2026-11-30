package sso

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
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

// Only the configured app credentials go to KyIdentity; neither the email nor its domain is sent.
func (k *KyIdentityClient) IsSuiteEmailDomain(ctx context.Context, domain string) (bool, error) {
	c, err := k.SuiteDirectory()
	if err != nil {
		return false, err
	}
	if c == nil {
		return false, errors.New("suite directory is not configured")
	}
	issuer, err := suiteIssuer(c.Issuer)
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, idpTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, issuer.JoinPath("api/suite/email-domains").String(), nil)
	if err != nil {
		return false, err
	}
	req.SetBasicAuth(c.ClientID, c.ClientSecret)
	req.Header.Set("Accept", "application/json")
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, errors.New("suite email domains unavailable")
	}
	const limit = 16 << 10
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(raw) > limit {
		return false, errors.New("invalid suite email domains response")
	}
	var result struct {
		Domains []string `json:"domains"`
	}
	if json.Unmarshal(raw, &result) != nil || result.Domains == nil || len(result.Domains) > 50 {
		return false, errors.New("invalid suite email domains response")
	}
	return slices.Contains(result.Domains, domain), nil
}

func suiteIssuer(raw string) (*url.URL, error) {
	issuer, err := url.Parse(raw)
	if err != nil || issuer.Host == "" || issuer.User != nil || issuer.RawQuery != "" || issuer.Fragment != "" {
		return nil, errors.New("invalid suite directory issuer")
	}
	ip, _ := netip.ParseAddr(issuer.Hostname())
	if issuer.Scheme != "https" && !(issuer.Scheme == "http" && (ip.IsLoopback() || issuer.Hostname() == "localhost")) {
		return nil, errors.New("suite directory issuer must use HTTPS")
	}
	return issuer, nil
}
