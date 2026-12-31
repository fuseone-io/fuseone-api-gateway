// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"golang.org/x/oauth2"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

// Public OAuth errors. Attach only safe operation names and status codes.
// Provider errors may include response bodies, secrets and request URLs.
var (
	ErrProviderUnavailable     = errors.New("provider not found or disabled")
	ErrLinkedUserUnavailable   = errors.New("linked user not found or disabled")
	ErrNoLinkedAccount         = errors.New("no account linked to this identity")
	ErrProviderRefused         = errors.New("the identity provider refused the sign-in")
	ErrProviderFailed          = errors.New("the identity provider did not answer as expected")
	ErrRedirectNotAllowed      = errors.New("redirect_uri is not allowed")
	ErrInvalidAttempt          = errors.New("the sign-in attempt is invalid or has expired; start again")
	ErrIdentityLinkedElsewhere = errors.New("this identity is already linked to another account")
)

// loginAttemptTTL is how long a started sign-in can be completed.
const loginAttemptTTL = 10 * time.Minute

// providerTemplate holds the well-known OAuth2 endpoints for a provider.
type providerTemplate struct {
	AuthURL     string
	TokenURL    string
	UserInfoURL string
}

var providerTemplates = map[string]providerTemplate{
	"google": {
		AuthURL:     "https://accounts.google.com/o/oauth2/v2/auth",
		TokenURL:    "https://oauth2.googleapis.com/token",
		UserInfoURL: "https://www.googleapis.com/oauth2/v3/userinfo",
	},
	"microsoft": {
		AuthURL:     "https://login.microsoftonline.com/{tenant}/oauth2/v2.0/authorize",
		TokenURL:    "https://login.microsoftonline.com/{tenant}/oauth2/v2.0/token",
		UserInfoURL: "https://graph.microsoft.com/v1.0/me",
	},
	"github": {
		AuthURL:     "https://github.com/login/oauth/authorize",
		TokenURL:    "https://github.com/login/oauth/access_token",
		UserInfoURL: "https://api.github.com/user",
	},
	"okta": {
		AuthURL:     "https://{domain}/oauth2/default/v1/authorize",
		TokenURL:    "https://{domain}/oauth2/default/v1/token",
		UserInfoURL: "https://{domain}/oauth2/default/v1/userinfo",
	},
}

type OAuthService struct {
	repo        *repository.OAuthProviderRepository
	userRepo    *repository.UserRepository
	authService *AuthService
	cfg         *config.AuthConfig
	logger      *zap.Logger
}

func NewOAuthService(
	repo *repository.OAuthProviderRepository,
	userRepo *repository.UserRepository,
	authService *AuthService,
	cfg *config.AuthConfig,
	logger *zap.Logger,
) *OAuthService {
	return &OAuthService{
		repo:        repo,
		userRepo:    userRepo,
		authService: authService,
		cfg:         cfg,
		logger:      logger,
	}
}

func (s *OAuthService) GetEnabledProviders(ctx context.Context) ([]model.PublicOAuthProvider, error) {
	return s.repo.GetEnabled(ctx)
}

// AuthorizeAttempt is a started sign-in: the provider's URL, which carries
// the state, and the binding, which only the browser that started it keeps.
type AuthorizeAttempt struct {
	URL     string `json:"url"`
	State   string `json:"state"`
	Binding string `json:"binding"`
}

// redirectAllowed reports whether uri is one of the configured callback
// addresses, compared exactly.
func (s *OAuthService) redirectAllowed(uri string) bool {
	for _, allowed := range s.cfg.OAuthRedirectURIs {
		if uri != "" && uri == allowed {
			return true
		}
	}
	return false
}

// GetAuthorizeURL starts a sign-in with the provider.
func (s *OAuthService) GetAuthorizeURL(ctx context.Context, providerSlug, redirectURI string) (*AuthorizeAttempt, error) {
	return s.start(ctx, providerSlug, redirectURI, nil)
}

