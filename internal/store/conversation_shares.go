package store

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode"
)

const ConversationShareSessionDuration = 30 * time.Minute

const ConversationSnapshotVersion = 1
const MaxConversationShareConversationIDBytes = 255

type ConversationShare struct {
	ID              string
	OwnerUserID     string
	ConversationID  string
	SnapshotVersion int
	SnapshotJSON    []byte
	CreatedAt       time.Time
	ExpiresAt       *time.Time
	LastAccessedAt  *time.Time
	SingleUse       bool
}

type ConversationShareResource struct {
	ShareID  string
	ID       string
	Name     string
	MIMEType string
	Size     int64
	SHA256   string
}

var conversationShareResourceID = regexp.MustCompile(`^[a-f0-9]{24}$`)
var conversationShareResourceMIME = regexp.MustCompile(`^[A-Za-z0-9!#$&^_.+-]+/[A-Za-z0-9!#$&^_.+-]+$`)
var conversationShareResourceHash = regexp.MustCompile(`^[a-f0-9]{64}$`)
var conversationShareID = regexp.MustCompile(`^share_[A-Za-z0-9_-]{1,74}$`)

func (db *DB) CreateConversationShare(
	ctx context.Context,
	ownerUserID string,
	conversationID string,
	snapshotVersion int,
	snapshotJSON []byte,
	createdAt time.Time,
	expiresAt *time.Time,
	singleUse bool,
) (ConversationShare, error) {
	id, err := NewConversationShareID()
	if err != nil {
		return ConversationShare{}, err
	}
	return db.CreateConversationShareWithResources(ctx, id, ownerUserID, conversationID,
		snapshotVersion, snapshotJSON, nil, createdAt, expiresAt, singleUse)
}

