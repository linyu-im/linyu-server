package param

type UploadFileInfoParam struct {
	ChunkSize  int64  `json:"chunkSize"`
	FileHash   string `json:"fileHash" binding:"required"`
	FileSize   int64  `json:"fileSize" binding:"required"`
	FileName   string `json:"fileName" binding:"required"`
	ParentID   string `json:"parentId" binding:"required"`
	TotalChunk int    `json:"totalChunk" binding:"required"`
}
