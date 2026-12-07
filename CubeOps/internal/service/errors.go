// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"errors"
	"fmt"
	"net/http"
)

// Sentinel errors used by the service layer. HTTP handlers map these to
// status codes; tests assert on them without depending on HTTP details.
var (
	// ErrInvalidCredentials is returned on bad username/password.
	ErrInvalidCredentials = errors.New("invalid credentials")
	// ErrInvalidOldPassword is returned on change-password with wrong current password.
	ErrInvalidOldPassword = errors.New("current password is incorrect or user not found")
	// ErrInvalidRefreshToken is returned when a refresh token is invalid or expired.
	ErrInvalidRefreshToken = errors.New("invalid or expired refresh token")
	// ErrUnauthenticated is returned when a request requires an authenticated user.
	ErrUnauthenticated = errors.New("authentication required")
	// ErrNotFound is returned when a requested resource does not exist.
	ErrNotFound = errors.New("not found")
)

// Error is a service error. Message is returned to clients. Cause is for logs.
type Error struct {
	Status  int
	Code    string // optional
	Message string
	Cause   error // logged, not returned
}

func (e *Error) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("%s: %v", e.Message, e.Cause)
	}
	return e.Message
}

func (e *Error) Unwrap() error { return e.Cause }

func NewError(status int, msg string) *Error { return &Error{Status: status, Message: msg} }

func NewBadRequest(msg string) *Error { return &Error{Status: http.StatusBadRequest, Message: msg} }

func NewNotFound(msg string) *Error {
	return &Error{Status: http.StatusNotFound, Message: msg, Code: "not_found"}
}

func NewConflict(msg string) *Error {
	return &Error{Status: http.StatusConflict, Message: msg, Code: "conflict"}
}

func NewBadGateway(msg string) *Error { return &Error{Status: http.StatusBadGateway, Message: msg} }

func NewInternal(msg string) *Error {
	return &Error{Status: http.StatusInternalServerError, Message: msg}
}