// StartLink starts, for the signed-in owner of userID who confirms the
// account's password and second factor, an attempt that links the identity
// the provider returns to that account.
func (s *OAuthService) StartLink(ctx context.Context, userID uuid.UUID, providerSlug, redirectURI, password, totpCode string) (*AuthorizeAttempt, error) {
	if err := s.authService.ConfirmOwner(ctx, userID, password, totpCode); err != nil {
		return nil, err
	}
	return s.start(ctx, providerSlug, redirectURI, &userID)
}

func (s *OAuthService) start(ctx context.Context, providerSlug, redirectURI string, userID *uuid.UUID) (*AuthorizeAttempt, error) {
	provider, err := s.repo.GetByProvider(ctx, providerSlug)
	if err != nil {
		return nil, fmt.Errorf("fetching provider: %w", err)
	}
	if provider == nil || !provider.IsEnabled {
		return nil, ErrProviderUnavailable
	}
	if !s.redirectAllowed(redirectURI) {
		return nil, ErrRedirectNotAllowed
	}

	state, err := randomToken()
	if err != nil {
		return nil, fmt.Errorf("generating state: %w", err)
	}
	binding, err := randomToken()
	if err != nil {
		return nil, fmt.Errorf("generating binding: %w", err)
	}
	verifier := oauth2.GenerateVerifier()
	if err := s.repo.CreateLoginAttempt(ctx, &model.OAuthLoginAttempt{
		StateHash:         hashToken(state),
		BindingHash:       hashToken(binding),
		Provider:          provider.Provider,
		ProviderID:        &provider.ID,
		ProviderUpdatedAt: &provider.UpdatedAt,
		RedirectURI:       redirectURI,
		CodeVerifier:      verifier,
		ExpiresAt:         time.Now().Add(loginAttemptTTL),
		UserID:            userID,
	}); err != nil {
		return nil, err
	}

	cfg := s.buildOAuth2Config(provider, redirectURI)
	url := cfg.AuthCodeURL(state, oauth2.AccessTypeOffline, oauth2.S256ChallengeOption(verifier))
	return &AuthorizeAttempt{URL: url, State: state, Binding: binding}, nil
}

// consumeAttempt spends the attempt that state names and checks that the
// callback comes from the browser, for the provider and to the address it
// was started with, in time. Any mismatch spends it as well.
func (s *OAuthService) consumeAttempt(ctx context.Context, provider *model.OAuthProvider, state, binding, redirectURI string) (*model.OAuthLoginAttempt, error) {
	attempt, err := s.repo.ConsumeLoginAttempt(ctx, hashToken(state))
	if err != nil {
		return nil, err
	}
	if provider == nil || !provider.IsEnabled {
		return nil, ErrProviderUnavailable
	}
	if attempt == nil ||
		subtle.ConstantTimeCompare([]byte(attempt.BindingHash), []byte(hashToken(binding))) != 1 ||
		attempt.Provider != provider.Provider ||
		attempt.ProviderID == nil || *attempt.ProviderID != provider.ID ||
		attempt.ProviderUpdatedAt == nil || !attempt.ProviderUpdatedAt.Equal(provider.UpdatedAt) ||
		attempt.RedirectURI != redirectURI ||
		!s.redirectAllowed(redirectURI) ||
		!time.Now().Before(attempt.ExpiresAt) {
		return nil, ErrInvalidAttempt
	}
	return attempt, nil
}

