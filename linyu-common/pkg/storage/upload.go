package storage

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/linyu-im/linyu-server/linyu-common/pkg/constant"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/db"
)

// 临时目录（本地存储合并用）
var tempDir = "./temp/chunks/v2/%s"

const uploadChunkTTL = 60 * time.Minute

// CompletedPartInfo 分片完成信息
type CompletedPartInfo struct {
	PartNumber int32
	ETag       string
}

// MultipartStorage 对象存储分片直传：UploadPart 写入最终对象，合并仅 Complete
type MultipartStorage interface {
	InitMultipart(fileKey string) (uploadID string, err error)
	UploadPart(fileKey, uploadID string, partNumber int32, reader io.Reader, size int64) (etag string, err error)
	CompleteMultipart(fileKey, uploadID string, parts []CompletedPartInfo) (url string, err error)
	AbortMultipart(fileKey, uploadID string) error
}

type multipartUploadSession struct {
	UploadID string `json:"uploadId"`
	FileKey  string `json:"fileKey"`
}

// 分片按用途隔离。同一文件的聊天上传和网盘上传可能使用不同分片大小、目录和生命周期。
func chunkScope(storagePrefix, fileHash string) string {
	return "v2-" + base64.RawURLEncoding.EncodeToString([]byte(storagePrefix+"\x00"+fileHash))
}

const sessionField = "session"

// GetUploadChunkInfo 获取网盘可续传切片。对象存储只返回当前会话中仍有凭据的分片。
func GetUploadChunkInfo(fileHash string) []string {
	scope := chunkScope("clouddrive", fileHash)
	if _, ok := S.(MultipartStorage); ok {
		key := fmt.Sprintf(constant.RedisKey.UploadMultipart, scope)
		fields, err := db.CacheDB.HGetAll(key)
		if err != nil {
			return []string{}
		}
		if _, err := parseMultipartSession(fields[sessionField]); err != nil {
			return []string{}
		}
		ok, err := db.CacheDB.UpdateHashIf(key, sessionField, fields[sessionField], map[string]string{}, uploadChunkTTL)
		if err != nil || !ok {
			return []string{}
		}
		chunks := make([]string, 0, len(fields)-1)
		for index, etag := range fields {
			if index != sessionField && etag != "" {
				chunks = append(chunks, index)
			}
		}
		return chunks
	}
	key := fmt.Sprintf(constant.RedisKey.UploadChunk, scope)
	chunks, err := db.CacheDB.SMembers(key)
	if err != nil {
		return []string{}
	}
	// 临时文件可能被清理，不能仅凭缓存让客户端跳过这些分片。
	dir := fmt.Sprintf(tempDir, scope)
	present := chunks[:0]
	for _, chunk := range chunks {
		info, err := os.Stat(filepath.Join(dir, chunk+".part"))
		if err == nil && info.Mode().IsRegular() && info.Size() > 0 {
			present = append(present, chunk)
		}
	}
	return present
}

// UploadChunk 切片上传（S3/OSS 直传分片；本地落盘）
func UploadChunk(chunkFile *multipart.FileHeader, chunkIndex, fileHash, fileName, storagePrefix string) error {
	index, err := strconv.ParseInt(chunkIndex, 10, 32)
	if err != nil || index < 0 || index >= 1<<31-1 || strconv.FormatInt(index, 10) != chunkIndex {
		return fmt.Errorf("invalid chunkIndex: %s", chunkIndex)
	}
	if ms, ok := S.(MultipartStorage); ok {
		return uploadChunkMultipart(ms, chunkFile, int32(index), fileHash, fileName, storagePrefix)
	}
	return uploadChunkToLocal(chunkFile, chunkIndex, chunkScope(storagePrefix, fileHash))
}

func uploadChunkMultipart(ms MultipartStorage, chunkFile *multipart.FileHeader, index int32, fileHash, fileName, storagePrefix string) error {
	if storagePrefix == "" {
		return fmt.Errorf("storagePrefix is required")
	}
	if fileName == "" {
		fileName = fileHash
	}
	key := fmt.Sprintf(constant.RedisKey.UploadMultipart, chunkScope(storagePrefix, fileHash))
	meta, err := getOrCreateMultipartSession(ms, key, buildUploadFileKey(fileHash, fileName, storagePrefix))
	if err != nil {
		return err
	}
	session, err := parseMultipartSession(meta)
	if err != nil {
		return err
	}

	chunkIndex := strconv.Itoa(int(index))
	etag, err := db.CacheDB.HGet(key, chunkIndex)
	if err != nil {
		return err
	}
	if etag == "" {
		file, err := chunkFile.Open()
		if err != nil {
			return err
		}
		defer file.Close()
		etag, err = ms.UploadPart(session.FileKey, session.UploadID, index+1, file, chunkFile.Size)
		if err != nil {
			return err
		}
		if etag == "" {
			return fmt.Errorf("empty ETag for part %d", index)
		}
	}
	// 会话、序号、ETag 使用同一个过期时间。迟到的分片不能写入后来创建的会话。
	ok, err := db.CacheDB.UpdateHashIf(key, sessionField, meta, map[string]string{chunkIndex: etag}, uploadChunkTTL)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("multipart session expired, please re-upload chunks")
	}
	return nil
}

