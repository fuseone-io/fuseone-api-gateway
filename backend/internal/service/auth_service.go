// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/pquerna/otp/totp"
	"golang.org/x/crypto/bcrypt"

	"github.com/fuseone/api-gateway/internal/config"
	"github.com/fuseone/api-gateway/internal/middleware"
	"github.com/fuseone/api-gateway/internal/model"
	"github.com/fuseone/api-gateway/internal/repository"
)

// Refusals of a sign-in. Their text is what the caller is told, and the
// console and the portal rely on it; any other error is a server failure.
var (
	ErrInvalidCredentials  = errors.New("invalid credentials")
	ErrAccountDisabled     = errors.New("account is disabled")
	ErrTOTPRequired        = errors.New("totp_required")
	ErrInvalidTOTP         = errors.New("invalid TOTP code")
	ErrInvalidRefreshToken = errors.New("invalid refresh token")
)

// compareHash is bcrypt's comparison; tests count its calls.
var compareHash = bcrypt.CompareHashAndPassword

// absentHash stands in for the hash of an account that does not exist or has
// no password, so that every sign-in costs one comparison.
var absentHash = sync.OnceValue(func() []byte {
	hash, err := bcrypt.GenerateFromPassword([]byte("no account has this password"), bcrypt.DefaultCost)
	if err != nil {
		panic(err)
	}
	return hash
})

type AuthService struct {
	userRepo *repository.UserRepository
	cfg      *config.AuthConfig
}

func NewAuthService(userRepo *repository.UserRepository, cfg *config.AuthConfig) *AuthService {
	// Generate the fallback before the first login request.
	_ = absentHash()
	return &AuthService{userRepo: userRepo, cfg: cfg}
}

type LoginRequest struct {
	Username string `json:"username" binding:"required"`
	Password string `json:"password" binding:"required"`
	TOTPCode string `json:"totp_code,omitempty"`
}

type TokenResponse struct {
	AccessToken  string     `json:"access_token"`
	RefreshToken string     `json:"refresh_token"`
	ExpiresAt    time.Time  `json:"expires_at"`
	User         model.User `json:"user"`
}

