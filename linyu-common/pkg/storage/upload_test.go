package storage

import (
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/linyu-im/linyu-server/linyu-common/pkg/db"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/db/cache"
)

// Advance expiration without waiting for a real hour, keeping real cache operations.
type uploadClock struct {
	cache.Cache
	now     time.Duration
	expires map[string]time.Duration
}

func (c *uploadClock) advance(by time.Duration) {
	c.now += by
	for k, deadline := range c.expires {
		if deadline <= c.now {
			_ = c.Cache.Del(k)
			delete(c.expires, k)
		}
	}
}

func (c *uploadClock) UpdateHashIf(k, guard, expected string, changes map[string]string, ttl time.Duration) (bool, error) {
	updated, err := c.Cache.UpdateHashIf(k, guard, expected, changes, ttl)
	if updated && err == nil {
		c.expires[k] = c.now + ttl
	}
	return updated, err
}

type memoryBucket struct {
	Storage
	next     int
	onUpload func()
}

func (b *memoryBucket) InitMultipart(_ string) (string, error) {
	b.next++
	return fmt.Sprint(b.next), nil
}

func (b *memoryBucket) AbortMultipart(_, _ string) error { return nil }

func (b *memoryBucket) UploadPart(_, id string, part int32, r io.Reader, _ int64) (string, error) {
	if b.onUpload != nil {
		b.onUpload()
	}
	data, err := io.ReadAll(r)
	return fmt.Sprintf("%s:%d:%s", id, part, data), err
}

func (b *memoryBucket) CompleteMultipart(key, id string, parts []CompletedPartInfo) (string, error) {
	for i, part := range parts {
		if part.PartNumber != int32(i+1) || part.ETag != fmt.Sprintf("%s:%d:%d", id, i+1, i) {
			return "", fmt.Errorf("unexpected upload part %+v for session %s", part, id)
		}
	}
	return key, nil
}

func setupMultipart(t *testing.T) *uploadClock {
	t.Helper()
	prevCache, prevStorage := db.CacheDB, S
	clock := &uploadClock{Cache: cache.NewOtterClient(), expires: make(map[string]time.Duration)}
	db.CacheDB, S = clock, &memoryBucket{}
	t.Cleanup(func() { db.CacheDB, S = prevCache, prevStorage })
	return clock
}

func sendPart(t *testing.T, index, prefix string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	part, err := w.CreateFormFile("file", "chunk")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(part, index); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	form, err := multipart.NewReader(&buf, w.Boundary()).ReadForm(1024)
	if err != nil {
		t.Fatal(err)
	}
	defer form.RemoveAll()
	if err := UploadChunk(form.File["file"][0], index, "file123", "file.bin", prefix); err != nil {
		t.Fatal(err)
	}
}

func TestMultipartRetainsAllPartsWhileActive(t *testing.T) {
	clock := setupMultipart(t)
	sendPart(t, "0", "clouddrive")
	clock.advance(40 * time.Minute)
	sendPart(t, "1", "clouddrive")
	clock.advance(40 * time.Minute)
	sendPart(t, "2", "clouddrive")
	chunks := GetUploadChunkInfo("file123")
	sort.Strings(chunks)
	if !slices.Equal(chunks, []string{"0", "1", "2"}) {
		t.Fatalf("parts after 80 minutes: %v", chunks)
	}
	err, path := MergeChunk("file123", 3, "file.bin", "clouddrive")
	if err != nil || path != "clouddrive/file123.bin" {
		t.Fatalf("merge: %q, %v", path, err)
	}
	if len(GetUploadChunkInfo("file123")) != 0 {
		t.Error("completed upload still offers chunks")
	}
}

func TestMultipartResumeAfterInactivityStartsClean(t *testing.T) {
	clock := setupMultipart(t)
	sendPart(t, "0", "clouddrive")
	clock.advance(61 * time.Minute)
	if len(GetUploadChunkInfo("file123")) != 0 {
		t.Fatal("expired upload still offers chunks")
	}
	sendPart(t, "0", "clouddrive")
	if err, _ := MergeChunk("file123", 1, "file.bin", "clouddrive"); err != nil {
		t.Fatal(err)
	}
}

