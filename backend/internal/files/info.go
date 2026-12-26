package files

// FileInfo is the public view of a Record, as returned by the API
// (see FileInfo in openapi.yaml). Internal fields such as uploadId,
// executionArn and manifestKey are not exposed.
type FileInfo struct {
	FileID           string `json:"fileId"`
	FileName         string `json:"fileName"`
	Size             int64  `json:"size"`
	MimeType         string `json:"mimeType,omitempty"`
	Status           Status `json:"status"`
	CompressedSize   int64  `json:"compressedSize,omitempty"`
	RestoreExpiresAt string `json:"restoreExpiresAt,omitempty"`
	FailureReason    string `json:"failureReason,omitempty"`
	CreatedAt        string `json:"createdAt"`
	UpdatedAt        string `json:"updatedAt"`
}

// Info returns the public view of the record.
func (r Record) Info() FileInfo {
	return FileInfo{
		FileID:           r.FileID,
		FileName:         r.FileName,
		Size:             r.Size,
		MimeType:         r.MimeType,
		Status:           r.Status,
		CompressedSize:   r.CompressedSize,
		RestoreExpiresAt: r.RestoreExpiresAt,
		FailureReason:    r.FailureReason,
		CreatedAt:        r.CreatedAt,
		UpdatedAt:        r.UpdatedAt,
	}
}