func (db *DB) CreateConversationShareWithResources(
	ctx context.Context, id, ownerUserID, conversationID string, snapshotVersion int,
	snapshotJSON []byte, resources []ConversationShareResource,
	createdAt time.Time, expiresAt *time.Time, singleUse bool,
) (ConversationShare, error) {
	ownerUserID = strings.TrimSpace(ownerUserID)
	conversationID = strings.TrimSpace(conversationID)
	createdAt = databaseTime(createdAt)
	if expiresAt != nil {
		normalized := databaseTime(*expiresAt)
		expiresAt = &normalized
	}
	if err := ValidateTextLength("ownerUserId", ownerUserID, 255); err != nil {
		return ConversationShare{}, err
	}
	if ownerUserID == "" {
		return ConversationShare{}, errors.New("owner user id is required")
	}
	if !ValidConversationShareConversationID(conversationID) {
		return ConversationShare{}, errors.New("invalid conversation id")
	}
	if snapshotVersion != ConversationSnapshotVersion {
		return ConversationShare{}, errors.New("unsupported conversation snapshot version")
	}
	if len(snapshotJSON) == 0 {
		return ConversationShare{}, errors.New("conversation snapshot is required")
	}
	seen := make(map[string]bool)
	for _, resource := range resources {
		if !conversationShareResourceID.MatchString(resource.ID) || seen[resource.ID] || resource.Name == "" ||
			len(resource.Name) > 255 || strings.ContainsAny(resource.Name, "/\\") || strings.ContainsFunc(resource.Name, unicode.IsControl) ||
			!conversationShareResourceMIME.MatchString(resource.MIMEType) || resource.MIMEType != strings.ToLower(resource.MIMEType) || len(resource.MIMEType) > 100 ||
			resource.Size < 0 || resource.Size > (1<<53)-1 || !conversationShareResourceHash.MatchString(resource.SHA256) {
			return ConversationShare{}, errors.New("invalid share resource")
		}
		seen[resource.ID] = true
	}
	if expiresAt != nil && !expiresAt.After(createdAt) {
		return ConversationShare{}, errors.New("expiration must be after creation")
	}
	if singleUse && expiresAt != nil {
		return ConversationShare{}, errors.New("single-use share cannot have an expiration")
	}
	id = strings.TrimSpace(id)
	if !conversationShareID.MatchString(id) {
		return ConversationShare{}, errors.New("invalid conversation share id")
	}
	share := ConversationShare{
		ID:              id,
		OwnerUserID:     ownerUserID,
		ConversationID:  conversationID,
		SnapshotVersion: snapshotVersion,
		SnapshotJSON:    snapshotJSON,
		CreatedAt:       createdAt,
		ExpiresAt:       expiresAt,
		SingleUse:       singleUse,
	}
	tx, err := db.beginWriteTx(ctx)
	if err != nil {
		return ConversationShare{}, err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `
		INSERT INTO conversation_shares (
			id, owner_user_id, conversation_id, snapshot_version, snapshot_json,
			created_at, expires_at, single_use
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, share.ID, share.OwnerUserID, share.ConversationID, share.SnapshotVersion, share.SnapshotJSON, share.CreatedAt, share.ExpiresAt, share.SingleUse)
	if err != nil {
		return ConversationShare{}, err
	}
	for _, resource := range resources {
		_, err = tx.ExecContext(ctx, `INSERT INTO conversation_share_resources
			(share_id, resource_id, name, mime_type, size_bytes, sha256)
			VALUES (?, ?, ?, ?, ?, ?)`,
			share.ID, resource.ID, resource.Name, resource.MIMEType,
			resource.Size, resource.SHA256)
		if err != nil {
			return ConversationShare{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return ConversationShare{}, err
	}
	return share, nil
}

func (db *DB) ListConversationShares(
	ctx context.Context,
	ownerUserID string,
	now time.Time,
) ([]ConversationShare, error) {
	ownerUserID = strings.TrimSpace(ownerUserID)
	if ownerUserID == "" {
		return nil, errors.New("owner user id is required")
	}
	rows, err := db.sql.QueryContext(ctx, `
		SELECT shares.id, shares.owner_user_id, shares.conversation_id,
		       shares.snapshot_version, shares.created_at, shares.expires_at,
		       access.last_accessed_at, shares.single_use
		FROM conversation_shares AS shares
		LEFT JOIN conversation_share_access AS access ON access.share_id = shares.id
		WHERE shares.owner_user_id = ?
		  AND shares.revoked_at IS NULL
		  AND (shares.expires_at IS NULL OR shares.expires_at > ?)
		ORDER BY shares.created_at DESC, shares.id DESC
	`, ownerUserID, databaseTime(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	shares := make([]ConversationShare, 0)
	for rows.Next() {
		var share ConversationShare
		if err := rows.Scan(
			&share.ID,
			&share.OwnerUserID,
			&share.ConversationID,
			&share.SnapshotVersion,
			&share.CreatedAt,
			&share.ExpiresAt,
			&share.LastAccessedAt,
			&share.SingleUse,
		); err != nil {
			return nil, err
		}
		shares = append(shares, share)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return shares, nil
}

// AccessPublicConversationShare atomically claims a single-use share.
// A matching session hash can continue reading the page during its 30-minute window.
func (db *DB) AccessPublicConversationShare(ctx context.Context, id string, now time.Time, presentedHash, newHash []byte) (ConversationShare, bool, error) {
	tx, err := db.beginWriteTx(ctx)
	if err != nil {
		return ConversationShare{}, false, err
	}
	defer tx.Rollback()
	var share ConversationShare
	err = tx.QueryRowContext(ctx, `SELECT id, snapshot_version, snapshot_json, single_use
		FROM conversation_shares WHERE id = ? AND snapshot_version = 1
		AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at > ?)`+db.forUpdateClause(),
		id, databaseTime(now)).Scan(&share.ID, &share.SnapshotVersion, &share.SnapshotJSON, &share.SingleUse)
	if errors.Is(err, sql.ErrNoRows) {
		return ConversationShare{}, false, ErrNotFound
	}
	if err != nil {
		return ConversationShare{}, false, err
	}
	if !share.SingleUse {
		if err := tx.Commit(); err != nil {
			return ConversationShare{}, false, err
		}
		return share, false, nil
	}
	var storedHash []byte
	var expiresAt time.Time
	err = tx.QueryRowContext(ctx, `SELECT token_hash, expires_at FROM conversation_share_claims WHERE share_id = ?`+db.forUpdateClause(), id).
		Scan(&storedHash, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		if len(newHash) != 32 {
			return ConversationShare{}, false, ErrNotFound
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO conversation_share_claims
			(share_id, token_hash, expires_at) VALUES (?, ?, ?)`,
			id, newHash, databaseTime(now.Add(ConversationShareSessionDuration)))
		if err != nil {
			return ConversationShare{}, false, err
		}
		if err := tx.Commit(); err != nil {
			return ConversationShare{}, false, err
		}
		return share, true, nil
	}
	if err != nil {
		return ConversationShare{}, false, err
	}
	if len(presentedHash) != 32 || !expiresAt.After(now) ||
		subtle.ConstantTimeCompare(storedHash, presentedHash) != 1 {
		return ConversationShare{}, false, ErrNotFound
	}
	if err := tx.Commit(); err != nil {
		return ConversationShare{}, false, err
	}
	return share, false, nil
}

