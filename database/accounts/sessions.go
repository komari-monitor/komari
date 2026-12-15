package accounts

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/komari-monitor/komari/database/dbcore"
	"github.com/komari-monitor/komari/database/models"
	messageevent "github.com/komari-monitor/komari/database/models/messageEvent"
	"github.com/komari-monitor/komari/internal/config"
	"github.com/komari-monitor/komari/utils"
	"github.com/komari-monitor/komari/utils/geoip"
	"github.com/komari-monitor/komari/utils/messageSender"
	"gorm.io/gorm"
)

const (
	sessionHashPrefix     = "sha256:"
	sessionPublicIDPrefix = "sess_"
)

// SessionInfo is the safe, non-secret representation of an active session
// returned by administrative session-listing APIs.
type SessionInfo struct {
	ID              string    `json:"id"`
	Session         string    `json:"session"`
	UUID            string    `json:"uuid"`
	UserAgent       string    `json:"user_agent"`
	Ip              string    `json:"ip"`
	LoginMethod     string    `json:"login_method"`
	LatestOnline    time.Time `json:"latest_online"`
	LatestUserAgent string    `json:"latest_user_agent"`
	LatestIp        string    `json:"latest_ip"`
	Expires         time.Time `json:"expires"`
	CreatedAt       time.Time `json:"created_at"`
}

// HashSessionToken computes the stored SHA-256 representation of a raw session cookie.
func HashSessionToken(raw string) string {
	if raw == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(raw))
	return sessionHashPrefix + hex.EncodeToString(sum[:])
}

// IsHashedSessionToken reports whether stored already uses the hashed format.
func IsHashedSessionToken(stored string) bool {
	return strings.HasPrefix(stored, sessionHashPrefix) && len(stored) == len(sessionHashPrefix)+64
}

func normalizeStoredSessionHash(stored string) string {
	if stored == "" || IsHashedSessionToken(stored) {
		return stored
	}
	return HashSessionToken(stored)
}

// SessionPublicIDFromHash derives a non-secret opaque identifier from a stored session hash.
func SessionPublicIDFromHash(storedHash string) string {
	normalized := normalizeStoredSessionHash(storedHash)
	if normalized == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("komari-session-id:" + normalized))
	return sessionPublicIDPrefix + hex.EncodeToString(sum[:12])
}

// SessionPublicID derives the public opaque session identifier for a raw session cookie.
func SessionPublicID(raw string) string {
	if raw == "" {
		return ""
	}
	return SessionPublicIDFromHash(HashSessionToken(raw))
}

func sessionToInfo(s models.Session) SessionInfo {
	publicID := SessionPublicIDFromHash(s.Session)
	return SessionInfo{
		ID:              publicID,
		Session:         publicID,
		UUID:            s.UUID,
		UserAgent:       s.UserAgent,
		Ip:              s.Ip,
		LoginMethod:     s.LoginMethod,
		LatestOnline:    s.LatestOnline,
		LatestUserAgent: s.LatestUserAgent,
		LatestIp:        s.LatestIp,
		Expires:         s.Expires,
		CreatedAt:       s.CreatedAt,
	}
}

// GetAllSessions 获取所有会话（内部数据库记录，包含哈希后的 session 键）
func GetAllSessions() ([]models.Session, error) {
	db := dbcore.GetDBInstance()
	var sessions []models.Session
	return sessions, db.Find(&sessions).Error
}

// GetAllSessionInfos 获取所有会话的安全脱敏视图（不含明文会话令牌与数据库哈希）
func GetAllSessionInfos() ([]SessionInfo, error) {
	sessions, err := GetAllSessions()
	if err != nil {
		return nil, err
	}
	infos := make([]SessionInfo, 0, len(sessions))
	for _, s := range sessions {
		infos = append(infos, sessionToInfo(s))
	}
	return infos, nil
}

// CreateSession 创建新会话，数据库仅保存哈希，返回供 Cookie 使用的明文令牌
func CreateSession(uuid string, expires int, userAgent, ip, login_method string) (string, error) {
	db := dbcore.GetDBInstance()
	session := utils.GenerateRandomString(32)
	sessionHash := HashSessionToken(session)

	sessionRecord := models.Session{
		UUID:         uuid,
		Session:      sessionHash,
		Expires:      time.Now().UTC().Add(time.Duration(expires) * time.Second),
		UserAgent:    userAgent,
		Ip:           ip,
		LoginMethod:  login_method,
		LatestOnline: time.Now().UTC(),
	}
	go func() {
		LoginNotification, _ := config.GetAs[bool](config.LoginNotificationKey, false)
		if LoginNotification {
			ipAddr := net.ParseIP(ip)
			ipinfo, _ := geoip.GetGeoInfo(ipAddr)
			loc := "unknown"
			if ipinfo != nil && ipinfo.Name != "" {
				loc = ipinfo.Name
			}
			_ = messageSender.SendNotification(models.EventMessage{
				Event:   messageevent.Login,
				Time:    time.Now().UTC(),
				Message: fmt.Sprintf("%s: %s (%s)\n%s", login_method, ip, loc, userAgent),
				Emoji:   "🔑",
			})
		}
	}()

	return session, db.Create(&sessionRecord).Error
}

