package api

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/pubobs/backend/internal/contentstore"
	"github.com/pubobs/backend/internal/gitcache"
	"github.com/pubobs/backend/internal/model"
)

// maxCommentAttempts bounds the read-modify-write retry loop when concurrent
// commenters race on one companion file.
const maxCommentAttempts = 10

// commentStripes serialises in-process commenters per companion file, so the
// read-modify-write rarely conflicts; the CAS retry loop still covers other
// writers (a sync touching the file, or another process). A fixed stripe
// array keeps memory bounded however many distinct paths are commented on.
var commentStripes [64]sync.Mutex

func commentStripe(repoID, path string) *sync.Mutex {
	h := fnv.New32a()
	h.Write([]byte(repoID + "\x00" + path))
	return &commentStripes[h.Sum32()%uint32(len(commentStripes))]
}

func nativeContent(ctx context.Context, deps *Deps, repoID string) (*contentstore.Store, error) {
	if deps.Content == nil {
		return nil, errors.New("content store unavailable")
	}
	return deps.Content(ctx, repoID)
}

// readNativeFile reads path from a native repo's content store head.
func readNativeFile(ctx context.Context, deps *Deps, repoID, path string) ([]byte, error) {
	cs, err := nativeContent(ctx, deps, repoID)
	if err != nil {
		return nil, err
	}
	data, _, err := cs.ReadFile(ctx, repoID, 0, path)
	return data, err
}

// commentsRepo loads the repo for a comments read, writing 500 on a lookup
// error and 404 when it does not exist, so the read never guesses a backend.
func commentsRepo(w http.ResponseWriter, r *http.Request, deps *Deps, repoID string) (*model.Repo, bool) {
	repo, err := deps.Store.GetRepo(r.Context(), repoID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "repo lookup failed")
		return nil, false
	}
	if repo == nil {
		writeError(w, http.StatusNotFound, "repo not found")
		return nil, false
	}
	return repo, true
}

// readCommentsRaw returns a note's companion comments file. Native repos read
// it from the content store head (missing file = no comments); git repos read
// the local clone. A nil repo is an error: without its backend the read could
// fall through to a stale clone of a native repo.
func readCommentsRaw(ctx context.Context, deps *Deps, repo *model.Repo, repoID, notePath string) (string, error) {
	path := gitcache.CommentsFilePath(notePath)
	if repo == nil {
		return "", fmt.Errorf("repo %q not found", repoID)
	}
	if repo.ContentBackend == contentBackendNative {
		cs, err := nativeContent(ctx, deps, repoID)
		if err != nil {
			return "", err
		}
		data, _, err := cs.ReadFile(ctx, repoID, 0, path)
		if errors.Is(err, contentstore.ErrNotFound) {
			return "", nil
		}
		return string(data), err
	}
	if deps.Cache == nil {
		return "", errors.New("git cache unavailable")
	}
	return deps.Cache.ReadRawFile(repoID, path)
}

// currentNoteVersion is the value comments compare against to decide whether
// they are outdated, and what the note view reports as git_commit_sha. Native
// repos use the note's ver in the head manifest ("" if absent); git repos use
// the snapshot's commit SHA.
func currentNoteVersion(ctx context.Context, deps *Deps, repo *model.Repo, notePath string, snap *model.NoteSnapshot) string {
	if repo != nil && repo.ContentBackend == contentBackendNative {
		cs, err := nativeContent(ctx, deps, repo.ID)
		if err != nil {
			return ""
		}
		head, err := cs.Head(ctx, repo.ID)
		if err != nil || head == nil {
			return ""
		}
		if ref, ok := head.Find(notePath); ok {
			return ref.Ver
		}
		return ""
	}
	if snap == nil {
		return ""
	}
	return snap.GitCommitSHA
}

// appendNativeComment appends one record to the note's companion file as a
// server-side read-modify-write. A concurrent change to the file surfaces as
// a ConflictError; we re-read and retry so a commenter never sees a conflict.
func appendNativeComment(ctx context.Context, deps *Deps, repoID, notePath, authorID, authorName, authorEmail, body, noteVer string) error {
	cs, err := nativeContent(ctx, deps, repoID)
	if err != nil {
		return err
	}
	path := gitcache.CommentsFilePath(notePath)
	mu := commentStripe(repoID, path)
	mu.Lock()
	defer mu.Unlock()
	for attempt := 0; attempt < maxCommentAttempts; attempt++ {
		data, ref, err := cs.ReadFile(ctx, repoID, 0, path)
		baseVer := ref.Ver
		if errors.Is(err, contentstore.ErrNotFound) {
			data, baseVer = nil, ""
		} else if err != nil {
			return err
		}
		content := gitcache.AppendCommentContent(string(data), notePath, authorName, authorEmail, body, noteVer, time.Now().UTC())
		_, err = cs.Commit(ctx, repoID,
			[]contentstore.Change{{Path: path, Content: []byte(content), BaseVer: baseVer}},
			authorID, "comment on "+notePath, true, contentstore.WithAuthorName(authorName))
		var ce *contentstore.ConflictError
		if err == nil {
			return nil
		}
		if !errors.As(err, &ce) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(rand.Intn(5)+1) * time.Millisecond):
		}
	}
	return fmt.Errorf("%w: comment on %s kept conflicting", contentstore.ErrContention, notePath)
}

// commentCounts maps note path to its comment count. Native repos count the
// *-comments.md files in the head manifest; git repos walk the local clone.
func commentCounts(ctx context.Context, deps *Deps, repo *model.Repo) map[string]int {
	counts := map[string]int{}
	if repo.ContentBackend != contentBackendNative {
		if deps.Cache != nil {
			counts, _ = deps.Cache.CommentCounts(repo.ID)
		}
		return counts
	}
	cs, err := nativeContent(ctx, deps, repo.ID)
	if err != nil {
		return counts
	}
	head, err := cs.Head(ctx, repo.ID)
	if err != nil || head == nil {
		return counts
	}
	for _, f := range head.Files {
		if !strings.HasSuffix(f.Path, "-comments.md") {
			continue
		}
		data, _, err := cs.ReadFile(ctx, repo.ID, head.Seq, f.Path)
		if err != nil {
			continue
		}
		counts[strings.TrimSuffix(f.Path, "-comments.md")+".md"] = len(gitcache.ParseComments(string(data)))
	}
	return counts
}
