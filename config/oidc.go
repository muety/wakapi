package config

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

type OidcProvider struct {
	Name          string
	DisplayName   string
	UsernameClaim string
	OAuth2        *oauth2.Config
	Verifier      *oidc.IDTokenVerifier
	UsePKCE       bool
}

type IdTokenPayload struct {
	Issuer            string         `json:"iss"`
	Subject           string         `json:"sub"`
	Expiry            int64          `json:"exp"`
	Name              string         `json:"name"`
	Nickname          string         `json:"nickname"`
	PreferredUsername string         `json:"preferred_username"`
	Email             string         `json:"email"`
	EmailVerified     bool           `json:"email_verified"`
	ProviderName      string         `json:"provider_name"` // custom field, not part of actual id token response
	AllClaims         map[string]any `json:"-"`
	UsernameClaim     string         `json:"-"`
}

func (token *IdTokenPayload) Username() string {
	// Check custom claim first if configured
	if token.UsernameClaim != "" {
		if val := token.getClaimValue(token.UsernameClaim); val != "" {
			return val
		}
	}
	// Fall back to default behavior
	// https://openid.net/specs/openid-connect-core-1_0.html#StandardClaims
	if s := strings.TrimSpace(token.PreferredUsername); s != "" {
		return s
	}
	if s := strings.TrimSpace(token.Nickname); s != "" {
		return s
	}
	if s := strings.TrimSpace(token.Subject); s != "" {
		return s
	}
	return ""
}

func (token *IdTokenPayload) getClaimValue(claimName string) string {
	if token.AllClaims != nil {
		if val, ok := token.AllClaims[claimName]; ok {
			if strVal, ok := val.(string); ok {
				return strings.TrimSpace(strVal)
			}
		}
	}
	return ""
}

var oidcProviders = make(map[string]*OidcProvider)

func GetOidcContext(ctx context.Context) context.Context {
	tp := http.DefaultTransport.(*http.Transport).Clone()
	tp.DisableCompression = true
	tp.TLSClientConfig = &tls.Config{
		InsecureSkipVerify: cfg.Security.OidcInsecure,
	}
	return oidc.ClientContext(ctx, &http.Client{
		Transport: tp,
	})
}

// resolved against announced "code_challenge_methods_supported" claim for auto-mode, otherwise enforced as per config setting
func resolveUsePKCE(mode string, advertisedMethods []string) bool {
	switch strings.ToLower(mode) {
	case OidcPkceAlways:
		return true
	case OidcPkceNever:
		return false
	default: // OidcPkceAuto (also treats empty string as auto)
		return slices.Contains(advertisedMethods, "S256")
	}
}

func RegisterOidcProvider(providerCfg *oidcProviderConfig) {
	cfg := Get()

	provider, err := oidc.NewProvider(GetOidcContext(context.Background()), providerCfg.Endpoint)
	if err != nil {
		Log().Fatal(fmt.Sprintf("failed to initialize oidc provider at %s", providerCfg.Endpoint), "error", err)
		return
	}

	name := strings.ToLower(providerCfg.Name)
	if _, ok := oidcProviders[name]; ok {
		slog.Warn("duplicate oidc provider name after normalization, overwriting previous registration", "provider", name)
	}

	scopes := []string{oidc.ScopeOpenID, oidc.ScopeProfile, oidc.ScopeEmail}
	for _, s := range providerCfg.Scopes {
		if s != oidc.ScopeOpenID && s != oidc.ScopeProfile && s != oidc.ScopeEmail {
			scopes = append(scopes, s)
		}
	}

	oauth2Conf := oauth2.Config{
		ClientID:     providerCfg.ClientID,
		ClientSecret: providerCfg.ClientSecret,
		RedirectURL:  fmt.Sprintf("%s/oidc/%s/callback", cfg.Server.GetPublicUrl(), name),
		Endpoint:     provider.Endpoint(),
		Scopes:       scopes,
	}

	// claims may be unavailable if the provider was constructed from a config instead of discovery, in which case we treat PKCE support as "not advertised"
	var discoveryMeta struct {
		CodeChallengeMethodsSupported []string `json:"code_challenge_methods_supported"`
	}
	if err := provider.Claims(&discoveryMeta); err != nil {
		slog.Debug("failed to read oidc discovery metadata, assuming pkce support is not advertised", "provider", name, "error", err)
	}
	usePKCE := resolveUsePKCE(providerCfg.PKCE, discoveryMeta.CodeChallengeMethodsSupported)

	oidcProviders[name] = &OidcProvider{
		Name:          name,
		DisplayName:   providerCfg.String(),
		UsernameClaim: providerCfg.UsernameClaim,
		OAuth2:        &oauth2Conf,
		Verifier:      provider.Verifier(&oidc.Config{ClientID: providerCfg.ClientID}),
		UsePKCE:       usePKCE,
	}
}

func GetOidcProvider(name string) (*OidcProvider, error) {
	provider, ok := oidcProviders[strings.ToLower(name)]
	if !ok {
		return nil, fmt.Errorf("oidc provider not found: %s", name)
	}
	return provider, nil
}

func MustGetOidcProvider(name string) *OidcProvider {
	provider, _ := GetOidcProvider(name)
	return provider
}
