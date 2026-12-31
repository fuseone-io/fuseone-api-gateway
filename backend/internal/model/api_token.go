// Copyright 2026 FuseOne
// SPDX-License-Identifier: Apache-2.0

package model

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"regexp"
	"slices"
	"time"

	"github.com/google/uuid"
)

// APITokenPrefix starts every API token, which tells it apart from a
// console session's JWT in the Authorization header.
const APITokenPrefix = "fogw_"

// apiTokenShown is how much of a token is kept in clear to tell tokens
// apart: the prefix and 7 of its 43 random characters.
const apiTokenShown = len(APITokenPrefix) + 7

// APIToken is an API token as listed: never its secret nor its hash.
type APIToken struct {
	ID            uuid.UUID  `json:"id"`
	Name          string     `json:"name"`
	Description   string     `json:"description"`
	OwnerID       uuid.UUID  `json:"owner_id"`
	OwnerUsername string     `json:"owner_username"`
	CreatedBy     *uuid.UUID `json:"created_by,omitempty"`
	Prefix        string     `json:"prefix"`
	Permissions   []string   `json:"permissions"`
	ExpiresAt     time.Time  `json:"expires_at"`
	LastUsedAt    *time.Time `json:"last_used_at,omitempty"`
	LastUsedIP    string     `json:"last_used_ip,omitempty"`
	RevokedAt     *time.Time `json:"revoked_at,omitempty"`
	RevokedBy     *uuid.UUID `json:"revoked_by,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	// Status is active, expired or revoked, as of the answer.
	Status string `json:"status"`
	// OwnerKind is person or service.
	OwnerKind string `json:"owner_kind"`
}

// StatusAt is active, expired or revoked at now.
func (t *APIToken) StatusAt(now time.Time) string {
	switch {
	case t.RevokedAt != nil:
		return "revoked"
	case !t.ExpiresAt.After(now):
		return "expired"
	default:
		return "active"
	}
}

// CreateAPITokenRequest asks for a token. OwnerID, when given, is another
// user's (a service account), which needs users:write.
type CreateAPITokenRequest struct {
	Name        string     `json:"name"`
	Description string     `json:"description"`
	Permissions []string   `json:"permissions"`
	ExpiresAt   time.Time  `json:"expires_at"`
	OwnerID     *uuid.UUID `json:"owner_id,omitempty"`
}

// CreatedAPIToken is the answer to a creation: the only time the token
// itself is shown.
type CreatedAPIToken struct {
	APIToken
	Token string `json:"token"`
}

// NewAPIToken draws a token: 32 random bytes after the prefix. It returns
// the token, the part shown to tell it apart, and the hash to store.
func NewAPIToken() (token, shown, hash string, err error) {
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return "", "", "", err
	}
	token = APITokenPrefix + base64.RawURLEncoding.EncodeToString(secret[:])
	return token, token[:apiTokenShown], HashAPIToken(token), nil
}

// HashAPIToken is the stored form of a token: its SHA-256 in hex. The
// token carries 256 random bits, so a plain hash is enough to keep it.
func HashAPIToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

var permissionPattern = regexp.MustCompile(`^(\*|[a-z][a-z0-9_]*:[a-z]+)$`)

// ValidPermission reports whether p is written as a permission: * or
// resource:action.
func ValidPermission(p string) bool {
	return permissionPattern.MatchString(p)
}

// GrantsPermission checks one grant. In particular, only an explicit
// wildcard can authorize a wildcard grant.
func GrantsPermission(grants []string, permission string) bool {
	return slices.Contains(grants, "*") || slices.Contains(grants, permission)
}

// APITokenIdentity is who a valid token acts as: its owner, with the
// owner's current role, and the token's own permissions.
type APITokenIdentity struct {
	TokenID          uuid.UUID
	TokenName        string
	TokenPermissions []string
	UserID           uuid.UUID
	Username         string
	Role             string
	RolePermissions  []string
	// OwnerKind is person or service.
	OwnerKind string
}