func TestMultipartRefreshesBeforeSlowStorageWrite(t *testing.T) {
	clock := setupMultipart(t)
	sendPart(t, "0", "clouddrive")
	clock.advance(59 * time.Minute)
	S.(*memoryBucket).onUpload = func() { clock.advance(2 * time.Minute) }
	sendPart(t, "1", "clouddrive")
	if err, _ := MergeChunk("file123", 2, "file.bin", "clouddrive"); err != nil {
		t.Fatal(err)
	}
}

func TestMultipartChatAndDriveDoNotShareParts(t *testing.T) {
	setupMultipart(t)
	sendPart(t, "0", "msgfile/u")
	if len(GetUploadChunkInfo("file123")) != 0 {
		t.Fatal("chat part reported as resumable drive chunk")
	}
	sendPart(t, "0", "clouddrive")
	if err, path := MergeChunk("file123", 1, "file.bin", "clouddrive"); err != nil || path != "clouddrive/file123.bin" {
		t.Fatalf("drive merge: %q, %v", path, err)
	}
	if err, _ := MergeChunk("file123", 1, "file.bin", "msgfile/u"); err != nil {
		t.Fatal(err)
	}
}

func TestMissingChunkPreservesCompletedLocalFile(t *testing.T) {
	store := &LocalStorage{FilePath: t.TempDir(), BaseURL: "http://localhost"}
	chunks := t.TempDir()
	target := filepath.Join(store.FilePath, "complete.bin")
	if err := os.WriteFile(target, []byte("complete"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(chunks, "0.part"), []byte("first"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Merge("complete.bin", chunks, 2); err == nil {
		t.Fatal("missing second part should fail the merge")
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "complete" {
		t.Fatalf("failed merge overwrote previous contents with %q: %v", got, err)
	}
	files, err := os.ReadDir(store.FilePath)
	if err != nil || len(files) != 1 {
		t.Fatalf("unexpected leftover files: %v %v", files, err)
	}
	if err := os.WriteFile(filepath.Join(chunks, "1.part"), []byte("second"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Merge("complete.bin", chunks, 2); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "firstsecond" {
		t.Fatalf("retry did not publish complete contents: %q %v", got, err)
	}
}

func TestLocalChatAndDriveUploadsRemainIndependent(t *testing.T) {
	prevDir, prevStorage, prevCache := tempDir, S, db.CacheDB
	t.Cleanup(func() { tempDir, S, db.CacheDB = prevDir, prevStorage, prevCache })
	tempDir = filepath.Join(t.TempDir(), "%s")
	store := &LocalStorage{FilePath: t.TempDir(), BaseURL: "http://localhost"}
	S, db.CacheDB = store, cache.NewOtterClient()
	sendPart(t, "0", "msgfile/u")
	if len(GetUploadChunkInfo("file123")) != 0 {
		t.Fatal("chat data offered as drive partial upload")
	}
	sendPart(t, "0", "clouddrive")
	sendPart(t, "1", "clouddrive")
	if err, _ := MergeChunk("file123", 2, "file.bin", "clouddrive"); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(store.FilePath, "clouddrive", "file123.bin")); err != nil || string(got) != "01" {
		t.Fatalf("drive file: %q %v", got, err)
	}
	if err, _ := MergeChunk("file123", 1, "file.bin", "msgfile/u"); err != nil {
		t.Fatal(err)
	}
}

func TestLocalMissingPartIsNotOfferedForResume(t *testing.T) {
	prevDir, prevStorage, prevCache := tempDir, S, db.CacheDB
	t.Cleanup(func() { tempDir, S, db.CacheDB = prevDir, prevStorage, prevCache })
	tempDir = filepath.Join(t.TempDir(), "%s")
	S, db.CacheDB = &LocalStorage{FilePath: t.TempDir(), BaseURL: "http://localhost"}, cache.NewOtterClient()
	sendPart(t, "0", "clouddrive")
	sendPart(t, "1", "clouddrive")
	if err := os.Remove(filepath.Join(fmt.Sprintf(tempDir, chunkScope("clouddrive", "file123")), "0.part")); err != nil {
		t.Fatal(err)
	}
	if got := GetUploadChunkInfo("file123"); !slices.Equal(got, []string{"1"}) {
		t.Fatalf("resume advertised missing part: %v", got)
	}
}
