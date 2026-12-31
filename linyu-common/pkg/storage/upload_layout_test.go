package storage

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/linyu-im/linyu-server/linyu-common/pkg/constant"
)

func TestRejectMixedChunkLengths(t *testing.T) {
	for _, local := range []bool{false, true} {
		t.Run(fmt.Sprintf("local=%t", local), func(t *testing.T) {
			setupMultipart(t)
			if local {
				old := tempDir
				t.Cleanup(func() { tempDir = old })
				tempDir = filepath.Join(t.TempDir(), "%s")
				S = &LocalStorage{FilePath: t.TempDir(), BaseURL: "http://localhost"}
			}
			sendPart(t, "0", "clouddrive")
			if got := GetUploadChunks("file123", 2, 1); !slices.Equal(got, []string{"0"}) {
				t.Fatalf("compatible part lost: %v", got)
			}
			if got := GetUploadChunks("file123", 3, 2); len(got) != 0 {
				t.Fatalf("incompatible part reused: %v", got)
			}
			sendPart(t, "1", "clouddrive")
			if err, _ := MergeSizedChunk("file123", 2, "file.bin", "clouddrive", 3); err == nil {
				t.Fatal("wrong length published")
			}
			if local {
				if _, err := os.Stat(filepath.Join(S.(*LocalStorage).FilePath, "clouddrive", "file123.bin")); !os.IsNotExist(err) {
					t.Fatal("partial file visible")
				}
			}
			if err, _ := MergeSizedChunk("file123", 2, "file.bin", "clouddrive", 2); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRetryUnknownObjectPart(t *testing.T) {
	clock := setupMultipart(t)
	sendPart(t, "0", "clouddrive")
	key := fmt.Sprintf(constant.RedisKey.UploadMultipart, chunkScope("clouddrive", "file123"))
	meta, err := clock.HGet(key, sessionField)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := clock.UpdateHashIf(key, sessionField, meta, map[string]string{"0": "old-etag"}, uploadChunkTTL); err != nil || !ok {
		t.Fatal(err)
	}
	if got := GetUploadChunks("file123", 1, 1); len(got) > 0 {
		t.Fatal("unknown object length treated as valid")
	}
	if err, _ := MergeSizedChunk("file123", 1, "file.bin", "clouddrive", 1); err == nil {
		t.Fatal("unknown object length published")
	}
	sendPart(t, "0", "clouddrive")
	if err, _ := MergeSizedChunk("file123", 1, "file.bin", "clouddrive", 1); err != nil {
		t.Fatal(err)
	}
}

func TestAmbiguousTailMustBeReplaced(t *testing.T) {
	clock := setupMultipart(t)
	sendPart(t, "0", "clouddrive")
	key := fmt.Sprintf(constant.RedisKey.UploadMultipart, chunkScope("clouddrive", "file123"))
	meta, err := clock.HGet(key, sessionField)
	if err != nil {
		t.Fatal(err)
	}
	// In a 9 MiB file index 1 can be either [4,8) or [5,9) MiB.
	if ok, err := clock.UpdateHashIf(key, sessionField, meta, map[string]string{"1": "bytes=4194304:old-etag"}, uploadChunkTTL); err != nil || !ok {
		t.Fatal(err)
	}
	for _, size := range []int64{4 << 20, 5 << 20} {
		if got := GetUploadChunks("file123", 9<<20, size); len(got) > 0 {
			t.Fatalf("unknown offset reused: %v", got)
		}
	}
	sendPart(t, "1", "clouddrive")
	// A retry explicitly supplied by the client replaces even a same-sized part.
	if ok, err := clock.UpdateHashIf(key, sessionField, meta, map[string]string{"1": "bytes=1:wrong-etag"}, uploadChunkTTL); err != nil || !ok {
		t.Fatal(err)
	}
	sendPart(t, "1", "clouddrive")
	if err, _ := MergeSizedChunk("file123", 2, "file.bin", "clouddrive", 2); err != nil {
		t.Fatal(err)
	}
}