func (s *OAuthService) HandleCallback(ctx context.Context, providerSlug, code, state, binding, redirectURI string) (*TokenResponse, error) {
	provider, err := s.repo.GetByProvider(ctx, providerSlug)
	if err != nil {
		return nil, fmt.Errorf("fetching provider: %w", err)
	}
	attempt, err := s.consumeAttempt(ctx, provider, state, binding, redirectURI)
	if err != nil {
		return nil, err
	}

	cfg := s.buildOAuth2Config(provider, attempt.RedirectURI)

	userInfo, err := s.userInfoForCode(ctx, provider, cfg, code, attempt.CodeVerifier)
	if err != nil {
		return nil, err
	}

	user, err := s.resolveIdentity(ctx, provider, attempt, userInfo)
	if err != nil {
		return nil, err
	}

	// Generate JWT tokens using auth service internals
	role, err := s.userRepo.GetRoleByID(ctx, user.RoleID)
	if err != nil || role == nil {
		return nil, fmt.Errorf("fetching user role: %w", err)
	}

	accessToken, expiresAt, err := s.authService.generateAccessToken(user, role)
	if err != nil {
		return nil, fmt.Errorf("generating access token: %w", err)
	}

	refreshToken, err := s.authService.generateRefreshToken(ctx, user, nil)
	if errors.Is(err, repository.ErrAccountChanged) {
		return nil, ErrInvalidAttempt
	}
	if err != nil {
		return nil, fmt.Errorf("generating refresh token: %w", err)
	}

	s.userRepo.UpdateLastLogin(ctx, user.ID)

	user.PasswordHash = nil
	user.TOTPSecret = ""
	user.RoleName = role.Name

	return &TokenResponse{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		ExpiresAt:    expiresAt,
		User:         *user,
	}, nil
}

// OAuthIdentitySource names who asserts a provider's subjects: the address
// whose answer carries the subject, which for a provider with a tenant or
// a domain includes it. A link holds only while its provider configuration
// still asks the same source.
func OAuthIdentitySource(provider *model.OAuthProvider) string {
	var extra map[string]string
	_ = json.Unmarshal(provider.ExtraConfig, &extra)
	switch provider.Provider {
	case "microsoft":
		tenant := extra["tenant_id"]
		if tenant == "" {
			tenant = "common"
		}
		return "https://login.microsoftonline.com/" + tenant
	case "okta":
		return "https://" + extra["domain"] + "/oauth2/default"
	case "oidc":
		return extra["userinfo_url"]
	default:
		return providerTemplates[provider.Provider].UserInfoURL
	}
}

// resolveIdentity returns the account the provider's identity signs in to.
// A link attempt links it to the account that started the attempt. Other
// attempts use the identity's link; without one, they create an account if
// the provider allows it and no account has that email address. An email
// address never links an identity to an existing account.
func (s *OAuthService) resolveIdentity(ctx context.Context, provider *model.OAuthProvider, attempt *model.OAuthLoginAttempt, info *oauthUserInfo) (*model.User, error) {
	source := OAuthIdentitySource(provider)
	if source == "" {
		return nil, fmt.Errorf("%w: no identity source configured", ErrProviderFailed)
	}
	link := &model.UserOAuthLink{
		Provider:       provider.Provider,
		ProviderID:     provider.ID,
		IdentitySource: source,
		ProviderUID:    info.ProviderUID,
		Email:          info.Email,
	}

	if attempt.UserID != nil {
		user, err := s.activeUser(ctx, *attempt.UserID)
		if err != nil {
			return nil, err
		}
		link.UserID = user.ID
		held, err := s.repo.LinkIdentity(ctx, link)
		if err != nil {
			return nil, err
		}
		if held.UserID != user.ID {
			return nil, ErrIdentityLinkedElsewhere
		}
		s.logger.Info("oauth identity linked",
			zap.String("user_id", user.ID.String()), zap.String("provider", provider.Provider))
		return user, nil
	}

	held, err := s.repo.GetUserLink(ctx, provider.ID, source, info.ProviderUID)
	if err != nil {
		return nil, err
	}
	if held != nil {
		return s.activeUser(ctx, held.UserID)
	}
	if !provider.AutoCreateUsers {
		return nil, ErrNoLinkedAccount
	}
	return s.createLinkedUser(ctx, provider, info, link)
}

