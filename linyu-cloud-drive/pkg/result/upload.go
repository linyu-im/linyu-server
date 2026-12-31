package result

type CheckUploadStatusResult struct {
	ChunkSize      int64    `json:"chunkSize,omitempty"`
	Uploaded       bool     `json:"uploaded"`
	UploadedChunks []string `json:"uploadedChunks"`
}