func parseMultipartSession(meta string) (*multipartUploadSession, error) {
	var session multipartUploadSession
	if err := json.Unmarshal([]byte(meta), &session); err != nil || session.UploadID == "" || session.FileKey == "" {
		return nil, fmt.Errorf("multipart session not found, please re-upload chunks")
	}
	return &session, nil
}

func getOrCreateMultipartSession(ms MultipartStorage, key, fileKey string) (string, error) {
	meta, err := db.CacheDB.HGet(key, sessionField)
	if err != nil {
		return "", err
	}
	if meta != "" {
		// 在向对象存储发送分片前续期，避免长时间暂停后刚恢复时在写入途中失效。
		refreshed, err := db.CacheDB.UpdateHashIf(key, sessionField, meta, map[string]string{}, uploadChunkTTL)
		if err != nil {
			return "", err
		}
		if !refreshed {
			return "", fmt.Errorf("multipart session expired, please re-upload chunks")
		}
		return meta, nil
	}
	uploadID, err := ms.InitMultipart(fileKey)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(multipartUploadSession{UploadID: uploadID, FileKey: fileKey})
	if err == nil {
		var created bool
		created, err = db.CacheDB.UpdateHashIf(key, sessionField, "", map[string]string{sessionField: string(raw)}, uploadChunkTTL)
		if created && err == nil {
			return string(raw), nil
		}
	}
	// 并发初始化时仅保留成功写入缓存的会话。
	_ = ms.AbortMultipart(fileKey, uploadID)
	if err != nil {
		return "", err
	}
	return db.CacheDB.HGet(key, sessionField)
}

func buildUploadFileKey(fileHash, fileName, storagePrefix string) string {
	fileBase := fileHash
	if strings.HasPrefix(storagePrefix, "msgfile/") {
		fileBase = fmt.Sprintf("%s-%d", fileHash, time.Now().UnixNano())
	}
	return fmt.Sprintf("%s/%s%s", storagePrefix, fileBase, filepath.Ext(fileName))
}

func uploadChunkToLocal(chunkFile *multipart.FileHeader, chunkIndex, scope string) error {
	dir := fmt.Sprintf(tempDir, scope)
	if err := os.MkdirAll(dir, 0750); err != nil {
		return err
	}
	part, err := chunkFile.Open()
	if err != nil {
		return err
	}
	defer part.Close()
	err = writeLocalFile(filepath.Join(dir, chunkIndex+".part"), func(w io.Writer) error {
		_, err := io.Copy(w, part)
		return err
	})
	if err != nil {
		return err
	}
	key := fmt.Sprintf(constant.RedisKey.UploadChunk, scope)
	return db.CacheDB.SAdd(key, uploadChunkTTL, chunkIndex)
}

// MergeChunk 切片合并（S3/OSS 仅 CompleteMultipart，本地再拼盘）
func MergeChunk(fileHash string, totalChunks int, fileName string, storagePrefix string) (error, string) {
	if totalChunks <= 0 {
		return fmt.Errorf("invalid totalChunks: %d", totalChunks), ""
	}
	if ms, ok := S.(MultipartStorage); ok {
		return mergeChunkMultipart(ms, chunkScope(storagePrefix, fileHash), totalChunks)
	}

	fileKey := buildUploadFileKey(fileHash, fileName, storagePrefix)
	scope := chunkScope(storagePrefix, fileHash)
	chunkDir := fmt.Sprintf(tempDir, scope)
	storagePath, err := S.Merge(fileKey, chunkDir, totalChunks)
	if err != nil {
		return err, ""
	}
	_ = os.RemoveAll(chunkDir)
	key := fmt.Sprintf(constant.RedisKey.UploadChunk, scope)
	if err = db.CacheDB.Del(key); err != nil {
		return err, ""
	}
	return nil, storagePath
}

func mergeChunkMultipart(ms MultipartStorage, scope string, totalChunks int) (error, string) {
	key := fmt.Sprintf(constant.RedisKey.UploadMultipart, scope)
	fields, err := db.CacheDB.HGetAll(key)
	if err != nil {
		return err, ""
	}
	session, err := parseMultipartSession(fields[sessionField])
	if err != nil {
		return err, ""
	}
	if len(fields)-1 != totalChunks {
		return fmt.Errorf("unexpected multipart part count, please re-upload chunks"), ""
	}
	parts := make([]CompletedPartInfo, totalChunks)
	for i := 0; i < totalChunks; i++ {
		etag := fields[strconv.Itoa(i)]
		if etag == "" {
			return fmt.Errorf("missing uploaded part: %d", i), ""
		}
		parts[i] = CompletedPartInfo{PartNumber: int32(i + 1), ETag: etag}
	}

	storagePath, err := ms.CompleteMultipart(session.FileKey, session.UploadID, parts)
	if err != nil {
		return err, ""
	}
	_, _ = db.CacheDB.UpdateHashIf(key, sessionField, fields[sessionField], nil, 0)
	return nil, storagePath
}