func (db *DB) ReadPublicConversationShareSnapshot(ctx context.Context, id string, now time.Time) ([]byte, error) {
	var snapshot []byte
	err := db.sql.QueryRowContext(ctx, `SELECT snapshot_json FROM conversation_shares
		WHERE id = ? AND snapshot_version = 1 AND revoked_at IS NULL AND single_use = 0
		AND (expires_at IS NULL OR expires_at > ?)`, id, databaseTime(now)).Scan(&snapshot)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return snapshot, err
}

func (db *DB) PeekPublicConversationShare(ctx context.Context, id string, now time.Time) (ConversationShare, error) {
	var share ConversationShare
	err := db.sql.QueryRowContext(ctx, `SELECT id, snapshot_version, single_use
		FROM conversation_shares WHERE id = ? AND revoked_at IS NULL
		AND snapshot_version = 1 AND (expires_at IS NULL OR expires_at > ?)`,
		id, databaseTime(now)).Scan(&share.ID, &share.SnapshotVersion, &share.SingleUse)
	if errors.Is(err, sql.ErrNoRows) {
		return ConversationShare{}, ErrNotFound
	}
	return share, err
}

// CheckPublicConversationShareAccess reads metadata only. Unlike the page entry,
// it never creates a claim or extends its lifetime.
func (db *DB) CheckPublicConversationShareAccess(ctx context.Context, id string, now time.Time, presentedHash []byte) error {
	var singleUse bool
	var storedHash []byte
	var sessionExpiry *time.Time
	err := db.sql.QueryRowContext(ctx, `SELECT s.single_use, c.token_hash, c.expires_at
		FROM conversation_shares AS s LEFT JOIN conversation_share_claims AS c ON c.share_id = s.id
		WHERE s.id = ? AND s.snapshot_version = 1 AND s.revoked_at IS NULL
		AND (s.expires_at IS NULL OR s.expires_at > ?)`, id, databaseTime(now)).Scan(&singleUse, &storedHash, &sessionExpiry)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if !conversationShareSessionAllowed(singleUse, now, presentedHash, storedHash, sessionExpiry) {
		return ErrNotFound
	}
	return nil
}

func conversationShareSessionAllowed(singleUse bool, now time.Time, presentedHash, storedHash []byte, expiry *time.Time) bool {
	return !singleUse || (len(presentedHash) == 32 && expiry != nil && expiry.After(now) && subtle.ConstantTimeCompare(storedHash, presentedHash) == 1)
}

