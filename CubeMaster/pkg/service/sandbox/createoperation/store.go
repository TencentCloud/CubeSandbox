// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0

// Package createoperation coordinates keyed sandbox creates across Masters.
package createoperation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"github.com/tencentcloud/CubeSandbox/pkgs/sandboxrestart"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	Mismatch     = 130650
	InProgress   = 130651
	Unknown      = 130652
	Unavailable  = 130653
	RouteMissing = 130654
	Unsupported  = 130655

	pending      = "pending"
	dispatched   = "dispatched"
	succeeded    = "succeeded"
	replayTime   = 24 * time.Hour
	pendingLease = time.Minute
)

type Record struct {
	KeyHash     string `gorm:"primaryKey;size:64"`
	Fingerprint string `gorm:"size:64;not null"`
	Owner       string `gorm:"size:36;not null"`
	State       string `gorm:"size:12;not null;index:idx_create_operation_expiry,priority:1"`
	ExpiresAt   int64  `gorm:"index:idx_create_operation_expiry,priority:2"`
	RequestID   string
	SandboxID   string
	NodeID      string
	NodeIP      string
	Result      string
}

func (Record) TableName() string { return "sandbox_create_operation" }

type Attempt struct {
	db     *gorm.DB
	row    Record
	budget time.Duration
	scope  string
}

type Replay struct {
	*types.CreateCubeSandboxRes
	PrivateRoute bool `json:"private_route,omitempty"`
}

type attemptKey struct{}

func (a *Attempt) Context(ctx context.Context) context.Context {
	return context.WithValue(ctx, attemptKey{}, a)
}

func FromContext(ctx context.Context) *Attempt {
	a, _ := ctx.Value(attemptKey{}).(*Attempt)
	return a
}

func (a *Attempt) SandboxID() string { return a.row.SandboxID }

func (a *Attempt) AllowsPrivateRoute() bool { return a.scope != "anonymous" }

// Claim returns either a new pre-dispatch owner, an existing successful response,
// or a business code for the caller to map. The DB clock defines both windows.
func Claim(ctx context.Context, db *gorm.DB, scope, key, path string, req *types.CreateCubeSandboxReq, budget time.Duration) (
	*Attempt, *Replay, int, error,
) {
	normalized := *req
	normalized.Request = nil
	// Only explicit overrides are aliases. An omitted policy inherits the template.
	normalized.RestartPolicy = strings.TrimSpace(normalized.RestartPolicy)
	if normalized.RestartPolicy != "" {
		normalized.RestartPolicy = sandboxrestart.Display(normalized.RestartPolicy)
	}
	body, err := json.Marshal(normalized)
	if err != nil {
		return nil, nil, Unavailable, err
	}
	now, err := databaseTime(ctx, db)
	if err != nil {
		return nil, nil, Unavailable, err
	}
	id := uuid.New()
	row := Record{
		KeyHash: digest(scope + "\x00" + key), Fingerprint: digest(path + "\x00" + string(body)),
		Owner: uuid.NewString(), State: pending, ExpiresAt: now + seconds(pendingLease),
		RequestID: req.RequestID, SandboxID: hex.EncodeToString(id[:]),
	}
	result := db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
	if result.Error != nil {
		return nil, nil, Unavailable, result.Error
	}
	// MySQL can report one affected row for an unchanged duplicate when
	// clientFoundRows is enabled. Verify ownership in the shared record.
	var existing Record
	if err := db.WithContext(ctx).Take(&existing, "key_hash = ?", row.KeyHash).Error; err != nil {
		return nil, nil, Unavailable, err
	}
	if existing.Owner == row.Owner {
		return &Attempt{db: db, row: row, budget: budget, scope: scope}, nil, 0, nil
	}
	if (existing.State == pending || existing.State == succeeded) && existing.ExpiresAt <= now {
		change := db.WithContext(ctx).Model(&Record{}).
			Where("key_hash = ? AND owner = ? AND state = ? AND expires_at = ?", row.KeyHash, existing.Owner, existing.State, existing.ExpiresAt).
			Select("*").Omit("key_hash").Updates(&row)
		if change.Error != nil {
			return nil, nil, Unavailable, change.Error
		}
		if change.RowsAffected == 1 {
			return &Attempt{db: db, row: row, budget: budget, scope: scope}, nil, 0, nil
		}
		// A concurrent dispatch/claim changed the row. Read its current state.
		if err := db.WithContext(ctx).Take(&existing, "key_hash = ?", row.KeyHash).Error; err != nil {
			return nil, nil, Unavailable, err
		}
	}
	if existing.Fingerprint != row.Fingerprint {
		return nil, nil, Mismatch, nil
	}
	switch existing.State {
	case succeeded:
		var response Replay
		if err := json.Unmarshal([]byte(existing.Result), &response); err != nil {
			return nil, nil, Unavailable, err
		}
		if response.CreateCubeSandboxRes == nil || response.Ret == nil || response.SandboxID != existing.SandboxID {
			return nil, nil, Unavailable, errors.New("invalid stored sandbox create result")
		}
		return nil, &response, 0, nil
	case pending:
		return nil, nil, InProgress, nil
	default:
		if existing.ExpiresAt > now {
			return nil, nil, InProgress, nil
		}
		return nil, nil, Unknown, nil
	}
}

