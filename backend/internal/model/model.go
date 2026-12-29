package model

import (
	"errors"
	"time"
)

type User struct {
	ID              string    `json:"id"`
	Email           string    `json:"email"`
	Name            string    `json:"name"`
	IsInstanceAdmin bool      `json:"is_instance_admin"`
	IsBanned        bool      `json:"is_banned"`
	IsAdmin         bool      `json:"is_admin"`
	CreatedAt       time.Time `json:"created_at"`
}

type AllowlistEntry struct {
	ID        string    `json:"id"`
	Pattern   string    `json:"pattern"`
	CreatedAt time.Time `json:"created_at"`
}

type Group struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
}

type GroupMember struct {
	GroupID string `json:"group_id"`
	UserID  string `json:"user_id"`
	Role    string `json:"role"` // "member" | "admin"
}

type Repo struct {
	ID             string
	Name           string
	RemoteURL      string
	EncryptedCreds string
	DefaultBranch  string
	LocalPath      *string
	ClonedAt       *time.Time
	LastUsedAt     *time.Time
	CreatedAt      time.Time
	AllowGuest     bool

	StorageDestinationID *string // nil = local
	MigrationStatus      string  // "idle" | "running" | "done" | "failed"
	MigrationTotal       int
	MigrationDone        int

	OwnerUserID       *string // nil = no designated owner
	StrictCredentials bool

	ContentBackend string // "git" | "native"
}

// ErrSeqTaken is returned when a snapshot seq is already recorded for a repo.
var ErrSeqTaken = errors.New("snapshot seq already taken")

// SnapshotRow is one entry in a repo's snapshot index. AuthorUserID is free
// text: a user id, or "guest:<name>" for anonymous commenters.
type SnapshotRow struct {
	RepoID       string
	Seq          int64
	ParentSeq    int64
	AuthorUserID string
	Message      string
	FileCount    int
	CreatedAt    time.Time
}

// SnapshotChange is one path a snapshot changed relative to its parent.
type SnapshotChange struct {
	Path string
	Kind string // "added" | "modified" | "deleted"
}

// FileVersion is a snapshot in which one file changed.
type FileVersion struct {
	Seq          int64
	Kind         string
	AuthorUserID string
	Message      string
	CreatedAt    time.Time
}

type RepoAccess struct {
	ID            string
	RepoID        string
	PrincipalType string // "user" | "group"
	PrincipalID   string
	Role          string // "reader" | "commentator" | "editor" | "admin"
}

type Note struct {
	ID        string
	RepoID    string
	Path      string
	UpdatedAt time.Time

	// Excluded from the default JSON encoding (json:"-"): this struct is
	// serialized as-is by a few internal, authenticated endpoints (e.g.
	// backlinks) that have no business exposing a note's raw share key.
	// Handlers that DO need to return sharing state (share.go) build their
	// own explicit response maps instead of relying on this struct's
	// encoding.
	EncryptionKey  string `json:"-"` // base64url, 32 raw random bytes; '' until first lazily generated
	SharedPublicly bool   `json:"-"`
}

type NoteSnapshot struct {
	ID           string
	NoteID       string
	HTMLContent  string
	MetadataJSON string
	SyncedBy     string
	GitCommitSHA string // git-mode syncs; empty for native
	Seq          int64  // native-mode syncs: content-store snapshot seq; 0 for git
	SyncedAt     time.Time
}

type Comment struct {
	ID        string
	NoteID    string
	UserID    string
	ParentID  *string
	Body      string
	CreatedAt time.Time
}

type NoteLink struct {
	SourceNoteID string
	TargetPath   string
}

type FolderMapping struct {
	UserID        string
	RepoID        string
	VaultFolder   string
	RepoSubfolder string
}

type SystemHealth struct {
	ID             int
	DiskFreePct    float64
	DiskFreeBytes  int64
	DiskStatus     string // "ok" | "warn" | "crit"
	LastEvictionAt *time.Time
	CheckedAt      time.Time
}

type StorageSettings struct {
	ID                 int
	StoreType          string // "local" | "s3"
	S3Endpoint         string
	S3Bucket           string
	S3AccessKey        string
	S3SecretKey        string
	S3Region           string
	S3UseSSL           bool
	AssetEncryptionKey string // hex-encoded, 32 bytes
	MigrationStatus    string // "idle" | "running" | "done" | "failed"
	MigrationTotal     int
	MigrationDone      int
	UpdatedAt          time.Time
}

type StorageDestination struct {
	ID          string
	Name        string
	S3Endpoint  string
	S3Bucket    string
	S3AccessKey string
	S3SecretKey string
	S3Region    string
	S3UseSSL    bool
	CreatedAt   time.Time
	IsDefault   bool // new repos are created on this destination
}

// Commit is a git log entry returned by the history API.
type Commit struct {
	SHA         string    `json:"sha"`
	AuthorEmail string    `json:"author_email"`
	AuthorName  string    `json:"author_name"`
	Date        time.Time `json:"date"`
	Message     string    `json:"message"`
}

// FileEntry is a file path + content + blob SHA returned by the files API.
type FileEntry struct {
	Path    string `json:"path"`
	Content string `json:"content"`
	SHA     string `json:"sha"`
}

var roleOrder = map[string]int{
	"reader": 1, "commentator": 2, "editor": 3, "admin": 4,
}

// RoleAtLeast returns true if userRole satisfies the required minimum role.
func RoleAtLeast(userRole, required string) bool {
	return roleOrder[userRole] >= roleOrder[required]
}