func (db *DB) ReadPublicConversationShareResource(ctx context.Context, shareID, resourceID string,
	now time.Time, presentedHash []byte) (ConversationShareResource, error) {
	var resource ConversationShareResource
	var singleUse bool
	var storedHash []byte
	var sessionExpiry *time.Time
	err := db.sql.QueryRowContext(ctx, `SELECT resource.share_id, resource.resource_id, resource.name, resource.mime_type,
		resource.size_bytes, resource.sha256, s.single_use, c.token_hash, c.expires_at
		FROM conversation_share_resources AS resource
		JOIN conversation_shares AS s ON s.id = resource.share_id
		LEFT JOIN conversation_share_claims AS c ON c.share_id = s.id
		WHERE resource.share_id = ? AND resource.resource_id = ? AND s.snapshot_version = 1
		AND s.revoked_at IS NULL AND (s.expires_at IS NULL OR s.expires_at > ?)`,
		shareID, resourceID, databaseTime(now)).
		Scan(&resource.ShareID, &resource.ID, &resource.Name, &resource.MIMEType,
			&resource.Size, &resource.SHA256, &singleUse, &storedHash, &sessionExpiry)
	if errors.Is(err, sql.ErrNoRows) {
		return ConversationShareResource{}, ErrNotFound
	}
	if err != nil {
		return ConversationShareResource{}, err
	}
	if !conversationShareSessionAllowed(singleUse, now, presentedHash, storedHash, sessionExpiry) {
		return ConversationShareResource{}, ErrNotFound
	}
	return resource, nil
}

func (db *DB) RevokeConversationShare(ctx context.Context, id, ownerUserID string, revokedAt time.Time) error {
	result, err := db.sql.ExecContext(ctx, `
		UPDATE conversation_shares
		SET revoked_at = ?
		WHERE id = ? AND owner_user_id = ? AND revoked_at IS NULL
	`, databaseTime(revokedAt), strings.TrimSpace(id), strings.TrimSpace(ownerUserID))
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

func (db *DB) RecordConversationShareAccess(ctx context.Context, id string, accessedAt time.Time) error {
	if db.database == databaseSQLite {
		_, err := db.sql.ExecContext(ctx, `
			INSERT INTO conversation_share_access (share_id, last_accessed_at)
			VALUES (?, ?)
			ON CONFLICT(share_id) DO UPDATE SET last_accessed_at = MAX(last_accessed_at, excluded.last_accessed_at)
		`, strings.TrimSpace(id), databaseTime(accessedAt))
		return err
	}
	_, err := db.sql.ExecContext(ctx, `
		INSERT INTO conversation_share_access (share_id, last_accessed_at)
		VALUES (?, ?)
		ON DUPLICATE KEY UPDATE last_accessed_at = GREATEST(last_accessed_at, ?)
	`, strings.TrimSpace(id), databaseTime(accessedAt), databaseTime(accessedAt))
	return err
}

func (db *DB) ConversationShareResourceCleanupIDs(ctx context.Context, now time.Time) ([]string, error) {
	rows, err := db.sql.QueryContext(ctx, `SELECT DISTINCT s.id
		FROM conversation_shares AS s
		JOIN conversation_share_resources AS resource ON resource.share_id = s.id
		LEFT JOIN conversation_share_claims AS claim ON claim.share_id = s.id
		WHERE s.revoked_at IS NOT NULL OR (s.expires_at IS NOT NULL AND s.expires_at <= ?)
		   OR (s.single_use = 1 AND claim.expires_at IS NOT NULL AND claim.expires_at <= ?)`,
		databaseTime(now), databaseTime(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (db *DB) DeleteConversationShareResourceMetadata(ctx context.Context, shareID string) error {
	_, err := db.sql.ExecContext(ctx, `DELETE FROM conversation_share_resources WHERE share_id = ?`, strings.TrimSpace(shareID))
	return err
}

func (db *DB) ConversationShareResourceIDs(ctx context.Context) (map[string]struct{}, error) {
	rows, err := db.sql.QueryContext(ctx, `SELECT DISTINCT share_id FROM conversation_share_resources`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := make(map[string]struct{})
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids[id] = struct{}{}
	}
	return ids, rows.Err()
}

func ValidConversationShareConversationID(value string) bool {
	value = strings.TrimSpace(value)
	return value != "" &&
		len(value) <= MaxConversationShareConversationIDBytes &&
		!strings.ContainsFunc(value, unicode.IsControl)
}

func NewConversationShareID() (string, error) {
	var raw [18]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return "share_" + base64.RawURLEncoding.EncodeToString(raw[:]), nil
}