func (s *AuthService) Login(ctx context.Context, req LoginRequest) (*TokenResponse, error) {
	user, err := s.userRepo.GetByUsername(ctx, req.Username)
	if err != nil {
		return nil, fmt.Errorf("finding user: %w", err)
	}
	if err := checkCredentials(user, req.Password, req.TOTPCode); err != nil {
		return nil, err
	}

	// Get role permissions
	role, err := s.userRepo.GetRoleByID(ctx, user.RoleID)
	if err != nil || role == nil {
		return nil, fmt.Errorf("finding role: %w", err)
	}

	// Generate tokens
	accessToken, expiresAt, err := s.generateAccessToken(user, role)
	if err != nil {
		return nil, fmt.Errorf("generating access token: %w", err)
	}

	refreshToken, err := s.generateRefreshToken(ctx, user, nil)
	if errors.Is(err, repository.ErrAccountChanged) {
		return nil, ErrInvalidCredentials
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

// ConfirmOwner checks that whoever is signed in as userID knows the
// account's password, and its second factor if it has one.
func (s *AuthService) ConfirmOwner(ctx context.Context, userID uuid.UUID, password, totpCode string) error {
	user, err := s.userRepo.GetByID(ctx, userID)
	if err != nil {
		return fmt.Errorf("finding user: %w", err)
	}
	return checkCredentials(user, password, totpCode)
}

// checkCredentials checks a password, then the second factor. The password
// is checked first: only who knows it learns more about the account, such
// as that it is disabled. A missing account or password costs a comparison
// too, and so does a service account, which signs in as no one.
func checkCredentials(user *model.User, password, totpCode string) error {
	if user == nil || user.Kind != model.UserKindPerson || user.PasswordHash == nil {
		_ = compareHash(absentHash(), []byte(password))
		return ErrInvalidCredentials
	}
	if err := compareHash([]byte(*user.PasswordHash), []byte(password)); err != nil {
		return ErrInvalidCredentials
	}
	if !user.IsActive {
		return ErrAccountDisabled
	}
	if user.TOTPEnabled {
		if totpCode == "" {
			return ErrTOTPRequired
		}
		if !totp.Validate(totpCode, user.TOTPSecret) {
			return ErrInvalidTOTP
		}
	}
	return nil
}

func (s *AuthService) RefreshAccessToken(ctx context.Context, refreshTokenStr string) (*TokenResponse, error) {
	hash := hashToken(refreshTokenStr)
	rt, err := s.userRepo.GetRefreshToken(ctx, hash)
	if err != nil {
		return nil, fmt.Errorf("finding refresh token: %w", err)
	}
	if rt == nil || time.Now().After(rt.ExpiresAt) {
		return nil, ErrInvalidRefreshToken
	}

	user, err := s.userRepo.GetByID(ctx, rt.UserID)
	if err != nil {
		return nil, fmt.Errorf("finding user: %w", err)
	}
	if user == nil || user.Kind != model.UserKindPerson {
		return nil, ErrInvalidRefreshToken
	}
	if !user.IsActive {
		// A disabled account gets no replacement. Retire this token as before.
		if err := s.userRepo.RevokeRefreshToken(ctx, hash); err != nil {
			return nil, fmt.Errorf("revoking refresh token: %w", err)
		}
		return nil, ErrAccountDisabled
	}

	role, err := s.userRepo.GetRoleByID(ctx, user.RoleID)
	if err != nil || role == nil {
		return nil, fmt.Errorf("finding role: %w", err)
	}

	accessToken, expiresAt, err := s.generateAccessToken(user, role)
	if err != nil {
		return nil, fmt.Errorf("generating access token: %w", err)
	}

	newRefreshToken, err := s.generateRefreshToken(ctx, user, rt)
	if errors.Is(err, repository.ErrAccountChanged) {
		return nil, ErrInvalidRefreshToken
	}
	if err != nil {
		return nil, fmt.Errorf("generating refresh token: %w", err)
	}

	user.PasswordHash = nil
	user.TOTPSecret = ""
	user.RoleName = role.Name

	return &TokenResponse{
		AccessToken:  accessToken,
		RefreshToken: newRefreshToken,
		ExpiresAt:    expiresAt,
		User:         *user,
	}, nil
}

func (s *AuthService) Logout(ctx context.Context, refreshTokenStr string) error {
	hash := hashToken(refreshTokenStr)
	return s.userRepo.RevokeRefreshToken(ctx, hash)
}

func (s *AuthService) generateAccessToken(user *model.User, role *model.Role) (string, time.Time, error) {
	expiresAt := time.Now().Add(time.Duration(s.cfg.JWTExpiryMinutes) * time.Minute)

	claims := middleware.JWTClaims{
		UserID:      user.ID,
		Username:    user.Username,
		Role:        role.Name,
		Permissions: role.Permissions,
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(expiresAt),
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			Issuer:    "fuseone-gateway",
		},
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	tokenStr, err := token.SignedString([]byte(s.cfg.JWTSecret))
	if err != nil {
		return "", time.Time{}, err
	}

	return tokenStr, expiresAt, nil
}

func (s *AuthService) generateRefreshToken(ctx context.Context, user *model.User, previous *model.RefreshToken) (string, error) {
	tokenID := uuid.New()
	tokenStr := tokenID.String()
	hash := hashToken(tokenStr)

	rt := &model.RefreshToken{
		ID:        uuid.New(),
		UserID:    user.ID,
		TokenHash: hash,
		ExpiresAt: time.Now().AddDate(0, 0, s.cfg.RefreshExpiryDays),
	}

	if err := s.userRepo.IssueRefreshToken(ctx, user, previous, rt); err != nil {
		return "", fmt.Errorf("storing refresh token: %w", err)
	}

	return tokenStr, nil
}

func hashToken(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}
