// Package apikey 提供用户自助签发的 MCP API Key：生成、校验、列出与撤销。
// Key 只以 SHA-256 哈希入库（SQLite，纯 Go 驱动，无 CGO），明文仅在生成时返回一次。
package apikey

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const (
	// KeyPrefix 为签发的 Key 前缀，便于在日志与界面中识别。
	KeyPrefix = "sk-"
	// DefaultMaxPerUser 为单个用户可持有的有效 Key 数量上限。
	DefaultMaxPerUser = 10
	// defaultDBPath 为默认的 SQLite 文件位置：docker-compose 把 ./config 挂载到 /Serve/config，
	// 本地以仓库根目录为 cwd 运行时也会创建该目录。
	defaultDBPath = "config/api-keys.db"
	// verifyCacheTTL 为校验结果的进程内缓存时长，避免每个 MCP 请求都查一次 SQLite。
	verifyCacheTTL = 30 * time.Second
	// lastUsedInterval 为更新 last_used_at 的最小间隔，避免每个请求都写库。
	lastUsedInterval = 5 * time.Minute
)

// Config 是 API Key 存储的配置。
type Config struct {
	// Path 为 SQLite 文件路径，为空时使用 config/api-keys.db。
	Path string
	// MaxPerUser 为单个用户的有效 Key 上限，默认 10。
	MaxPerUser int
}

// Record 是一条 API Key 记录。明文 Key 不落库，只保存哈希与前缀。
type Record struct {
	ID         string     `gorm:"primaryKey;size:36"`
	Hash       string     `gorm:"uniqueIndex;size:64;not null"`
	Prefix     string     `gorm:"size:16;not null"`
	Username   string     `gorm:"index;size:128;not null"`
	Name       string     `gorm:"size:64"`
	CreatedAt  time.Time  `gorm:"not null"`
	LastUsedAt *time.Time `gorm:"index"`
	RevokedAt  *time.Time `gorm:"index"`
}

// TableName 固定表名，便于运维直接查看。
func (Record) TableName() string { return "api_keys" }

// Store 是 SQLite 上的 API Key 存储。
type Store struct {
	db         *gorm.DB
	maxPerUser int

	mu    sync.Mutex
	cache map[string]cacheEntry
}

type cacheEntry struct {
	username  string
	expiresAt time.Time
}

// Open 打开（必要时创建）SQLite 文件并建表。
func Open(cfg Config) (*Store, error) {
	path := strings.TrimSpace(cfg.Path)
	if path == "" {
		path = defaultDBPath
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, fmt.Errorf("create key db dir: %w", err)
		}
	}
	dsn := path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		return nil, fmt.Errorf("open key db: %w", err)
	}
	if err := db.AutoMigrate(&Record{}); err != nil {
		return nil, fmt.Errorf("migrate key db: %w", err)
	}
	max := cfg.MaxPerUser
	if max <= 0 {
		max = DefaultMaxPerUser
	}
	return &Store{db: db, maxPerUser: max, cache: make(map[string]cacheEntry)}, nil
}

// Close 关闭底层连接。
func (s *Store) Close() error {
	sqlDB, err := s.db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

// MaxPerUser 返回单个用户的有效 Key 上限。
func (s *Store) MaxPerUser() int { return s.maxPerUser }

// Create 为用户生成一个新 Key 并返回明文（仅此一次）与记录。
// 超过该用户的有效 Key 上限时返回 ErrTooManyKeys。
func (s *Store) Create(ctx context.Context, username, name string) (string, Record, error) {
	username = strings.TrimSpace(username)
	if username == "" {
		return "", Record{}, errors.New("api key: empty username")
	}
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", Record{}, fmt.Errorf("generate api key: %w", err)
	}
	key := KeyPrefix + base64.RawURLEncoding.EncodeToString(raw)

	rec := Record{
		ID:       uuid.NewString(),
		Hash:     hashKey(key),
		Prefix:   keyPrefixOf(key),
		Username: username,
		Name:     truncate(strings.TrimSpace(name), 64),
	}

	// 计数与插入放在同一事务里，避免并发请求绕过上限。
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var count int64
		if err := tx.Model(&Record{}).
			Where("username = ? AND revoked_at IS NULL", username).
			Count(&count).Error; err != nil {
			return err
		}
		if count >= int64(s.maxPerUser) {
			return ErrTooManyKeys
		}
		return tx.Create(&rec).Error
	})
	if err != nil {
		return "", Record{}, err
	}
	return key, rec, nil
}

// ErrTooManyKeys 表示该用户的有效 Key 已达上限。
var ErrTooManyKeys = errors.New("api key: too many active keys")

// Verify 校验明文 Key 是否有效，返回其所属用户名。
// 结果在进程内缓存 verifyCacheTTL，撤销时立即失效。
func (s *Store) Verify(ctx context.Context, key string) (string, bool) {
	if !strings.HasPrefix(key, KeyPrefix) {
		return "", false
	}
	hash := hashKey(key)
	if user, ok := s.cached(hash); ok {
		return user, true
	}

	var rec Record
	err := s.db.WithContext(ctx).
		Where("hash = ? AND revoked_at IS NULL", hash).
		First(&rec).Error
	if err != nil {
		return "", false
	}
	s.remember(hash, rec.Username)
	s.touch(ctx, &rec)
	return rec.Username, true
}

// List 返回用户的有效 Key（不含哈希与明文），按创建时间倒序。
func (s *Store) List(ctx context.Context, username string) ([]Record, error) {
	var recs []Record
	err := s.db.WithContext(ctx).
		Where("username = ? AND revoked_at IS NULL", username).
		Order("created_at DESC").
		Find(&recs).Error
	return recs, err
}

// Revoke 撤销属于该用户的 Key；不属于该用户或已撤销时返回 false。
func (s *Store) Revoke(ctx context.Context, username, id string) (bool, error) {
	now := time.Now()
	res := s.db.WithContext(ctx).Model(&Record{}).
		Where("id = ? AND username = ? AND revoked_at IS NULL", id, username).
		Update("revoked_at", now)
	if res.Error != nil {
		return false, res.Error
	}
	if res.RowsAffected == 0 {
		return false, nil
	}
	s.mu.Lock()
	s.cache = make(map[string]cacheEntry)
	s.mu.Unlock()
	return true, nil
}

func (s *Store) touch(ctx context.Context, rec *Record) {
	if rec.LastUsedAt != nil && time.Since(*rec.LastUsedAt) < lastUsedInterval {
		return
	}
	now := time.Now()
	_ = s.db.WithContext(ctx).Model(&Record{}).
		Where("id = ? AND (last_used_at IS NULL OR last_used_at < ?)", rec.ID, now.Add(-lastUsedInterval)).
		Update("last_used_at", now).Error
}

func (s *Store) cached(hash string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.cache[hash]
	if !ok || time.Now().After(e.expiresAt) {
		delete(s.cache, hash)
		return "", false
	}
	return e.username, true
}

func (s *Store) remember(hash, username string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cache[hash] = cacheEntry{username: username, expiresAt: time.Now().Add(verifyCacheTTL)}
}

func hashKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// keyPrefixOf 返回可展示的前缀，例如 sk-AbCdEfGh。
func keyPrefixOf(key string) string {
	const n = 11
	if len(key) <= n {
		return key
	}
	return key[:n]
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
