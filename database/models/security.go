package models

import "time"

// TwoFactorRecoveryCode stores single-use salted SHA-256 hashes of 2FA recovery codes.
type TwoFactorRecoveryCode struct {
	ID        uint       `json:"id,omitempty" gorm:"primaryKey;autoIncrement"`
	UserUUID  string     `json:"user_uuid" gorm:"type:varchar(36);index;not null"`
	CodeHash  string     `json:"-" gorm:"type:varchar(64);not null"`
	Salt      string     `json:"-" gorm:"type:varchar(32);not null"`
	UsedAt    *time.Time `json:"used_at,omitempty" gorm:"type:timestamp"`
	CreatedAt time.Time  `json:"created_at"`
}

// APIKey represents a scoped, revocable API key stored by SHA-256 hash.
type APIKey struct {
	ID          string      `json:"id" gorm:"type:varchar(36);primaryKey"`
	UserUUID    string      `json:"user_uuid" gorm:"type:varchar(36);index;not null"`
	Name        string      `json:"name" gorm:"type:varchar(100);not null"`
	Description string      `json:"description" gorm:"type:varchar(500);default:''"`
	KeyPrefix   string      `json:"key_prefix" gorm:"type:varchar(24);not null"`
	KeyLast4    string      `json:"key_last4" gorm:"type:varchar(8);not null"`
	KeyHash     string      `json:"-" gorm:"type:varchar(64);uniqueIndex;not null"`
	Scopes      StringArray `json:"scopes" gorm:"type:text"`
	AllowedIPs  StringArray `json:"allowed_ips" gorm:"type:text"`
	DataMasking bool        `json:"data_masking" gorm:"default:false"`
	Enabled     bool        `json:"enabled" gorm:"default:true"`
	ExpiresAt   *time.Time  `json:"expires_at,omitempty" gorm:"type:timestamp"`
	LastUsedAt  *time.Time  `json:"last_used_at,omitempty" gorm:"type:timestamp"`
	LastUsedIP  string      `json:"last_used_ip" gorm:"type:varchar(100);default:''"`
	UsageCount  int64       `json:"usage_count" gorm:"default:0"`
	IsLegacy    bool        `json:"is_legacy" gorm:"default:false"`
	CreatedAt   time.Time   `json:"created_at"`
	UpdatedAt   time.Time   `json:"updated_at"`
}

// MCPOAuthClient represents a dynamically registered MCP OAuth 2.1 client.
type MCPOAuthClient struct {
	ClientID                string      `json:"client_id" gorm:"type:varchar(64);primaryKey"`
	ClientName              string      `json:"client_name" gorm:"type:varchar(120);not null"`
	RedirectURIs            StringArray `json:"redirect_uris" gorm:"type:text"`
	TokenEndpointAuthMethod string      `json:"token_endpoint_auth_method" gorm:"type:varchar(32);default:'none'"`
	ClientSecretHash        string      `json:"-" gorm:"type:varchar(64);default:''"`
	LastUsedAt              *time.Time  `json:"last_used_at,omitempty" gorm:"type:timestamp"`
	CreatedAt               time.Time   `json:"created_at"`
	UpdatedAt               time.Time   `json:"updated_at"`
}

func (MCPOAuthClient) TableName() string {
	return "mcp_oauth_clients"
}

// MCPOAuthGrant represents an issued MCP OAuth 2.1 authorization grant with hashed tokens.
type MCPOAuthGrant struct {
	ID                   string      `json:"id" gorm:"type:varchar(36);primaryKey"`
	ClientID             string      `json:"client_id" gorm:"type:varchar(64);index;not null"`
	ClientName           string      `json:"client_name" gorm:"type:varchar(120);not null"`
	Description          string      `json:"description" gorm:"type:varchar(500);default:''"`
	UserUUID             string      `json:"user_uuid" gorm:"type:varchar(36);index;not null"`
	Resource             string      `json:"resource" gorm:"type:varchar(512);not null"`
	AccessTokenHash      string      `json:"-" gorm:"type:varchar(64);uniqueIndex;not null"`
	RefreshTokenHash     string      `json:"-" gorm:"type:varchar(64);uniqueIndex;not null"`
	PrevRefreshTokenHash string      `json:"-" gorm:"type:varchar(64);index;default:''"`
	Scopes               StringArray `json:"scopes" gorm:"type:text"`
	DataMasking          bool        `json:"data_masking" gorm:"default:true"`
	Enabled              bool        `json:"enabled" gorm:"default:true"`
	AccessExpiresAt      time.Time   `json:"access_expires_at" gorm:"type:timestamp;not null"`
	RefreshExpiresAt     *time.Time  `json:"refresh_expires_at,omitempty" gorm:"type:timestamp"`
	LastUsedAt           *time.Time  `json:"last_used_at,omitempty" gorm:"type:timestamp"`
	LastUsedIP           string      `json:"last_used_ip" gorm:"type:varchar(100);default:''"`
	UsageCount           int64       `json:"usage_count" gorm:"default:0"`
	RevokedAt            *time.Time  `json:"revoked_at,omitempty" gorm:"type:timestamp"`
	CreatedAt            time.Time   `json:"created_at"`
	UpdatedAt            time.Time   `json:"updated_at"`
}

func (MCPOAuthGrant) TableName() string {
	return "mcp_oauth_grants"
}
