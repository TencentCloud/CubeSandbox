// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

// Package service contains CubeOps business logic.
package service

import (
	"context"
	"fmt"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/crypto"
	"github.com/tencentcloud/CubeSandbox/CubeOps/internal/logging"
)

// RefreshClaims holds the refresh-token claims the service layer needs.
type RefreshClaims struct {
	Username string
	TokenID  string
}

// TokenIssuer issues and verifies tokens for AuthService.
type TokenIssuer interface {
	GenerateAccessToken(username string) (string, error)
	GenerateRefreshToken(username string) (string, string, error)
	VerifyRefreshToken(token string) (*RefreshClaims, error)
	AccessTTL() time.Duration
}

// UserStore stores user passwords and refresh tokens for AuthService.
type UserStore interface {
	// GetUserPassword returns ("", nil) for a missing user.
	GetUserPassword(ctx context.Context, username string) (string, error)
	SetUserPassword(ctx context.Context, username, passwordHash string) error
	CreateRefreshToken(ctx context.Context, tokenID, username string) error
	IsRefreshTokenRevoked(ctx context.Context, tokenID string) (bool, error)
	RevokeRefreshToken(ctx context.Context, tokenID string) error
	RevokeAllRefreshTokensForUser(ctx context.Context, username string) error
}

// AuthService handles login / password change / token refresh.
type AuthService struct {
	store UserStore
	jm    TokenIssuer
}

// NewAuthService constructs an AuthService.
func NewAuthService(s UserStore, jm TokenIssuer) *AuthService {
	return &AuthService{store: s, jm: jm}
}

// LoginResult is what Login returns to the HTTP layer.
type LoginResult struct {
	AccessToken   string
	RefreshToken  string
	Username      string
	ExpiresInSecs int64
}

// Login validates credentials and returns access + refresh tokens.
func (s *AuthService) Login(ctx context.Context, username, password string) (*LoginResult, error) {
	if username == "" || password == "" {
		return nil, NewBadRequest("username and password are required")
	}
	stored, err := s.store.GetUserPassword(ctx, username)
	if err != nil {
		return nil, fmt.Errorf("failed to read user: %w", err)
	}
	if stored == "" || !crypto.VerifyPassword(stored, password) {
		return nil, ErrInvalidCredentials
	}
	accessToken, err := s.jm.GenerateAccessToken(username)
	if err != nil {
		return nil, fmt.Errorf("generate access token: %w", err)
	}
	refreshToken, tokenID, err := s.jm.GenerateRefreshToken(username)
	if err != nil {
		return nil, fmt.Errorf("generate refresh token: %w", err)
	}
	// Persist the refresh token so it can be revoked.
	if err := s.store.CreateRefreshToken(ctx, tokenID, username); err != nil {
		return nil, fmt.Errorf("persist refresh token: %w", err)
	}
	return &LoginResult{
		AccessToken:   accessToken,
		RefreshToken:  refreshToken,
		Username:      username,
		ExpiresInSecs: int64(s.jm.AccessTTL().Seconds()),
	}, nil
}

// Refresh rotates the refresh token and returns new access and refresh tokens.
func (s *AuthService) Refresh(ctx context.Context, refreshToken string) (string, string, error) {
	if refreshToken == "" {
		return "", "", NewBadRequest("refreshToken is required")
	}
	claims, err := s.jm.VerifyRefreshToken(refreshToken)
	if err != nil {
		return "", "", ErrInvalidRefreshToken
	}
	// Reject a revoked refresh token.
	revoked, err := s.store.IsRefreshTokenRevoked(ctx, claims.TokenID)
	if err != nil {
		return "", "", fmt.Errorf("check refresh token revocation: %w", err)
	}
	if revoked {
		return "", "", ErrInvalidRefreshToken
	}
	// Generate new access token.
	accessToken, err := s.jm.GenerateAccessToken(claims.Username)
	if err != nil {
		return "", "", fmt.Errorf("generate access token: %w", err)
	}
	// Rotate the refresh token.
	newRefreshToken, newTokenID, err := s.jm.GenerateRefreshToken(claims.Username)
	if err != nil {
		return "", "", fmt.Errorf("generate refresh token: %w", err)
	}
	if err := s.store.CreateRefreshToken(ctx, newTokenID, claims.Username); err != nil {
		return "", "", fmt.Errorf("persist new refresh token: %w", err)
	}
	if err := s.store.RevokeRefreshToken(ctx, claims.TokenID); err != nil {
		// Revocation failure is logged. The new tokens still stand.
		logging.G(ctx).Warnf("refresh: failed to revoke old token: tokenID=%q err=%q", claims.TokenID, err.Error())
	}
	return accessToken, newRefreshToken, nil
}

// ChangePassword updates the authenticated user's password.
// username comes from the auth context, not the request body.
func (s *AuthService) ChangePassword(ctx context.Context, username, oldPassword, newPassword string) error {
	if username == "" {
		return ErrUnauthenticated
	}
	if oldPassword == "" || newPassword == "" {
		return NewBadRequest("oldPassword and newPassword are required")
	}
	if len(newPassword) < 4 {
		return NewBadRequest("new password must be at least 4 characters")
	}
	stored, err := s.store.GetUserPassword(ctx, username)
	if err != nil {
		return fmt.Errorf("failed to read user: %w", err)
	}
	if stored == "" || !crypto.VerifyPassword(stored, oldPassword) {
		return ErrInvalidOldPassword
	}
	newHash, err := crypto.HashPassword(newPassword)
	if err != nil {
		return fmt.Errorf("hash password: %w", err)
	}
	if err := s.store.SetUserPassword(ctx, username, newHash); err != nil {
		return fmt.Errorf("update password: %w", err)
	}
	// Revoke this user's refresh tokens.
	if err := s.store.RevokeAllRefreshTokensForUser(ctx, username); err != nil {
		// Revocation failure is logged. The password change stands.
		logging.G(ctx).Warnf("change password: failed to revoke refresh tokens: username=%q err=%q", username, err.Error())
	}
	return nil
}