// GetSession 根据原始会话令牌获取 UUID
func GetSession(session string) (string, error) {
	if session == "" {
		return "", gorm.ErrRecordNotFound
	}
	db := dbcore.GetDBInstance()
	var sessionRecord models.Session
	if err := db.Where("session = ?", HashSessionToken(session)).First(&sessionRecord).Error; err != nil {
		return "", err
	}

	if time.Now().UTC().After(sessionRecord.Expires) {
		// 会话已过期，删除它
		_ = DeleteSession(session)
		return "", errors.New("session expired")
	}

	return sessionRecord.UUID, nil
}

func GetUserBySession(session string) (models.User, error) {
	if session == "" {
		return models.User{}, gorm.ErrRecordNotFound
	}
	var sessionRecord models.Session
	if err := dbcore.GetDBInstance().Where("session = ?", HashSessionToken(session)).First(&sessionRecord).Error; err != nil {
		return models.User{}, err
	}
	if time.Now().UTC().After(sessionRecord.Expires) {
		_ = DeleteSession(session)
		return models.User{}, errors.New("session expired")
	}
	return GetUserByUUID(sessionRecord.UUID)
}

// DeleteSession 根据原始会话令牌删除指定会话
func DeleteSession(session string) error {
	if session == "" {
		return nil
	}
	hash := HashSessionToken(session)
	RevokeStepUpBySession(hash)
	db := dbcore.GetDBInstance()
	return db.Where("session = ?", hash).Delete(&models.Session{}).Error
}

// DeleteSessionByIdentifier deletes a session identified by its public opaque
// session ID (returned by admin:getSessions) or, for compatibility, a raw
// session token. Returns the deleted record metadata if found.
func DeleteSessionByIdentifier(identifier string) (*models.Session, bool, error) {
	identifier = strings.TrimSpace(identifier)
	if identifier == "" {
		return nil, false, nil
	}
	db := dbcore.GetDBInstance()
	var target *models.Session

	// Fast path: match raw token hash directly if caller supplied raw token.
	if !strings.HasPrefix(identifier, sessionPublicIDPrefix) {
		var rec models.Session
		if err := db.Where("session = ?", HashSessionToken(identifier)).Limit(1).Find(&rec).Error; err != nil {
			return nil, false, err
		}
		if rec.Session != "" {
			target = &rec
		}
	}

	if target == nil {
		var all []models.Session
		if err := db.Find(&all).Error; err != nil {
			return nil, false, err
		}
		for i := range all {
			if SessionPublicIDFromHash(all[i].Session) == identifier {
				target = &all[i]
				break
			}
		}
	}

	if target == nil {
		return nil, false, nil
	}

	RevokeStepUpBySession(target.Session)
	if err := db.Where("session = ?", target.Session).Delete(&models.Session{}).Error; err != nil {
		return nil, false, err
	}
	return target, true, nil
}

func DeleteAllSessions() error {
	RevokeAllStepUps()
	db := dbcore.GetDBInstance()
	return db.Where("1 = 1").Delete(&models.Session{}).Error
}

// DeleteOtherSessions revokes all sessions belonging to userUUID except keepSession.
func DeleteOtherSessions(userUUID, keepSession string) error {
	if userUUID == "" {
		return nil
	}
	db := dbcore.GetDBInstance()
	keepHash := HashSessionToken(keepSession)
	q := db.Where("uuid = ?", userUUID)
	if keepHash != "" {
		q = q.Where("session != ?", keepHash)
	}
	if err := q.Delete(&models.Session{}).Error; err != nil {
		return err
	}
	RevokeOtherStepUpsForUser(userUUID, keepHash)
	return nil
}

func UpdateLatest(session, useragent, ip string) error {
	if session == "" {
		return nil
	}
	db := dbcore.GetDBInstance()
	return db.Model(&models.Session{}).Where("session = ?", HashSessionToken(session)).Updates(map[string]interface{}{
		"latest_online":     time.Now().UTC(),
		"latest_user_agent": useragent,
		"latest_ip":         ip,
	}).Error
}

func RemoveExpiredSessions() error {
	db := dbcore.GetDBInstance()
	return db.Where("expires < ?", time.Now().UTC()).Delete(&models.Session{}).Error
}