func (s *OAuthService) activeUser(ctx context.Context, id uuid.UUID) (*model.User, error) {
	user, err := s.userRepo.GetByID(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("fetching linked user: %w", err)
	}
	// A service account signs in as no one, single sign-on included.
	if user == nil || !user.IsActive || user.Kind != model.UserKindPerson {
		return nil, ErrLinkedUserUnavailable
	}
	return user, nil
}

// createLinkedUser creates an account for an identity the provider may
// provision, unless an account already has its email address: that account
// is not its owner's to take.
func (s *OAuthService) createLinkedUser(ctx context.Context, provider *model.OAuthProvider, info *oauthUserInfo, link *model.UserOAuthLink) (*model.User, error) {
	if info.Email != "" {
		existing, err := s.userRepo.GetByEmail(ctx, info.Email)
		if err != nil {
			return nil, fmt.Errorf("looking up user by email: %w", err)
		}
		if existing != nil {
			return nil, ErrNoLinkedAccount
		}
	}

	roleID := provider.DefaultRoleID
	if roleID == nil {
		viewerRole, err := s.userRepo.GetRoleByName(ctx, "viewer")
		if err != nil {
			return nil, fmt.Errorf("fetching viewer role: %w", err)
		}
		if viewerRole != nil {
			roleID = &viewerRole.ID
		}
	}
	if roleID == nil {
		return nil, fmt.Errorf("no default role configured for auto-provisioning")
	}

	username := s.generateUsername(info)
	displayName := info.DisplayName
	if displayName == "" {
		displayName = username
	}
	var email *string
	if info.Email != "" {
		email = &info.Email
	}
	user := &model.User{
		Username:    username,
		Email:       email,
		DisplayName: displayName,
		RoleID:      *roleID,
		IsActive:    true,
	}
	created, err := s.repo.ProvisionIdentity(ctx, user, link)
	if err != nil {
		return nil, err
	}
	if !created {
		return nil, ErrNoLinkedAccount
	}
	return user, nil
}

func (s *OAuthService) buildOAuth2Config(provider *model.OAuthProvider, redirectURI string) *oauth2.Config {
	var authURL, tokenURL string

	tmpl, ok := providerTemplates[provider.Provider]
	if ok {
		authURL = tmpl.AuthURL
		tokenURL = tmpl.TokenURL
	}

	// Apply extra_config substitutions
	var extra map[string]string
	json.Unmarshal(provider.ExtraConfig, &extra)

	if provider.Provider == "microsoft" {
		tenant := extra["tenant_id"]
		if tenant == "" {
			tenant = "common"
		}
		authURL = strings.ReplaceAll(authURL, "{tenant}", tenant)
		tokenURL = strings.ReplaceAll(tokenURL, "{tenant}", tenant)
	} else if provider.Provider == "okta" {
		domain := extra["domain"]
		authURL = strings.ReplaceAll(authURL, "{domain}", domain)
		tokenURL = strings.ReplaceAll(tokenURL, "{domain}", domain)
	} else if provider.Provider == "oidc" {
		// Generic OIDC — all URLs from extra_config
		authURL = extra["authorization_url"]
		tokenURL = extra["token_url"]
	}

	scopes := provider.Scopes
	if len(scopes) == 0 {
		scopes = []string{"openid", "email", "profile"}
	}

	return &oauth2.Config{
		ClientID:     provider.ClientID,
		ClientSecret: provider.ClientSecret,
		Endpoint: oauth2.Endpoint{
			AuthURL:  authURL,
			TokenURL: tokenURL,
		},
		RedirectURL: redirectURI,
		Scopes:      scopes,
	}
}

type oauthUserInfo struct {
	ProviderUID string
	Email       string
	DisplayName string
}

const maxUserInfoBytes = 1 << 20

