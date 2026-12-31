package api

import (
	"github.com/gin-gonic/gin"
	driveParam "github.com/linyu-im/linyu-server/linyu-cloud-drive/pkg/param"
	driveResult "github.com/linyu-im/linyu-server/linyu-cloud-drive/pkg/result"
	driveService "github.com/linyu-im/linyu-server/linyu-cloud-drive/pkg/service"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/response"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/route"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/storage"
	"github.com/linyu-im/linyu-server/linyu-common/pkg/utils"
)

func init() {
	route.Register("POST", "/cloud-drive/v1/space/user/upload/check", UserUploadCheckHandler)
	route.Register("POST", "/cloud-drive/v1/space/user/upload/chunk", UserUploadChunkHandler)
	route.Register("POST", "/cloud-drive/v1/space/user/upload/merge", UserUploadMergeHandler)
}

// UserUploadCheckHandler 校验文件上传状态（秒传检查）
func UserUploadCheckHandler(c *gin.Context) {
	param := &driveParam.UploadFileInfoParam{}
	if !utils.ShouldBindBodyWithJSONAndValidate(c, param) {
		return
	}
	currentUserId := c.GetString("userId")
	if err := driveService.SpaceService.CheckUserSpaceQuota(currentUserId, param.FileSize); err != nil {
		response.Fail(c, err.Error())
		return
	}

	file := driveService.PhysicalFileService.GetFileByHash(param.FileHash)
	if file != nil {
		err := driveService.SpaceFileService.CreateUserFileFromPhysicalFile(currentUserId, param, file)
		if err != nil {
			response.Fail(c, err.Error())
			return
		}
		response.Ok(c, &driveResult.CheckUploadStatusResult{
			Uploaded: true,
		})
		return
	}

	chunkSize := param.ChunkSize
	// Older clients omit chunkSize. If both 4 and 5 MiB fit, their offsets
	// cannot be distinguished safely. Re-upload instead of guessing.
	if chunkSize == 0 && param.FileSize > 0 {
		for _, size := range []int64{4 << 20, 5 << 20} {
			if (param.FileSize-1)/size+1 == int64(param.TotalChunk) {
				if chunkSize != 0 && param.TotalChunk > 1 {
					chunkSize = 0
					break
				}
				chunkSize = size
			}
		}
	}
	response.Ok(c, &driveResult.CheckUploadStatusResult{
		Uploaded:       false,
		ChunkSize:      chunkSize,
		UploadedChunks: storage.GetUploadChunks(param.FileHash, param.FileSize, chunkSize),
	})
}

// UserUploadChunkHandler 上传切片
func UserUploadChunkHandler(c *gin.Context) {
	fileHash := c.PostForm("fileHash")
	chunkIndex := c.PostForm("chunkIndex")
	fileName := c.PostForm("fileName")
	if fileHash == "" || chunkIndex == "" {
		response.Fail(c, "param.error")
		return
	}
	file, err := c.FormFile("file")
	if err != nil {
		response.Fail(c, err.Error())
		return
	}
	if err = storage.UploadChunk(file, chunkIndex, fileHash, fileName, "clouddrive"); err != nil {
		response.Fail(c, err.Error())
		return
	}
	response.Ok(c)
}

// UserUploadMergeHandler 合并切片
func UserUploadMergeHandler(c *gin.Context) {
	param := &driveParam.UploadFileInfoParam{}
	if !utils.ShouldBindBodyWithJSONAndValidate(c, param) {
		return
	}
	currentUserId := c.GetString("userId")
	if err := driveService.SpaceService.CheckUserSpaceQuota(currentUserId, param.FileSize); err != nil {
		response.Fail(c, err.Error())
		return
	}
	err, storagePath := storage.MergeSizedChunk(param.FileHash, param.TotalChunk, param.FileName, "clouddrive", param.FileSize)
	if err != nil {
		response.Fail(c, err.Error())
		return
	}

	err, physicalFile := driveService.PhysicalFileService.CreateFile(param, storagePath)
	if err != nil {
		response.Fail(c, err.Error())
		return
	}
	err = driveService.SpaceFileService.CreateUserFileFromPhysicalFile(currentUserId, param, physicalFile)
	if err != nil {
		response.Fail(c, err.Error())
		return
	}
	response.Ok(c, storagePath)
}