// KeepPending renews the pre-dispatch lease while the owning Master is alive.
// An expired or replaced owner cannot be renewed. Dispatched rows never need
// a lease to keep the key reserved.
func (a *Attempt) KeepPending(ctx context.Context) {
	ticker := time.NewTicker(pendingLease / 3)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			queryCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			owned, err := a.renewPending(queryCtx)
			cancel()
			if err == nil && !owned {
				return
			}
		}
	}
}

func (a *Attempt) renewPending(ctx context.Context) (bool, error) {
	clock, err := databaseClock(a.db)
	if err != nil {
		return false, err
	}
	result := a.owned(ctx, pending).Where("expires_at > "+clock).
		Update("expires_at", gorm.Expr(clock+" + ?", seconds(pendingLease)))
	return result.RowsAffected == 1, result.Error
}

// Dispatch is the one-shot permission to send Create. Once granted it can
// neither expire into a new owner nor be granted a second time.
func (a *Attempt) Dispatch(ctx context.Context, nodeID, nodeIP string) error {
	clock, err := databaseClock(a.db)
	if err != nil {
		return err
	}
	result := a.owned(ctx, pending).Where("expires_at > " + clock).Updates(map[string]any{
		"state": dispatched, "node_id": nodeID, "node_ip": nodeIP,
		"expires_at": gorm.Expr(clock+" + ?", seconds(a.budget)),
	})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return errors.New("create dispatch permission lost")
	}
	return nil
}

// Finish releases an undispatched key, keeps an ambiguous create fenced, or
// publishes a confirmed success. Credentials stay in the shared route store.
func (a *Attempt) Finish(ctx context.Context, response *types.CreateCubeSandboxRes) (int, error) {
	if response == nil || response.Ret == nil || response.Ret.RetCode != int(errorcode.ErrorCode_Success) ||
		response.SandboxID != a.SandboxID() {
		released := a.owned(ctx, pending).Delete(&Record{})
		if released.Error != nil {
			return Unavailable, released.Error
		}
		if released.RowsAffected == 1 {
			return 0, nil
		}
		updated := a.owned(ctx, dispatched).Update("expires_at", 0)
		if updated.Error != nil || updated.RowsAffected != 0 {
			return Unknown, updated.Error
		}
		// The pre-dispatch owner expired and lost its row. A fresh lookup
		// can observe the new owner's result without executing again.
		return Unavailable, nil
	}
	saved := *response
	saved.TrafficAccessToken = ""
	body, err := json.Marshal(Replay{CreateCubeSandboxRes: &saved, PrivateRoute: response.TrafficAccessToken != ""})
	if err != nil {
		return Unknown, err
	}
	clock, err := databaseClock(a.db)
	if err != nil {
		return Unknown, err
	}
	result := a.owned(ctx, dispatched).Updates(map[string]any{
		"state": succeeded, "expires_at": gorm.Expr(clock+" + ?", seconds(replayTime)), "result": string(body),
	})
	if result.Error != nil {
		// A lost SQL reply may hide a committed success. Only the still
		// dispatched state can be marked unknown.
		return Unknown, errors.Join(result.Error, a.owned(ctx, dispatched).Update("expires_at", 0).Error)
	}
	if result.RowsAffected != 1 {
		return Unknown, errors.New("create result owner lost")
	}
	return 0, nil
}

func (a *Attempt) owned(ctx context.Context, state string) *gorm.DB {
	return a.db.WithContext(ctx).Model(&Record{}).
		Where("key_hash = ? AND owner = ? AND state = ?", a.row.KeyHash, a.row.Owner, state)
}

// Prune removes a bounded batch of expired records that cannot hide an
// ambiguous dispatch. Recheck the predicate after the candidate read in case
// another Master claimed or dispatched a candidate in the meantime.
func Prune(ctx context.Context, db *gorm.DB) error {
	now, err := databaseTime(ctx, db)
	if err != nil {
		return err
	}
	const eligible = "state IN ? AND expires_at <= ?"
	states := []string{pending, succeeded}
	var keys []string
	if err := db.WithContext(ctx).Model(&Record{}).Where(eligible, states, now).
		Order("expires_at").Limit(1000).Pluck("key_hash", &keys).Error; err != nil || len(keys) == 0 {
		return err
	}
	return db.WithContext(ctx).Where("key_hash IN ?", keys).Where(eligible, states, now).Delete(&Record{}).Error
}

func databaseClock(db *gorm.DB) (string, error) {
	if db == nil {
		return "", errors.New("create operation store is unavailable")
	}
	switch db.Dialector.Name() {
	case "mysql":
		return "UNIX_TIMESTAMP()", nil
	case "postgres":
		return "FLOOR(EXTRACT(EPOCH FROM clock_timestamp()))::bigint", nil
	case "sqlite":
		return "CAST(strftime('%s','now') AS INTEGER)", nil
	default:
		return "", fmt.Errorf("unsupported create operation database %s", db.Dialector.Name())
	}
}

func databaseTime(ctx context.Context, db *gorm.DB) (int64, error) {
	clock, err := databaseClock(db)
	if err != nil {
		return 0, err
	}
	var now int64
	err = db.WithContext(ctx).Raw("SELECT " + clock).Row().Scan(&now)
	return now, err
}

func digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func seconds(d time.Duration) int64 {
	return int64((d + time.Second - 1) / time.Second)
}