func (s *OAuthService) userInfoForCode(ctx context.Context, provider *model.OAuthProvider, cfg *oauth2.Config, code, verifier string) (*oauthUserInfo, error) {
	// Bound the provider calls independently of the subsequent database work.
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	token, err := cfg.Exchange(ctx, code, oauth2.VerifierOption(verifier))
	if err != nil {
		var response *oauth2.RetrieveError
		if errors.As(err, &response) && response.Response != nil {
			status := response.Response.StatusCode
			outcome := ErrProviderFailed
			// Throttling, transport and client configuration errors are not
			// a refusal of the user's sign-in. Some providers use HTTP 200.
			if status < 500 && status != http.StatusTooManyRequests && status != http.StatusRequestTimeout {
				switch response.ErrorCode {
				case "invalid_grant", "access_denied", "bad_verification_code":
					outcome = ErrProviderRefused
				}
			}
			return nil, fmt.Errorf("%w: token exchange (HTTP %d)", outcome, status)
		}
		return nil, fmt.Errorf("%w: token exchange failed", ErrProviderFailed)
	}

	info, err := s.fetchUserInfo(ctx, provider, token)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrProviderFailed, err)
	}
	if strings.TrimSpace(info.ProviderUID) == "" {
		return nil, fmt.Errorf("%w: userinfo missing subject", ErrProviderFailed)
	}
	return info, nil
}

func (s *OAuthService) fetchUserInfo(ctx context.Context, provider *model.OAuthProvider, token *oauth2.Token) (*oauthUserInfo, error) {
	var userInfoURL string

	tmpl, ok := providerTemplates[provider.Provider]
	if ok {
		userInfoURL = tmpl.UserInfoURL
	}

	var extra map[string]string
	json.Unmarshal(provider.ExtraConfig, &extra)

	if provider.Provider == "okta" {
		domain := extra["domain"]
		userInfoURL = strings.ReplaceAll(userInfoURL, "{domain}", domain)
	} else if provider.Provider == "oidc" {
		userInfoURL = extra["userinfo_url"]
	}

	client := oauth2.NewClient(ctx, oauth2.StaticTokenSource(token))
	req, err := http.NewRequestWithContext(ctx, "GET", userInfoURL, nil)
	if err != nil {
		return nil, errors.New("building userinfo request failed")
	}
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("userinfo request failed")
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("userinfo (HTTP %d)", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxUserInfoBytes+1))
	if err != nil {
		return nil, errors.New("reading userinfo failed")
	}
	if len(body) > maxUserInfoBytes {
		return nil, errors.New("userinfo too large")
	}

	var data map[string]interface{}
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, errors.New("invalid userinfo response")
	}

	return s.extractUserInfo(provider.Provider, data), nil
}

func (s *OAuthService) extractUserInfo(providerSlug string, data map[string]interface{}) *oauthUserInfo {
	info := &oauthUserInfo{}

	switch providerSlug {
	case "google":
		info.ProviderUID = getString(data, "sub")
		info.Email = getString(data, "email")
		info.DisplayName = getString(data, "name")

	case "microsoft":
		info.ProviderUID = getString(data, "id")
		info.Email = getString(data, "mail")
		if info.Email == "" {
			info.Email = getString(data, "userPrincipalName")
		}
		info.DisplayName = getString(data, "displayName")

	case "github":
		if id, ok := data["id"]; ok {
			info.ProviderUID = fmt.Sprintf("%v", id)
		}
		info.Email = getString(data, "email")
		info.DisplayName = getString(data, "name")
		if info.DisplayName == "" {
			info.DisplayName = getString(data, "login")
		}

	default: // okta, oidc
		info.ProviderUID = getString(data, "sub")
		info.Email = getString(data, "email")
		info.DisplayName = getString(data, "name")
	}

	return info
}

func (s *OAuthService) generateUsername(info *oauthUserInfo) string {
	if info.Email != "" {
		parts := strings.SplitN(info.Email, "@", 2)
		return parts[0]
	}
	return "user-" + uuid.New().String()[:8]
}

func getString(m map[string]interface{}, key string) string {
	if v, ok := m[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// randomToken returns 256 random bits, URL-safe.
func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
